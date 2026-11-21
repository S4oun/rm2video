package domain

import (
	"encoding/json"
	"fmt"
)

// RenderTier is how expensively a shot is rendered.
// See docs/adr/0004-render-tiers.md.
type RenderTier string

const (
	TierMotionComic RenderTier = "T0" // original manga panel + camera moves
	TierStillMotion RenderTier = "T1" // generated keyframe + 2.5D motion
	TierI2V         RenderTier = "T2" // keyframe animated by an image-to-video model
	TierHero        RenderTier = "T3" // I2V with audio / lip-sync, several takes
)

// Valid reports whether t is a known tier.
func (t RenderTier) Valid() bool {
	switch t {
	case TierMotionComic, TierStillMotion, TierI2V, TierHero:
		return true
	}
	return false
}

// NeedsKeyframe reports whether the tier generates a keyframe image.
func (t RenderTier) NeedsKeyframe() bool { return t != TierMotionComic }

// NeedsVideoModel reports whether the tier calls an image-to-video model.
func (t RenderTier) NeedsVideoModel() bool { return t == TierI2V || t == TierHero }

// ShotStatus is the lifecycle state of a shot.
type ShotStatus string

const (
	ShotPlanned   ShotStatus = "planned"
	ShotKeyframed ShotStatus = "keyframed"
	ShotAnimated  ShotStatus = "animated"
	ShotVoiced    ShotStatus = "voiced"
	ShotApproved  ShotStatus = "approved"
	ShotRejected  ShotStatus = "rejected"
)

// allowed lists legal transitions. A rejected shot goes back to planned
// to be regenerated; an approved shot is final until rejected by a reviewer.
var allowed = map[ShotStatus][]ShotStatus{
	ShotPlanned:   {ShotKeyframed, ShotVoiced},
	ShotKeyframed: {ShotAnimated, ShotVoiced, ShotRejected},
	ShotAnimated:  {ShotVoiced, ShotRejected},
	ShotVoiced:    {ShotApproved, ShotRejected},
	ShotApproved:  {ShotRejected},
	ShotRejected:  {ShotPlanned},
}

// Line is one spoken line in a shot.
type Line struct {
	CharacterID string `json:"character_id"` // empty means narrator
	Text        string `json:"text"`
}

// Shot is the smallest unit that is generated, reviewed and regenerated.
type Shot struct {
	ID          string     `json:"id"`
	SceneID     string     `json:"scene_id"`
	Order       int        `json:"order"`
	DurationSec float64    `json:"duration_sec"`
	Tier        RenderTier `json:"tier"`
	Camera      string     `json:"camera"`
	Characters  []string   `json:"characters"`
	LocationID  string     `json:"location_id,omitempty"`
	Action      string     `json:"action"`
	Dialogue    []Line     `json:"dialogue,omitempty"`
	Mood        string     `json:"mood,omitempty"`
	Status      ShotStatus `json:"status"`
	// Take counts regenerations. It is part of every cache key, so a
	// rejected shot is generated anew instead of served from cache.
	Take    int        `json:"take"`
	Assets  []AssetRef `json:"assets,omitempty"`
	CostUSD float64    `json:"cost_usd"`
}

// Transition moves the shot to a new status if the move is legal.
func (s *Shot) Transition(to ShotStatus) error {
	for _, next := range allowed[s.Status] {
		if next == to {
			if s.Status == ShotRejected && to == ShotPlanned {
				s.startRetake()
			}
			s.Status = to
			return nil
		}
	}
	return invalidf("shot %s: transition %s -> %s is not allowed", s.ID, s.Status, to)
}

// startRetake bumps the take and drops generated assets. Source panels and
// reference images are inputs, not outputs, so they are kept.
func (s *Shot) startRetake() {
	s.Take++
	kept := s.Assets[:0:0]
	for _, a := range s.Assets {
		if a.Kind == AssetPanel || a.Kind == AssetRefImage {
			kept = append(kept, a)
		}
	}
	s.Assets = kept
}

// Validate checks the shot against itself and the Story Bible.
func (s Shot) Validate(b StoryBible) error {
	if s.ID == "" {
		return invalidf("shot id is empty")
	}
	if !s.Tier.Valid() {
		return invalidf("shot %s: unknown tier %q", s.ID, s.Tier)
	}
	if s.DurationSec <= 0 || s.DurationSec > 20 {
		return invalidf("shot %s: duration %.1fs out of range (0, 20]", s.ID, s.DurationSec)
	}
	for _, id := range s.Characters {
		if _, ok := b.Character(id); !ok {
			return invalidf("shot %s: character %q is not in the story bible", s.ID, id)
		}
	}
	for _, l := range s.Dialogue {
		if l.CharacterID == "" {
			continue
		}
		if _, ok := b.Character(l.CharacterID); !ok {
			return invalidf("shot %s: speaker %q is not in the story bible", s.ID, l.CharacterID)
		}
	}
	if s.LocationID != "" && !b.HasLocation(s.LocationID) {
		return invalidf("shot %s: location %q is not in the story bible", s.ID, s.LocationID)
	}
	return nil
}

// Scene groups consecutive shots.
type Scene struct {
	ID        string `json:"id"`
	ChapterID string `json:"chapter_id"`
	Summary   string `json:"summary"`
	Shots     []Shot `json:"shots"`
}

// Validate checks every shot of the scene.
func (sc Scene) Validate(b StoryBible) error {
	if len(sc.Shots) == 0 {
		return invalidf("scene %s has no shots", sc.ID)
	}
	for _, s := range sc.Shots {
		if s.SceneID != sc.ID {
			return invalidf("shot %s belongs to scene %s, not %s", s.ID, s.SceneID, sc.ID)
		}
		if err := s.Validate(b); err != nil {
			return err
		}
	}
	return nil
}

// MarshalJSON writes an empty character list as [] instead of null, as the
// contract in contracts/scenes.schema.json requires.
func (s Shot) MarshalJSON() ([]byte, error) {
	type plain Shot
	if s.Characters == nil {
		s.Characters = []string{}
	}
	b, err := json.Marshal(plain(s))
	if err != nil {
		return nil, fmt.Errorf("marshal shot %s: %w", s.ID, err)
	}
	return b, nil
}

// ValidatePlan checks a chapter's shot list: at least one scene, every
// scene valid against the bible, scene and shot ids unique. Ids address
// shots in the ledger and in review, so a duplicate is ambiguous.
func ValidatePlan(scenes []Scene, b StoryBible) error {
	if len(scenes) == 0 {
		return invalidf("the chapter has no scenes")
	}
	seen := map[string]bool{}
	for _, sc := range scenes {
		if err := sc.Validate(b); err != nil {
			return err
		}
		if seen[sc.ID] {
			return invalidf("duplicate id %q in the shot list", sc.ID)
		}
		seen[sc.ID] = true
		for _, s := range sc.Shots {
			if seen[s.ID] {
				return invalidf("duplicate id %q in the shot list", s.ID)
			}
			seen[s.ID] = true
		}
	}
	return nil
}
