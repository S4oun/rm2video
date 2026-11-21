package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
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

// Shot timing. Speech is generated before the keyframe and the clip, and
// fixes how long the shot lasts. See docs/adr/0008-voice-first.md.
const (
	// MaxShotSec is the longest a shot may last.
	MaxShotSec = 20.0
	// MinShotSec is the shortest a shot may last, voiced or not: a still
	// needs time to be read.
	MinShotSec = 1.5
	// SpeechPadSec is the silence added around a shot's speech, split
	// between a lead-in before the first line and a tail after the last.
	SpeechPadSec = 0.5
	// LineGapSec is the pause between consecutive lines of one shot.
	LineGapSec = 0.3
)

// ErrSpeechTooLong means a shot's lines do not fit in MaxShotSec once
// voiced. The shot has to be split. Errors carrying it also match ErrInvalid.
var ErrSpeechTooLong = errors.New("speech does not fit in one shot")

// allowed lists legal transitions. A shot is voiced first, because speech
// fixes its duration, then keyframed, then animated if its tier needs a
// video model. Tier-specific limits are in Shot.canMove. A rejected shot
// goes back to planned to be regenerated; an approved shot is final until
// rejected by a reviewer.
var allowed = map[ShotStatus][]ShotStatus{
	ShotPlanned:   {ShotVoiced},
	ShotVoiced:    {ShotKeyframed, ShotRejected},
	ShotKeyframed: {ShotAnimated, ShotApproved, ShotRejected},
	ShotAnimated:  {ShotApproved, ShotRejected},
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
	ID      string `json:"id"`
	SceneID string `json:"scene_id"`
	Order   int    `json:"order"`
	// DurationSec is planned by the screenwriter and fixed by MarkVoiced
	// from the voiced lines before the keyframe and the clip are made.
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

// Transition moves the shot to a new status if the move is legal. The
// voiced status is reached only through MarkVoiced, which also fixes the
// duration: a shot must not be keyframed or animated for a guessed length.
func (s *Shot) Transition(to ShotStatus) error {
	if to == ShotVoiced {
		return invalidf("shot %s: %s is set by MarkVoiced, which fixes the duration from speech", s.ID, to)
	}
	return s.move(to)
}

// MarkVoiced fixes the shot's duration from its voiced lines and moves it
// from planned to voiced. lineSec holds the length of each line's audio in
// seconds, in the order of Dialogue.
//
// A voiced shot lasts as long as its speech, plus LineGapSec between lines
// and SpeechPadSec around them, rounded up to 0.1 s and at least
// MinShotSec; the planned duration is ignored. A shot without lines keeps
// the planned duration, raised to MinShotSec. Speech longer than MaxShotSec
// is ErrSpeechTooLong.
func (s *Shot) MarkVoiced(lineSec []float64) error {
	if len(lineSec) != len(s.Dialogue) {
		return invalidf("shot %s: %d voiced lines for %d lines of dialogue", s.ID, len(lineSec), len(s.Dialogue))
	}
	d, err := s.voicedDuration(lineSec)
	if err != nil {
		return err
	}
	if err := s.move(ShotVoiced); err != nil {
		return err
	}
	s.DurationSec = d
	return nil
}

func (s Shot) voicedDuration(lineSec []float64) (float64, error) {
	if len(lineSec) == 0 {
		return max(s.DurationSec, MinShotSec), nil
	}
	total := SpeechPadSec + LineGapSec*float64(len(lineSec)-1)
	for i, sec := range lineSec {
		if !(sec > 0) || math.IsInf(sec, 1) { // also rejects NaN
			return 0, invalidf("shot %s: line %d: invalid audio length %v", s.ID, i+1, sec)
		}
		total += sec
	}
	// Rounding keeps durations readable and stable; the epsilon stops a
	// float error from adding a tenth to an exact value.
	d := max(math.Ceil(total*10-1e-9)/10, MinShotSec)
	if d > MaxShotSec {
		return 0, fmt.Errorf("%w: shot %s: %w: needs %.1fs, a shot lasts at most %.0fs",
			ErrInvalid, s.ID, ErrSpeechTooLong, d, MaxShotSec)
	}
	return d, nil
}

// Rendered reports whether every generation step of the shot's tier is
// done: the keyframe for T0 and T1, the clip for T2 and T3.
func (s Shot) Rendered() bool {
	switch s.Status {
	case ShotAnimated, ShotApproved:
		return true
	case ShotKeyframed:
		return !s.Tier.NeedsVideoModel()
	}
	return false
}

func (s *Shot) move(to ShotStatus) error {
	if !s.canMove(to) {
		return invalidf("shot %s (%s): transition %s -> %s is not allowed", s.ID, s.Tier, s.Status, to)
	}
	if s.Status == ShotRejected && to == ShotPlanned {
		s.startRetake()
	}
	s.Status = to
	return nil
}

// canMove checks the transition table and the tier: only T2 and T3 are
// animated, and they cannot be approved before they are.
func (s Shot) canMove(to ShotStatus) bool {
	if !slices.Contains(allowed[s.Status], to) {
		return false
	}
	if s.Status == ShotKeyframed {
		switch to {
		case ShotAnimated:
			return s.Tier.NeedsVideoModel()
		case ShotApproved:
			return !s.Tier.NeedsVideoModel()
		}
	}
	return true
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
	if s.DurationSec <= 0 || s.DurationSec > MaxShotSec {
		return invalidf("shot %s: duration %.1fs out of range (0, %.0f]", s.ID, s.DurationSec, MaxShotSec)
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
