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
	"strings"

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
}

// Result is what one chapter run produced.
type Result struct {
	Project domain.Project
	Scenes  []domain.Scene
	Ledger  Ledger
}

// Generation steps. Each one prefixes its cache keys.
const (
	stepCharacterSheet = "charsheet"
	stepKeyframe       = "keyframe"
	stepAnimate        = "animate"
	stepSpeech         = "speech"
)

// runState is what one RunChapter call accumulates while rendering.
type runState struct {
	ledger Ledger
	budget *budget
	refs   map[string][]byte // reference images by asset key, loaded once per run
	aspect domain.AspectRatio
}

// target is what a generation is billed to: a shot or a character. The
// ledger and budget errors name it.
type target struct {
	shotID      string
	characterID string
	cost        *float64 // accumulates spend on the target; nil if not tracked
}

func shotTarget(s *domain.Shot) target { return target{shotID: s.ID, cost: &s.CostUSD} }

func characterTarget(id string) target { return target{characterID: id} }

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
	run := &runState{budget: b, refs: map[string][]byte{}, aspect: proj.Aspect}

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

	scenes, err := p.Writer.WriteScenes(ctx, ch, proj.Bible, proj.Mode)
	if err != nil {
		return Result{}, fmt.Errorf("write scenes: %w", err)
	}
	for _, sc := range scenes {
		if err := sc.Validate(proj.Bible); err != nil {
			return Result{}, fmt.Errorf("screenwriter output: %w", err)
		}
	}

	if err := p.characterSheets(ctx, run, &proj.Bible, scenes); err != nil {
		return Result{Ledger: run.ledger}, err
	}

	for i := range scenes {
		for j := range scenes[i].Shots {
			if err := p.renderShot(ctx, run, proj.Bible, &scenes[i].Shots[j]); err != nil {
				return Result{Ledger: run.ledger}, fmt.Errorf("render shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}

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
		var refs []ports.RefImage
		var refSums []string
		for _, id := range s.Characters {
			c, _ := bible.Character(id) // existence checked by Shot.Validate
			chars = append(chars, c)
			for _, ref := range c.RefImages {
				data, err := p.refImage(ctx, run, ref.Key)
				if err != nil {
					return fmt.Errorf("reference image %s of character %s: %w", ref.Key, c.ID, err)
				}
				refs = append(refs, ports.RefImage{CharacterID: c.ID, Data: data})
				refSums = append(refSums, sum(data))
			}
		}
		req := ports.KeyframeRequest{Shot: fp, Characters: chars, Style: p.Style, Aspect: run.aspect, References: refs}
		// The reference bytes are keyed by their hash: a sheet or a user
		// reference that changes must change the keyframe.
		keyMaterial := struct {
			Provider   string
			Shot       domain.Shot
			Characters []domain.Character
			Style      string
			Aspect     domain.AspectRatio
			References []string
		}{p.Images.Name(), fp, chars, p.Style, run.aspect, refSums}
		data, key, err := p.cached(ctx, run, shotTarget(s), stepKeyframe, keyMaterial, generation{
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
		_, key, err := p.cached(ctx, run, shotTarget(s), stepAnimate, keyMaterial, generation{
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
		_, key, err := p.cached(ctx, run, shotTarget(s), stepSpeech, req, generation{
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

// characterSheets gives every character that appears in a keyframe of this
// chapter a generated reference sheet, so its looks hold from shot to shot.
// The sheet is drawn from Appearance and the project style, stored as a
// ref_image asset and listed in Character.RefImages; renderShot then passes
// it to every keyframe of that character.
//
// A sheet the pipeline generated earlier is replaced by the one for the
// current appearance and style (a cache hit if neither changed). A character
// with reference images the user supplied gets no sheet: those references
// win. A character without an appearance gets none either: there is nothing
// to draw from.
func (p *Pipeline) characterSheets(ctx context.Context, run *runState, bible *domain.StoryBible, scenes []domain.Scene) error {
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
		if !needed[c.ID] {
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
		data, key, err := p.cached(ctx, run, characterTarget(c.ID), stepCharacterSheet, keyMaterial, generation{
			estimate: func() (float64, error) { return p.Images.EstimateCharacterSheet(ctx, req) },
			call:     func() (ports.Generated, error) { return p.Images.CharacterSheet(ctx, req) },
		})
		if err != nil {
			return fmt.Errorf("character sheet for %s: %w", c.ID, err)
		}
		run.refs[key] = data
		c.RefImages = []domain.AssetRef{{Kind: domain.AssetRefImage, Key: key}}
	}
	return nil
}

// isGeneratedSheet reports whether ref is a sheet made by characterSheets
// rather than a reference the user supplied.
func isGeneratedSheet(ref domain.AssetRef) bool {
	return ref.Kind == domain.AssetRefImage && strings.HasPrefix(ref.Key, stepCharacterSheet+"/")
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
	run.refs[key] = data
	return data, nil
}

// cached returns the stored blob for keyMaterial or generates and stores it.
// Every call, cached or not, is written to the ledger against t. A cache
// miss reserves the estimated cost in the run budget before the provider is
// called; if the budget would be exceeded the provider is not called at all.
func (p *Pipeline) cached(
	ctx context.Context, run *runState, t target, step string, keyMaterial any, gen generation,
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
		run.ledger.Add(LedgerEntry{ShotID: t.shotID, CharacterID: t.characterID, Step: step, Cached: true})
		return data, key, nil
	}

	estimate, err := gen.estimate()
	if err != nil {
		return nil, "", fmt.Errorf("%s: estimate cost: %w", step, err)
	}
	if err := run.budget.reserve(t, step, estimate); err != nil {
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
	if t.cost != nil {
		*t.cost += cost
	}
	run.ledger.Add(LedgerEntry{
		ShotID: t.shotID, CharacterID: t.characterID, Step: step, Provider: out.Provider, CostUSD: cost,
	})
	if costErr != nil {
		return nil, "", costErr
	}
	if err := p.Store.Put(ctx, key, out.Data, out.ContentType); err != nil {
		return nil, "", fmt.Errorf("%s: store: %w", step, err)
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
