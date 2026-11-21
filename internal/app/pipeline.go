// Package app holds the use cases. It orchestrates domain objects through
// ports and owns cross-cutting rules: idempotent generation, cost accounting
// and provider routing. It must not import adapters (enforced by archtest).
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

var (
	// ErrNoProvider means no registered video provider supports the tier.
	ErrNoProvider = errors.New("no video provider for tier")
	// ErrPanelRequired means a T0 shot has no source panel to animate.
	ErrPanelRequired = errors.New("T0 shot requires a source panel asset")
)

// Pipeline runs one chapter through every stage. Fields are ports, so any
// stage can be swapped for a real provider or a fake without touching logic.
type Pipeline struct {
	Analyzer ports.StoryAnalyzer
	Writer   ports.Screenwriter
	Images   ports.ImageGenerator
	Video    *VideoRouter
	Speech   ports.SpeechSynth
	Store    ports.AssetStore
	Repo     ports.ProjectRepository
	Style    string

	// MaxUSD caps what one RunChapter call may spend on providers. It must
	// be positive: there is no unlimited mode. Cache hits cost nothing and
	// never count against it. See docs/adr/0006-run-budget.md.
	MaxUSD float64
}

// Result is what one chapter run produced.
type Result struct {
	Project domain.Project
	Scenes  []domain.Scene
	Ledger  Ledger
	// Runtime is the chapter's length against Project.TargetSec, known
	// once every shot is voiced.
	Runtime domain.Runtime
}

// runState is what one RunChapter call accumulates while rendering.
type runState struct {
	ledger Ledger
	budget *budget
}

// generation is one provider call: what it is expected to cost and how to
// make it.
type generation struct {
	estimate func() (float64, error)
	call     func() (ports.Generated, error)
}

// RunChapter extracts the bible, writes scenes and renders every shot.
// Running it twice with the same inputs and store generates nothing new:
// every generation is cached by a content-addressed key.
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
func (p *Pipeline) RunChapter(ctx context.Context, proj domain.Project, index int) (Result, error) {
	b, err := newBudget(p.MaxUSD)
	if err != nil {
		return Result{}, err
	}
	run := &runState{budget: b}

	// Checked before the first provider call: a project that is invalid, in
	// particular one without declared source rights, sends nothing to a
	// provider and spends nothing. See docs/adr/0007-project-rights.md.
	if err := proj.Validate(); err != nil {
		return Result{}, err
	}

	ch, err := proj.Chapter(index)
	if err != nil {
		return Result{}, err
	}

	bible, err := p.Analyzer.ExtractBible(ctx, []domain.Chapter{ch}, proj.Bible)
	if err != nil {
		return Result{}, fmt.Errorf("extract story bible: %w", err)
	}
	proj.Bible = bible
	if err := proj.Validate(); err != nil {
		return Result{}, err
	}
	// Saved before any voice is needed: the owner casts voices by the
	// character ids in this bible, even if this run stops on a missing one.
	if err := p.Repo.SaveProject(ctx, proj); err != nil {
		return Result{}, fmt.Errorf("save project: %w", err)
	}

	scenes, err := p.Writer.WriteScenes(ctx, ch, proj.Bible, proj.Mode)
	if err != nil {
		return Result{}, fmt.Errorf("write scenes: %w", err)
	}
	for _, sc := range scenes {
		if err := sc.Validate(proj.Bible); err != nil {
			return Result{}, fmt.Errorf("screenwriter output: %w", err)
		}
	}

	// Every shot is voiced before any is drawn: speech fixes the durations,
	// and a chapter that runs over its target stops here, before the
	// expensive steps (docs/adr/0008-voice-first.md).
	for i := range scenes {
		for j := range scenes[i].Shots {
			if err := p.voice(ctx, run, proj.Voices, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger}, fmt.Errorf("voice shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}
	runtime := domain.ChapterRuntime(scenes, proj.TargetSec)
	if err := runtime.Check(); err != nil {
		// The voiced script is saved, with every line's timing, so the
		// owner can see what to cut.
		if serr := p.Repo.SaveScenes(ctx, proj.ID, index, scenes); serr != nil {
			err = errors.Join(err, fmt.Errorf("save scenes: %w", serr))
		}
		return Result{Ledger: run.ledger, Runtime: runtime}, err
	}
	for i := range scenes {
		for j := range scenes[i].Shots {
			if err := p.renderShot(ctx, run, proj.Bible, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger, Runtime: runtime}, fmt.Errorf("render shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}

	if err := p.Repo.SaveProject(ctx, proj); err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime}, fmt.Errorf("save project: %w", err)
	}
	if err := p.Repo.SaveScenes(ctx, proj.ID, index, scenes); err != nil {
		return Result{Ledger: run.ledger, Runtime: runtime}, fmt.Errorf("save scenes: %w", err)
	}
	return Result{Project: proj, Scenes: scenes, Ledger: run.ledger, Runtime: runtime}, nil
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
		chars := make([]domain.Character, 0, len(s.Characters))
		for _, id := range s.Characters {
			c, _ := bible.Character(id) // existence checked by Shot.Validate
			chars = append(chars, c)
		}
		req := ports.KeyframeRequest{Shot: keyframeFingerprint(fp), Characters: chars, Style: p.Style}
		data, key, err := p.cached(ctx, run, s, "keyframe", req, generation{
			estimate: func() (float64, error) { return p.Images.EstimateKeyframe(ctx, req) },
			call:     func() (ports.Generated, error) { return p.Images.Keyframe(ctx, req) },
		})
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
	_, key, err := p.cached(ctx, run, s, "animate", keyMaterial, generation{
		estimate: func() (float64, error) { return prov.EstimateAnimate(ctx, req) },
		call:     func() (ports.Generated, error) { return prov.Animate(ctx, req) },
	})
	if err != nil {
		return err
	}
	s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetClip, Key: key})
	return s.Transition(domain.ShotAnimated)
}

// voice speaks every line of the shot in the voice the project cast and
// fixes the shot's timing from the audio. The length is read from the audio
// bytes on cache hits as well, so a rerun fixes the same duration and the
// clip stays cached.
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
		data, key, err := p.cached(ctx, run, s, "speech", keyMaterial, generation{
			estimate: func() (float64, error) { return p.Speech.EstimateSpeak(ctx, req) },
			call:     func() (ports.Generated, error) { return p.Speech.Speak(ctx, req) },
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

// cached returns the stored blob for keyMaterial or generates and stores it.
// Every call, cached or not, is written to the ledger. A cache miss reserves
// the estimated cost in the run budget before the provider is called; if the
// budget would be exceeded the provider is not called at all.
func (p *Pipeline) cached(
	ctx context.Context, run *runState, s *domain.Shot, step string, keyMaterial any, gen generation,
) ([]byte, string, error) {
	raw, err := json.Marshal(keyMaterial)
	if err != nil {
		return nil, "", fmt.Errorf("%s: key material: %w", step, err)
	}
	key := step + "/" + sum(raw)

	ok, err := p.Store.Exists(ctx, key)
	if err != nil {
		return nil, "", fmt.Errorf("%s: cache lookup: %w", step, err)
	}
	if ok {
		data, err := p.Store.Get(ctx, key)
		if err != nil {
			return nil, "", fmt.Errorf("%s: cache read: %w", step, err)
		}
		run.ledger.Add(LedgerEntry{ShotID: s.ID, Step: step, Cached: true})
		return data, key, nil
	}

	estimate, err := gen.estimate()
	if err != nil {
		return nil, "", fmt.Errorf("%s: estimate cost: %w", step, err)
	}
	if err := run.budget.reserve(s.ID, step, estimate); err != nil {
		return nil, "", err
	}
	out, err := gen.call()
	if err != nil {
		run.budget.cancel(estimate)
		return nil, "", fmt.Errorf("%s: generate: %w", step, err)
	}
	// The money is spent once the provider answered, so it is recorded
	// before the store write that may still fail. A bogus reported cost is
	// recorded at the estimate and stops the run.
	cost := out.CostUSD
	var costErr error
	if !validUSD(cost) {
		costErr = fmt.Errorf("%s: %w: %v from %s", step, ErrInvalidCost, cost, out.Provider)
		cost = estimate
	}
	run.budget.settle(estimate, cost)
	s.CostUSD += cost
	run.ledger.Add(LedgerEntry{ShotID: s.ID, Step: step, Provider: out.Provider, CostUSD: cost})
	if costErr != nil {
		return nil, "", costErr
	}
	if err := p.Store.Put(ctx, key, out.Data, out.ContentType); err != nil {
		return nil, "", fmt.Errorf("%s: store: %w", step, err)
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
