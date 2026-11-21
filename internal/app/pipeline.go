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
}

// Result is what one chapter run produced.
type Result struct {
	Project domain.Project
	Scenes  []domain.Scene
	Ledger  Ledger
}

// RunChapter extracts the bible, writes scenes and renders every shot.
// Running it twice with the same inputs and store generates nothing new:
// every generation is cached by a content-addressed key.
func (p *Pipeline) RunChapter(ctx context.Context, proj domain.Project, index int) (Result, error) {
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

	var led Ledger
	for i := range scenes {
		for j := range scenes[i].Shots {
			if err := p.renderShot(ctx, proj.Bible, &scenes[i].Shots[j], &led); err != nil {
				return Result{}, fmt.Errorf("render shot %s: %w", scenes[i].Shots[j].ID, err)
			}
		}
	}

	if err := p.Repo.SaveProject(ctx, proj); err != nil {
		return Result{}, fmt.Errorf("save project: %w", err)
	}
	if err := p.Repo.SaveScenes(ctx, proj.ID, index, scenes); err != nil {
		return Result{}, fmt.Errorf("save scenes: %w", err)
	}
	return Result{Project: proj, Scenes: scenes, Ledger: led}, nil
}

func (p *Pipeline) renderShot(ctx context.Context, bible domain.StoryBible, s *domain.Shot, led *Ledger) error {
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
		data, key, err := p.cached(ctx, led, s, "keyframe", req, func() (ports.Generated, error) {
			return p.Images.Keyframe(ctx, req)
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
		_, key, err := p.cached(ctx, led, s, "animate", keyMaterial, func() (ports.Generated, error) {
			return prov.Animate(ctx, req)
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
		_, key, err := p.cached(ctx, led, s, "speech", req, func() (ports.Generated, error) {
			return p.Speech.Speak(ctx, req)
		})
		if err != nil {
			return err
		}
		s.Assets = append(s.Assets, domain.AssetRef{Kind: domain.AssetSpeech, Key: key})
	}
	return s.Transition(domain.ShotVoiced)
}

// cached returns the stored blob for keyMaterial or generates and stores it.
// Every call, cached or not, is written to the ledger.
func (p *Pipeline) cached(
	ctx context.Context, led *Ledger, s *domain.Shot, step string, keyMaterial any,
	gen func() (ports.Generated, error),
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
		led.Add(LedgerEntry{ShotID: s.ID, Step: step, Cached: true})
		return data, key, nil
	}

	out, err := gen()
	if err != nil {
		return nil, "", fmt.Errorf("%s: generate: %w", step, err)
	}
	if err := p.Store.Put(ctx, key, out.Data, out.ContentType); err != nil {
		return nil, "", fmt.Errorf("%s: store: %w", step, err)
	}
	s.CostUSD += out.CostUSD
	led.Add(LedgerEntry{ShotID: s.ID, Step: step, Provider: out.Provider, CostUSD: out.CostUSD})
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
