// Package app holds the use cases. It orchestrates domain objects through
// ports and owns cross-cutting rules: idempotent generation, cost accounting
// and provider routing. It must not import adapters (enforced by archtest).
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

var (
	// ErrNoProvider means no registered video provider supports the tier.
	ErrNoProvider = errors.New("no video provider for tier")
	// ErrPanelRequired means a T0 shot has no source panel to animate.
	ErrPanelRequired = errors.New("T0 shot requires a source panel asset")
	// ErrInvalidTarget means Pipeline.TargetSec is negative, NaN or infinite.
	ErrInvalidTarget = errors.New("target duration must be a finite number of seconds, zero or more")
)

// Pipeline runs one chapter through every stage. Fields are ports, so any
// stage can be swapped for a real provider or a fake without touching logic.
type Pipeline struct {
	Analyzer  ports.StoryAnalyzer
	Writer    ports.Screenwriter
	Images    ports.ImageGenerator
	Video     *VideoRouter
	Speech    ports.SpeechSynth
	Assembler ports.Assembler
	Store     ports.AssetStore
	Repo      ports.ProjectRepository
	Style     string

	// Used only by RunManga, which in turn needs no Analyzer, Writer, Video,
	// Speech or Assembler (docs/adr/0020-story-to-manga.md).
	Storyboarder ports.MangaStoryboarder
	Composer     ports.PageComposer
	Manga        ports.MangaRepository
	// RefCropper cuts portraits out of the illustrations that become
	// references. Nil uses the whole pictures.
	RefCropper ports.RefCropper

	// TargetSec is the intended video length of one chapter in seconds,
	// passed to the screenwriter (60 in phase 0). Zero means no target.
	// Once every shot is voiced, a chapter that runs past it by more than
	// domain.RuntimeTolerance is not drawn or animated, unless
	// AcceptLength is set (docs/adr/0009-voice-first.md).
	TargetSec float64

	// AcceptLength renders a chapter that voices longer than TargetSec
	// allows. It is the way out of ErrOverTarget: it is part of no cache
	// key, so the rerun takes the script and the speech from the cache and
	// pays only for the pictures.
	AcceptLength bool

	// MaxUSD caps what one call of RunChapter, RegenerateRejected, RunManga,
	// RegenMangaPanel or EditMangaText may spend on providers. It must be
	// positive: there is no unlimited mode.
	// Cache hits cost nothing and never count against it. See docs/adr/0006-run-budget.md.
	MaxUSD float64

	// Runs records every run before its first provider call: when, on
	// which declared rights, with which limit, how it ended and what it
	// paid for. Clock timestamps the records. Both are required.
	// See docs/adr/0013-run-journal.md.
	Runs  ports.RunJournal
	Clock ports.Clock

	// Logger gets one record per run start, run end and generation step.
	// Nil means no logging. It never changes what a run does or pays.
	// See docs/adr/0019-structured-logging.md.
	Logger *slog.Logger
}

// Result is what one chapter run produced.
type Result struct {
	Project domain.Project
	Scenes  []domain.Scene
	Ledger  Ledger
	RunID   string // the run's record in Pipeline.Runs; empty if none was made
	// Runtime is the chapter's length against TargetSec, known once every
	// shot is voiced. The assembled file lasts this long.
	Runtime domain.Runtime
	// VideoKey is the assembled mp4 in the asset store. Empty when the run
	// stopped before assembly.
	VideoKey string
}

// runState is what one RunChapter call accumulates while rendering.
type runState struct {
	ledger Ledger
	budget *budget
	record ports.RunRecord // as written when the run started
	// paidBefore is what earlier runs of the chapter paid, by asset key.
	paidBefore map[string]float64
	// refs holds reference images by asset key, loaded once per run.
	refs   map[string][]byte
	aspect domain.AspectRatio // the project's frame format
	// cropFailures counts illustrations the RefCropper failed on.
	cropFailures int
}

// generation is one provider call: what it is expected to cost and how to
// make it.
//
// The budget reserves estimate once per call, so estimate must cover the
// whole call: for a provider that retries internally, every attempt it may
// make (docs/adr/0008-llm-adapters.md). A call that bills more than its
// estimate is booked at what it billed, and the next reservation of the run
// sees the overspend and is refused, as for any underestimate (ADR-0006).
type generation struct {
	provider string // the provider's Name, for the log
	estimate func() (float64, error)
	call     func(ctx context.Context) (outcome, error)
	// check, if set, validates a successful result before it is stored. A
	// result it rejects is booked like any paid call, all its attempts
	// rejected, and never cached: a rerun asks the provider again instead
	// of failing on the same blob forever.
	check func(data []byte) error
}

// outcome is what a provider call returned.
//
// A provider that retries internally reports every response it was billed
// for in attempts, in order, also when the call fails: otherwise money
// already spent vanishes from the ledger and the budget. A response billed
// at $0 is still an attempt. Generated.CostUSD is then ignored.
//
// Without attempts the call is one response costing Generated.CostUSD. If
// such a call fails and reports no cost, it is taken as unbilled.
type outcome struct {
	ports.Generated
	attempts []attempt
}

// attempt is one billed provider response within a call.
type attempt struct {
	costUSD float64
	// rejected marks a response that was paid for but not used. cached
	// overrides it where it knows better: every attempt of a call that
	// failed or reported an invalid cost is rejected, and the last attempt
	// of a successful call is the one used.
	rejected  bool
	estimated bool // the real bill is unknown; costUSD is an upper bound
}

// single wraps a provider that answers with one response per call. A
// failed call that may have been billed (Generated.Estimated) is booked as
// one rejected attempt at its estimate.
func single(out ports.Generated, err error) (outcome, error) {
	if out.Estimated {
		return outcome{Generated: out, attempts: []attempt{{costUSD: out.CostUSD, estimated: true}}}, err
	}
	return outcome{Generated: out}, err
}

// RunChapter extracts the bible, writes scenes and renders every shot.
// Running it twice with the same inputs and store generates nothing new:
// every generation, the LLM steps included, is cached by a
// content-addressed key.
//
// A chapter whose scenes were saved is continued from them: neither LLM step
// runs, takes are kept, and shots a reviewer approved or rejected are left as
// they are. The other shots go through the cache again, so a changed voice or
// style redoes only what it affects. RegenerateRejected makes the new takes.
// See docs/adr/0012-review-loop.md.
//
// A provider call whose estimate would take the run past MaxUSD is not
// made; RunChapter returns an error matching ErrBudgetExceeded. If rendering
// fails, Result.Ledger still lists what was already spent, and the assets
// paid for stay in the store, so a rerun with a higher limit pays only for
// the rest.
//
// A project that fails validation is rejected before any provider is
// called. That includes a project with no declared source rights
// (domain.ErrRightsRequired).
//
// A valid run is recorded in Pipeline.Runs before the first provider call,
// and the record is updated with the ledger after every paid call and with
// the outcome at the end, whether the run succeeded or not. See
// docs/adr/0013-run-journal.md.
func (p *Pipeline) RunChapter(ctx context.Context, proj domain.Project, index int) (Result, error) {
	b, err := newBudget(p.MaxUSD)
	if err != nil {
		return Result{}, err
	}

	// Checked before the first provider call: a project that is invalid, in
	// particular one without declared source rights, sends nothing to a
	// provider, spends nothing and leaves no run record.
	// See docs/adr/0007-project-rights.md.
	if err := proj.Validate(); err != nil {
		return Result{}, err
	}

	ch, err := proj.Chapter(index)
	if err != nil {
		return Result{}, err
	}
	if err := ch.Validate(); err != nil {
		return Result{}, err // an empty chapter would be billed for nothing
	}
	if err := p.checkTarget(); err != nil {
		return Result{}, err
	}
	saved, err := p.continueChapter(ctx, &proj, index)
	if err != nil {
		return Result{}, err
	}

	run, err := p.startRun(ctx, b, proj, index)
	if err != nil {
		return Result{}, err
	}
	var res Result
	if saved != nil {
		res, err = p.renderChapter(ctx, run, proj, ch.ID, index, saved)
	} else {
		res, err = p.planChapter(ctx, run, proj, ch, index)
	}
	res.RunID = run.record.ID
	return res, p.finishRun(ctx, run, err)
}

func (p *Pipeline) checkTarget() error {
	if !(p.TargetSec >= 0) || math.IsInf(p.TargetSec, 1) { // also rejects NaN
		return fmt.Errorf("%w (got %v)", ErrInvalidTarget, p.TargetSec)
	}
	return nil
}

// planChapter runs the LLM steps of a chapter that has no saved scenes and
// renders what they planned.
func (p *Pipeline) planChapter(
	ctx context.Context, run *runState, proj domain.Project, ch domain.Chapter, index int,
) (Result, error) {
	// The LLM steps never see reference images: a redrawn sheet must not
	// invalidate the bible and scenes of the next chapter (ADR-0014).
	bible, err := p.extractBible(ctx, run, ch, proj.Bible.WithoutRefImages())
	if err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("extract story bible: %w", err)
	}
	if err := bible.ValidateExtends(proj.Bible); err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("story analyzer output: %w", invalidAnswer(err))
	}
	proj.Bible = bible.KeepRefImages(proj.Bible)
	if err := proj.Validate(); err != nil {
		return Result{Ledger: run.ledger}, err
	}

	scenes, err := p.writeScenes(ctx, run, ports.ScenesRequest{
		Chapter: ch, Bible: proj.Bible.WithoutRefImages(), Mode: proj.Mode, TargetSec: p.TargetSec,
	})
	if err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("write scenes: %w", err)
	}
	if err := domain.ValidatePlan(scenes, proj.Bible); err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("screenwriter output: %w", invalidAnswer(err))
	}
	return p.renderChapter(ctx, run, proj, ch.ID, index, scenes)
}

// renderChapter voices every planned shot, draws every shot it voiced, cuts
// the chapter and saves it. Shots in any other status keep their assets and
// go into the cut as they are. Nothing is saved if a step fails.
func (p *Pipeline) renderChapter(
	ctx context.Context, run *runState, proj domain.Project, chapterID string, index int, scenes []domain.Scene,
) (Result, error) {
	run.refs, run.aspect = map[string][]byte{}, proj.Aspect
	// characterSheets writes into the bible, which may be the caller's.
	proj.Bible.Characters = slices.Clone(proj.Bible.Characters)

	// Every shot is voiced before any is drawn: speech fixes the durations,
	// and a chapter that runs over its target stops here, before the
	// expensive steps (docs/adr/0009-voice-first.md).
	for i := range scenes {
		for j := range scenes[i].Shots {
			if scenes[i].Shots[j].Status != domain.ShotPlanned {
				continue
			}
			if err := p.voice(ctx, run, proj.Voices, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger}, fmt.Errorf("voice shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}
	runtime := domain.ChapterRuntime(scenes, p.TargetSec)
	if err := runtime.Check(); err != nil && !p.AcceptLength {
		// Like any stopped run, nothing is saved (docs/adr/0013-run-journal.md);
		// the script and the speech stay in the cache for a rerun with
		// AcceptLength.
		return Result{Ledger: run.ledger, Runtime: runtime}, err
	}
	// Sheets are a project step: after the chapter passed the length check,
	// before the first keyframe that uses them (docs/adr/0014-character-sheets-local-images.md).
	if err := p.characterSheets(ctx, run, proj.ID, &proj.Bible, toDraw(scenes), nil); err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime}, err
	}
	for i := range scenes {
		for j := range scenes[i].Shots {
			if scenes[i].Shots[j].Status != domain.ShotVoiced {
				continue
			}
			if err := p.renderShot(ctx, run, proj.Bible, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger, Runtime: runtime}, fmt.Errorf("render shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}
	run.chargeShots(scenes)

	// The video is a chapter step: it costs nothing local, and it is not
	// part of any shot's CostUSD. A rerun takes the same file from the cache.
	videoKey, err := p.assemble(ctx, run, chapterID, scenes)
	if err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime}, fmt.Errorf("assemble chapter: %w", err)
	}

	if err := p.Repo.SaveProject(ctx, proj); err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime, VideoKey: videoKey}, fmt.Errorf("save project: %w", err)
	}
	if err := p.Repo.SaveScenes(ctx, proj.ID, index, scenes); err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime, VideoKey: videoKey}, fmt.Errorf("save scenes: %w", err)
	}
	return Result{Project: proj, Scenes: scenes, Ledger: run.ledger, Runtime: runtime, VideoKey: videoKey}, nil
}

// LLM steps of a chapter, as they appear in the ledger.
const (
	StepBible  = "bible"
	StepScenes = "scenes"
)

// extractBible runs the story analyzer through the cache and the budget.
// The analyzer's name is part of the key: switching from the fake to a real
// LLM, or to another model or prompt, must not reuse the old bible.
func (p *Pipeline) extractBible(ctx context.Context, run *runState, ch domain.Chapter, prev domain.StoryBible) (domain.StoryBible, error) {
	chapters := []domain.Chapter{ch}
	keyMaterial := struct {
		Analyzer string
		Chapters []domain.Chapter
		Prev     domain.StoryBible
	}{p.Analyzer.Name(), chapters, prev}
	data, _, err := p.cached(ctx, run, forChapter(ch.ID), StepBible, keyMaterial, generation{
		provider: p.Analyzer.Name(),
		estimate: func() (float64, error) { return p.Analyzer.EstimateBible(ctx, chapters, prev) },
		call: func(ctx context.Context) (outcome, error) {
			bible, call, err := p.Analyzer.ExtractBible(ctx, chapters, prev)
			return llmOutcome(bible, call, err)
		},
		check: func(data []byte) error {
			var b domain.StoryBible
			if err := decodeStrict(data, &b); err != nil {
				return err
			}
			return invalidAnswer(b.ValidateExtends(prev))
		},
	})
	if err != nil {
		return domain.StoryBible{}, err
	}
	var bible domain.StoryBible
	if err := decodeStrict(data, &bible); err != nil {
		return domain.StoryBible{}, fmt.Errorf("%s: %w", StepBible, err)
	}
	return bible, nil
}

// writeScenes runs the screenwriter through the cache and the budget. The
// whole request is part of the key: an edited bible or another target
// length gets a new shot list.
func (p *Pipeline) writeScenes(ctx context.Context, run *runState, req ports.ScenesRequest) ([]domain.Scene, error) {
	keyMaterial := struct {
		Writer  string
		Request ports.ScenesRequest
	}{p.Writer.Name(), req}
	data, _, err := p.cached(ctx, run, forChapter(req.Chapter.ID), StepScenes, keyMaterial, generation{
		provider: p.Writer.Name(),
		estimate: func() (float64, error) { return p.Writer.EstimateScenes(ctx, req) },
		call: func(ctx context.Context) (outcome, error) {
			scenes, call, err := p.Writer.WriteScenes(ctx, req)
			return llmOutcome(scenes, call, err)
		},
		check: func(data []byte) error {
			var scenes []domain.Scene
			if err := decodeStrict(data, &scenes); err != nil {
				return err
			}
			return invalidAnswer(domain.ValidatePlan(scenes, req.Bible))
		},
	})
	if err != nil {
		return nil, err
	}
	var scenes []domain.Scene
	if err := decodeStrict(data, &scenes); err != nil {
		return nil, fmt.Errorf("%s: %w", StepScenes, err)
	}
	return scenes, nil
}

// llmOutcome turns a structured LLM result into a cacheable blob plus its
// billed attempts. The pipeline decodes the blob on a cache miss too, so a
// first run and a cached rerun see exactly the same bible and scenes.
func llmOutcome(v any, call ports.LLMCall, callErr error) (outcome, error) {
	out := outcome{Generated: ports.Generated{ContentType: "application/json", Provider: call.Provider}}
	for _, a := range call.Attempts {
		out.attempts = append(out.attempts, attempt{costUSD: a.CostUSD, rejected: a.Rejected, estimated: a.Estimated})
	}
	if callErr != nil {
		return out, callErr
	}
	data, err := json.Marshal(v)
	if err != nil {
		return out, fmt.Errorf("encode result: %w", err)
	}
	out.Data = data
	return out, nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode cached result: %w", invalidAnswer(err))
	}
	return nil
}

// renderShot makes the keyframe and, for T2/T3, the clip of a voiced shot:
// the clip is made for the duration its speech fixed.
func (p *Pipeline) renderShot(ctx context.Context, run *runState, bible domain.StoryBible, s *domain.Shot) error {
	// Taken after voicing, so the duration from speech is part of the clip
	// key. The keyframe key leaves it out (keyframeFingerprint).
	fp := fingerprint(*s)
	var keyframe []byte

	if s.Tier == domain.TierMotionComic {
		panel, ok := firstAsset(*s, domain.AssetPanel)
		if !ok {
			return ErrPanelRequired
		}
		data, err := p.Store.Get(ctx, panel.Key)
		if err != nil {
			return fmt.Errorf("load panel: %w", err)
		}
		keyframe = data
	} else {
		data, key, err := p.drawStill(ctx, run, forShot(s), StepKeyframe, bible, keyframeFingerprint(fp), run.aspect)
		if err != nil {
			return err
		}
		keyframe = data
		s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetKeyframe, Key: key})
	}
	if err := s.Transition(domain.ShotKeyframed); err != nil {
		return err
	}

	if !s.Tier.NeedsVideoModel() {
		return nil
	}
	prov, err := p.Video.Pick(s.Tier)
	if err != nil {
		return err
	}
	req := ports.AnimateRequest{Shot: fp, Keyframe: keyframe, WithAudio: s.Tier == domain.TierHero}
	keyMaterial := struct {
		Provider string
		Shot     domain.Shot
		Keyframe string
	}{prov.Name(), fp, sum(keyframe)}
	_, key, err := p.cached(ctx, run, forShot(s), "animate", keyMaterial, generation{
		provider: prov.Name(),
		estimate: func() (float64, error) { return prov.EstimateAnimate(ctx, req) },
		call:     func(ctx context.Context) (outcome, error) { return single(prov.Animate(ctx, req)) },
	})
	if err != nil {
		return err
	}
	s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetClip, Key: key})
	return s.Transition(domain.ShotAnimated)
}

// drawStill draws one still image of shot through the cache, with the
// characters and their reference images resolved from the bible. shot is the
// fingerprint that goes into the key, not the shot being rendered.
func (p *Pipeline) drawStill(
	ctx context.Context, run *runState, t costTarget, step string,
	bible domain.StoryBible, shot domain.Shot, aspect domain.AspectRatio,
) (data []byte, key string, err error) {
	chars := make([]domain.Character, 0, len(shot.Characters))
	var refs []ports.RefImage
	var refSums []string
	for _, id := range shot.Characters {
		c, _ := bible.Character(id) // existence checked by the domain
		chars = append(chars, c)
		for _, ref := range c.RefImages {
			data, err := p.refImage(ctx, run, ref.Key)
			if err != nil {
				return nil, "", fmt.Errorf("reference image %s of character %s: %w", ref.Key, c.ID, err)
			}
			refs = append(refs, ports.RefImage{CharacterID: c.ID, Data: data})
			refSums = append(refSums, sum(data))
		}
	}
	req := ports.KeyframeRequest{Shot: shot, Characters: chars, Style: p.Style, Aspect: aspect, References: refs}
	// The reference bytes are keyed by their hash: a sheet or a user
	// reference that changes must change the picture.
	keyMaterial := struct {
		Provider   string
		Shot       domain.Shot
		Characters []domain.Character
		Style      string
		Aspect     domain.AspectRatio
		References []string
	}{p.Images.Name(), req.Shot, chars, p.Style, aspect, refSums}
	return p.cached(ctx, run, t, step, keyMaterial, generation{
		provider: p.Images.Name(),
		estimate: func() (float64, error) { return p.Images.EstimateKeyframe(ctx, req) },
		call:     func(ctx context.Context) (outcome, error) { return single(p.Images.Keyframe(ctx, req)) },
	})
}

// Image steps, as they appear in the ledger. StepAssemble is the chapter
// step that cuts the stills and the voice into one file.
const (
	StepCharacterSheet = "charsheet"
	StepKeyframe       = "keyframe"
	StepAssemble       = "assemble"
)

// assemble loads each shot's picture and voice and cuts them into one file
// through the cache. T0 uses the source panel; every other tier uses the
// keyframe, held for the duration speech fixed. T2/T3 clips are not the
// picture: phase 0's cutter lays stills, and a fake clip is not a video.
func (p *Pipeline) assemble(ctx context.Context, run *runState, chapterID string, scenes []domain.Scene) (string, error) {
	if p.Assembler == nil {
		return "", errors.New("assembler is not configured")
	}
	req, err := p.assembleRequest(ctx, run.aspect, scenes)
	if err != nil {
		return "", err
	}
	_, key, err := p.cached(ctx, run, forChapter(chapterID), StepAssemble, assembleKey(p.Assembler.Name(), req), generation{
		provider: p.Assembler.Name(),
		estimate: func() (float64, error) { return p.Assembler.EstimateAssemble(ctx, req) },
		call:     func(ctx context.Context) (outcome, error) { return single(p.Assembler.Assemble(ctx, req)) },
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

func (p *Pipeline) assembleRequest(ctx context.Context, aspect domain.AspectRatio, scenes []domain.Scene) (ports.AssembleRequest, error) {
	req := ports.AssembleRequest{Aspect: aspect}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			shot, err := p.assembleShot(ctx, s)
			if err != nil {
				return ports.AssembleRequest{}, fmt.Errorf("shot %s: %w", s.ID, err)
			}
			req.Shots = append(req.Shots, shot)
		}
	}
	return req, nil
}

func (p *Pipeline) assembleShot(ctx context.Context, s domain.Shot) (ports.AssembleShot, error) {
	kind := domain.AssetKeyframe
	if s.Tier == domain.TierMotionComic {
		kind = domain.AssetPanel
	}
	ref, ok := firstAsset(s, kind)
	if !ok {
		return ports.AssembleShot{}, fmt.Errorf("no %s asset", kind)
	}
	img, err := p.Store.Get(ctx, ref.Key)
	if err != nil {
		return ports.AssembleShot{}, fmt.Errorf("load %s: %w", kind, err)
	}
	lines := make([]ports.AssembleLine, len(s.Dialogue))
	for i, l := range s.Dialogue {
		if l.AudioKey == "" {
			return ports.AssembleShot{}, fmt.Errorf("line %d: no audio", i+1)
		}
		audio, err := p.Store.Get(ctx, l.AudioKey)
		if err != nil {
			return ports.AssembleShot{}, fmt.Errorf("line %d: load audio: %w", i+1, err)
		}
		lines[i] = ports.AssembleLine{StartSec: l.StartSec, Audio: audio}
	}
	return ports.AssembleShot{ID: s.ID, DurationSec: s.DurationSec, Image: img, Lines: lines}, nil
}

// assembleKey is what changes the file. The bytes are hashed, not stored in
// the key: a keyframe is large, and its hash already identifies it.
func assembleKey(name string, req ports.AssembleRequest) any {
	shots := make([]assembleKeyShot, len(req.Shots))
	for i, s := range req.Shots {
		lines := make([]assembleKeyLine, len(s.Lines))
		for j, l := range s.Lines {
			lines[j] = assembleKeyLine{StartSec: l.StartSec, Audio: sum(l.Audio)}
		}
		shots[i] = assembleKeyShot{DurationSec: s.DurationSec, Image: sum(s.Image), Lines: lines}
	}
	return struct {
		Assembler string
		Aspect    domain.AspectRatio
		Shots     []assembleKeyShot
	}{name, req.Aspect, shots}
}

type assembleKeyShot struct {
	DurationSec float64
	Image       string
	Lines       []assembleKeyLine
}

type assembleKeyLine struct {
	StartSec float64
	Audio    string
}

// characterSheets gives every character that appears in a keyframe of this
// chapter a generated reference sheet, so its looks hold from shot to shot.
// The sheet is drawn from Appearance and the project style, stored as a
// ref_image asset and listed in Character.RefImages; renderShot then passes
// it to every keyframe of that character. A sheet belongs to the project,
// not to a shot: it is booked with forProject and never in Shot.CostUSD.
//
// A sheet the pipeline generated earlier is replaced by the one for the
// current appearance and style (a cache hit if neither changed). A character
// with reference images the user supplied gets no sheet: those references
// win. A character without an appearance gets none either: there is nothing
// to draw from.
//
// The references of the characters in keep stay as they are, even a sheet
// that no longer matches the appearance. Video has no such characters.
func (p *Pipeline) characterSheets(
	ctx context.Context, run *runState, projectID string, bible *domain.StoryBible, scenes []domain.Scene, keep map[string]bool,
) error {
	needed := map[string]bool{}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			if !s.Tier.NeedsKeyframe() {
				continue
			}
			for _, id := range s.Characters {
				needed[id] = true
			}
		}
	}
	for i := range bible.Characters {
		c := &bible.Characters[i]
		if !needed[c.ID] || keep[c.ID] {
			continue
		}
		var supplied []domain.AssetRef
		for _, ref := range c.RefImages {
			if !isGeneratedSheet(ref) {
				supplied = append(supplied, ref)
			}
		}
		if len(supplied) > 0 || strings.TrimSpace(c.Appearance) == "" {
			c.RefImages = supplied
			continue
		}
		req := ports.CharacterSheetRequest{Appearance: c.Appearance, Style: p.Style}
		keyMaterial := struct {
			Provider string
			Request  ports.CharacterSheetRequest
		}{p.Images.Name(), req}
		data, key, err := p.cached(ctx, run, forProject(projectID), StepCharacterSheet, keyMaterial, generation{
			provider: p.Images.Name(),
			estimate: func() (float64, error) { return p.Images.EstimateCharacterSheet(ctx, req) },
			call:     func(ctx context.Context) (outcome, error) { return single(p.Images.CharacterSheet(ctx, req)) },
		})
		if err != nil {
			return fmt.Errorf("character sheet for %s: %w", c.ID, err)
		}
		putRef(run, key, data)
		c.RefImages = []domain.AssetRef{{Kind: domain.AssetRefImage, Key: key}}
	}
	return nil
}

// isGeneratedSheet reports whether ref is a sheet made by characterSheets
// rather than a reference the user supplied.
func isGeneratedSheet(ref domain.AssetRef) bool {
	return ref.Kind == domain.AssetRefImage && strings.HasPrefix(ref.Key, StepCharacterSheet+"/")
}

// refImage returns the bytes of a reference image, reading the store at
// most once per key and run.
func (p *Pipeline) refImage(ctx context.Context, run *runState, key string) ([]byte, error) {
	if data, ok := run.refs[key]; ok {
		return data, nil
	}
	data, err := p.Store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("load: %w", err)
	}
	putRef(run, key, data)
	return data, nil
}

// putRef remembers a reference image for this run. run.refs is nil when
// renderShot or characterSheets is called without runChapter, which is
// what normally allocates the map.
func putRef(run *runState, key string, data []byte) {
	if run.refs == nil {
		run.refs = map[string][]byte{}
	}
	run.refs[key] = data
}

// voice speaks every line of the shot in the voice the project cast and
// fixes the shot's timing from the audio. The length is read from the audio
// bytes on cache hits as well, so a rerun fixes the same duration and the
// clip stays cached. The i-th speech asset of the shot is the i-th line,
// which also names it in Line.AudioKey.
func (p *Pipeline) voice(ctx context.Context, run *runState, cast domain.VoiceCast, s *domain.Shot) error {
	audio := make([]domain.LineAudio, 0, len(s.Dialogue))
	for i, line := range s.Dialogue {
		req := ports.SpeechRequest{
			Voice: cast.Voice(line.CharacterID), Speaker: line.CharacterID, Text: line.Text, Mood: s.Mood,
		}
		// Take is in the key, so a rejected shot is voiced anew as well.
		keyMaterial := struct {
			Provider string
			Take     int
			Request  ports.SpeechRequest
		}{p.Speech.Name(), s.Take, req}
		data, key, err := p.cached(ctx, run, forShot(s), "speech", keyMaterial, generation{
			provider: p.Speech.Name(),
			estimate: func() (float64, error) { return p.Speech.EstimateSpeak(ctx, req) },
			call:     func(ctx context.Context) (outcome, error) { return single(p.Speech.Speak(ctx, req)) },
		})
		if err != nil {
			return err
		}
		sec, err := p.Speech.Duration(data)
		if err != nil {
			return fmt.Errorf("speech: %s: line %d: audio length: %w", p.Speech.Name(), i+1, err)
		}
		audio = append(audio, domain.LineAudio{Key: key, DurationSec: sec})
		s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetSpeech, Key: key})
	}
	return s.MarkVoiced(audio)
}

// costTarget is what a generation is booked against: a shot, or a whole
// chapter or project for steps that run before shots exist.
type costTarget struct {
	shotID    string
	chapterID string
	projectID string
	shotCost  *float64 // the shot's running CostUSD; nil for other targets
}

func forShot(s *domain.Shot) costTarget { return costTarget{shotID: s.ID, shotCost: &s.CostUSD} }

// forChapter books a chapter step, such as an LLM call over the chapter.
func forChapter(id string) costTarget { return costTarget{chapterID: id} }

// forProject books a project step, such as a character sheet.
func forProject(id string) costTarget { return costTarget{projectID: id} }

func (t costTarget) String() string {
	switch {
	case t.chapterID != "":
		return "chapter " + t.chapterID
	case t.projectID != "":
		return "project " + t.projectID
	}
	return "shot " + t.shotID
}

// entry starts a ledger entry of step for the asset under key.
func (t costTarget) entry(step, key string) LedgerEntry {
	return LedgerEntry{ShotID: t.shotID, ChapterID: t.chapterID, ProjectID: t.projectID, Step: step, Key: key}
}

// cached returns the stored blob for keyMaterial or generates and stores it.
// Every call, cached or not, is written to the ledger. A cache miss reserves
// the estimated cost in the run budget before the provider is called; if the
// budget would be exceeded the provider is not called at all.
//
// Each billed response gets its own ledger entry with its attempt number.
// A call that fails after billed attempts is booked like a successful one
// and then returns its error: the money is gone either way. A failed call
// that reports no cost is assumed unbilled and only drops its reservation.
//
// Every call leaves exactly one log record, see logStep.
func (p *Pipeline) cached(
	ctx context.Context, run *runState, t costTarget, step string, keyMaterial any, gen generation,
) (_ []byte, _ string, err error) {
	var (
		key   string
		rec   stepLog
		attrs = run.stepAttrs(t, step)
	)
	defer func() { p.logStep(ctx, attrs, gen.provider, key, rec, err) }()

	raw, err := json.Marshal(keyMaterial)
	if err != nil {
		return nil, "", fmt.Errorf("%s: key material: %w", step, err)
	}
	key = step + "/" + sum(raw)

	ok, err := p.Store.Exists(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("%s: cache lookup: %w", step, err)
	}
	if ok {
		rec.cache = cacheHit
		data, err := p.Store.Get(ctx, key)
		if err != nil {
			return nil, "", fmt.Errorf("%s: cache read: %w", step, err)
		}
		hit := t.entry(step, key)
		hit.Cached = true
		run.ledger.Add(hit)
		return data, key, nil
	}

	rec.cache = cacheMiss
	estimate, err := gen.estimate()
	if err != nil {
		return nil, "", fmt.Errorf("%s: estimate cost: %w", step, err)
	}
	if err := run.budget.reserve(t.shotID, step, estimate); err != nil {
		var be *BudgetError
		if errors.As(err, &be) {
			be.ChapterID, be.ProjectID = t.chapterID, t.projectID
		}
		return nil, "", err
	}
	// A call may take minutes: this record shows what the run waits for.
	p.logger().LogAttrs(ctx, slog.LevelDebug, "calling provider", append(slices.Clone(attrs),
		slog.String("provider", gen.provider), slog.Float64("estimate_usd", estimate))...)
	elapsed := p.stopwatch(ctx)
	out, callErr := gen.call(withLogAttrs(ctx, attrs))
	rec.called, rec.duration = true, elapsed()
	attempts := append([]attempt(nil), out.attempts...)
	if len(attempts) == 0 {
		if callErr != nil && out.CostUSD == 0 {
			run.budget.cancel(estimate) // a single failed response, unbilled
			return nil, "", fmt.Errorf("%s %s: generate: %w", step, t, callErr)
		}
		attempts = []attempt{{costUSD: out.CostUSD}}
	}
	// The money is spent once the provider answered, so it is recorded
	// before the store write that may still fail. A bogus reported cost
	// (NaN, negative, infinite) is booked at the call's estimate, marked
	// estimated, and stops the run.
	var costErr error
	total := 0.0
	for i := range attempts {
		a := &attempts[i]
		if !validUSD(a.costUSD) {
			if costErr == nil {
				costErr = fmt.Errorf("%s %s: %w: attempt %d reported %v from %s",
					step, t, ErrInvalidCost, i+1, a.costUSD, out.Provider)
			}
			a.costUSD, a.estimated = estimate, true
		}
		total += a.costUSD
	}
	var checkErr error
	if callErr == nil && costErr == nil && gen.check != nil {
		if err := gen.check(out.Data); err != nil {
			checkErr = fmt.Errorf("%s %s: result rejected, not cached: %w", step, t, err)
		}
	}
	if used := callErr == nil && costErr == nil && checkErr == nil; used {
		attempts[len(attempts)-1].rejected = false
	} else {
		for i := range attempts {
			attempts[i].rejected = true
		}
	}
	run.budget.settle(estimate, total)
	rec.costUSD, rec.attempts = total, len(attempts)
	if t.shotCost != nil {
		*t.shotCost += total
	}
	for i, a := range attempts {
		e := t.entry(step, key)
		e.Provider, e.CostUSD, e.Attempt, e.Rejected, e.Estimated = out.Provider, a.costUSD, i+1, a.rejected, a.estimated
		run.ledger.Add(e)
	}
	// Every billed attempt reaches the journal before anything else: before
	// the error of a failed call is returned, and before the asset reaches
	// the store. Storing first would let a process killed in between leave
	// a paid asset that every later run takes from the cache as free. The
	// asset is stored even if the journal write failed: it is paid for.
	// See docs/adr/0013-run-journal.md.
	recErr := p.checkpoint(ctx, run)
	if callErr != nil {
		return nil, "", errors.Join(fmt.Errorf("%s %s: generate (billed $%.4f): %w", step, t, total, callErr), costErr, recErr)
	}
	if costErr != nil {
		return nil, "", errors.Join(costErr, recErr)
	}
	if checkErr != nil {
		return nil, "", errors.Join(checkErr, recErr)
	}
	if err := p.Store.Put(ctx, key, out.Data, out.ContentType); err != nil {
		return nil, "", errors.Join(fmt.Errorf("%s: store: %w", step, err), recErr)
	}
	if recErr != nil {
		return nil, "", fmt.Errorf("%s: %w", step, recErr)
	}
	return out.Data, key, nil
}

// fingerprint is the part of a shot that affects generation. Status, assets,
// cost and per-line audio change during rendering and must not change cache
// keys; the shot duration fixed from speech stays in.
func fingerprint(s domain.Shot) domain.Shot {
	s.Status = ""
	s.Assets = nil
	s.CostUSD = 0
	lines := make([]domain.Line, len(s.Dialogue))
	for i, l := range s.Dialogue {
		lines[i] = domain.Line{CharacterID: l.CharacterID, Text: l.Text}
	}
	if s.Dialogue != nil {
		s.Dialogue = lines
	}
	return s
}

// keyframeFingerprint leaves the duration out as well: a still does not
// depend on it, so a recast voice of another length does not redraw it.
func keyframeFingerprint(fp domain.Shot) domain.Shot {
	fp.DurationSec = 0
	return fp
}

func firstAsset(s domain.Shot, kind domain.AssetKind) (domain.AssetRef, bool) {
	for _, a := range s.Assets {
		if a.Kind == kind {
			return a, true
		}
	}
	return domain.AssetRef{}, false
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
