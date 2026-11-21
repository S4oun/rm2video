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

// NarratorVoice is used for lines without a speaker.
const NarratorVoice = "narrator"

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

	// Runs records every run before its first provider call: when, on
	// which declared rights, with which limit, how it ended and what it
	// paid for. Clock timestamps the records. Both are required.
	// See docs/adr/0013-run-journal.md.
	Runs  ports.RunJournal
	Clock ports.Clock
}

// Result is what one chapter run produced.
type Result struct {
	Project domain.Project
	Scenes  []domain.Scene
	Ledger  Ledger
	RunID   string // the run's record in Pipeline.Runs; empty if none was made
}

// runState is what one RunChapter call accumulates while rendering.
type runState struct {
	ledger Ledger
	budget *budget
	record ports.RunRecord // as written when the run started
	// paidBefore is what earlier runs of the chapter paid, by asset key.
	paidBefore map[string]float64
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

	run, err := p.startRun(ctx, b, proj, index)
	if err != nil {
		return Result{}, err
	}
	res, err := p.runChapter(ctx, run, proj, ch, index)
	res.RunID = run.record.ID
	return res, p.finishRun(ctx, run, err)
}

// runChapter is RunChapter after the run is recorded.
func (p *Pipeline) runChapter(
	ctx context.Context, run *runState, proj domain.Project, ch domain.Chapter, index int,
) (Result, error) {
	bible, err := p.Analyzer.ExtractBible(ctx, []domain.Chapter{ch}, proj.Bible)
	if err != nil {
		return Result{}, fmt.Errorf("extract story bible: %w", err)
	}
	proj.Bible = bible
	if err := proj.Validate(); err != nil {
		return Result{}, err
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

	for i := range scenes {
		for j := range scenes[i].Shots {
			if err := p.renderShot(ctx, run, proj.Bible, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger}, fmt.Errorf("render shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}
	run.chargeShots(scenes)

	if err := p.Repo.SaveProject(ctx, proj); err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("save project: %w", err)
	}
	if err := p.Repo.SaveScenes(ctx, proj.ID, index, scenes); err != nil {
		return Result{Ledger: run.ledger}, fmt.Errorf("save scenes: %w", err)
	}
	return Result{Project: proj, Scenes: scenes, Ledger: run.ledger}, nil
}

func (p *Pipeline) renderShot(ctx context.Context, run *runState, bible domain.StoryBible, s *domain.Shot) error {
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
		req := ports.KeyframeRequest{Shot: fp, Characters: chars, Style: p.Style}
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

	if s.Tier.NeedsVideoModel() {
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
		if err := s.Transition(domain.ShotAnimated); err != nil {
			return err
		}
	}

	for _, line := range s.Dialogue {
		voice := NarratorVoice
		if c, ok := bible.Character(line.CharacterID); ok && c.VoiceID != "" {
			voice = c.VoiceID
		}
		req := ports.SpeechRequest{VoiceID: voice, Text: line.Text, Mood: s.Mood}
		_, key, err := p.cached(ctx, run, s, "speech", req, generation{
			estimate: func() (float64, error) { return p.Speech.EstimateSpeak(ctx, req) },
			call:     func() (ports.Generated, error) { return p.Speech.Speak(ctx, req) },
		})
		if err != nil {
			return err
		}
		s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetSpeech, Key: key})
	}
	return s.Transition(domain.ShotVoiced)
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
		run.ledger.Add(LedgerEntry{ShotID: s.ID, Step: step, Cached: true, Key: key})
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
	run.ledger.Add(LedgerEntry{ShotID: s.ID, Step: step, Provider: out.Provider, CostUSD: cost, Key: key})
	if costErr != nil {
		return nil, "", costErr
	}
	// The payment reaches the journal before the asset reaches the store.
	// The other order lets a process killed in between leave a paid asset
	// that every later run takes from the cache as free. The asset is
	// stored even if the journal write failed: it is paid for.
	recErr := p.checkpoint(ctx, run)
	if err := p.Store.Put(ctx, key, out.Data, out.ContentType); err != nil {
		return nil, "", errors.Join(fmt.Errorf("%s: store: %w", step, err), recErr)
	}
	if recErr != nil {
		return nil, "", fmt.Errorf("%s: %w", step, recErr)
	}
	return out.Data, key, nil
}

// fingerprint is the part of a shot that affects generation. Status, assets
// and cost change during rendering and must not change cache keys.
func fingerprint(s domain.Shot) domain.Shot {
	s.Status = ""
	s.Assets = nil
	s.CostUSD = 0
	return s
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
