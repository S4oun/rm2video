package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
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
// fixes how long the shot lasts. See docs/adr/0009-voice-first.md.
const (
	// MaxShotSec is the longest a shot may last.
	MaxShotSec = 20.0
	// MinShotSec is the shortest a voiced shot may last: a one-word line
	// still needs time for the picture to be read. A shot without lines
	// keeps the screenwriter's duration.
	MinShotSec = 1.5
	// SpeechPadSec is the silence added around a shot's speech: half of it
	// is a lead-in before the first line, half a tail after the last.
	SpeechPadSec = 0.5
	// LineGapSec is the pause between consecutive lines of one shot.
	LineGapSec = 0.3
	// MaxShotSpeechRunes is how many characters of dialogue a planned shot
	// may hold: about MaxShotSec of calm Russian narration at 13 characters
	// a second. A plan over it is rejected before anything is voiced, so a
	// screenwriter is asked to split the shot instead of paying for speech
	// that ends in ErrSpeechTooLong.
	MaxShotSpeechRunes = 250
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
	// Set by MarkVoiced: the line's audio and when it plays, in seconds
	// from the start of the shot. Subtitles and assembly read them.
	AudioKey    string  `json:"audio_key,omitempty"`
	StartSec    float64 `json:"start_sec,omitempty"`
	DurationSec float64 `json:"duration_sec,omitempty"`
}

// LineAudio is the voiced audio of one line: its asset key and length.
type LineAudio struct {
	Key         string
	DurationSec float64
}

// Shot is the smallest unit that is generated, reviewed and regenerated.
type Shot struct {
	ID      string `json:"id"`
	SceneID string `json:"scene_id"`
	Order   int    `json:"order"`
	// DurationSec is planned by the screenwriter. For a shot with lines,
	// MarkVoiced replaces it with the voiced length before the keyframe and
	// the clip are made.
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

// MarkVoiced fixes the shot's timing from its voiced lines and moves it
// from planned to voiced. audio holds each line's audio, in the order of
// Dialogue.
//
// The lines play one after another: the first starts SpeechPadSec/2 into
// the shot, the next LineGapSec after the previous ends. A voiced shot lasts
// as long as its speech plus the gaps and SpeechPadSec, rounded up to 0.1 s
// and at least MinShotSec; the planned duration is ignored. A shot without
// lines keeps the planned duration. Speech longer than MaxShotSec is
// ErrSpeechTooLong.
func (s *Shot) MarkVoiced(audio []LineAudio) error {
	if len(audio) != len(s.Dialogue) {
		return invalidf("shot %s: %d voiced lines for %d lines of dialogue", s.ID, len(audio), len(s.Dialogue))
	}
	// A copy: the dialogue slice may be shared with the screenwriter's output.
	lines := slices.Clone(s.Dialogue)
	at := SpeechPadSec / 2
	for i, a := range audio {
		if a.Key == "" {
			return invalidf("shot %s: line %d: no audio key", s.ID, i+1)
		}
		if !(a.DurationSec > 0) || math.IsInf(a.DurationSec, 1) { // also rejects NaN
			return invalidf("shot %s: line %d: invalid audio length %v", s.ID, i+1, a.DurationSec)
		}
		lines[i].AudioKey, lines[i].StartSec, lines[i].DurationSec = a.Key, at, a.DurationSec
		at += a.DurationSec + LineGapSec
	}
	d := s.DurationSec
	if len(audio) > 0 {
		// Rounding keeps durations readable and stable; the epsilon stops
		// a float error from adding a tenth to an exact value.
		total := at - LineGapSec + SpeechPadSec/2
		d = max(math.Ceil(total*10-1e-9)/10, MinShotSec)
		if d > MaxShotSec {
			return fmt.Errorf("%w: shot %s: %w: needs %.1fs, a shot lasts at most %.0fs",
				ErrInvalid, s.ID, ErrSpeechTooLong, d, MaxShotSec)
		}
	}
	if err := s.move(ShotVoiced); err != nil {
		return err
	}
	s.DurationSec, s.Dialogue = d, lines
	return nil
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

// Reviewed reports whether a reviewer has decided on the shot. A run leaves
// such a shot exactly as it is: an approval is final, and a rejected shot
// waits for its retake (docs/adr/0012-review-loop.md).
func (s Shot) Reviewed() bool {
	return s.Status == ShotApproved || s.Status == ShotRejected
}

// Replay takes a saved shot nobody has reviewed back to planned at the same
// take, so a continued run walks it through its steps again. With unchanged
// inputs every step is a cache hit and the shot ends where it was; a recast
// voice or a new style redoes just what it affects. It is not a retake: Take
// stays. A reviewed shot is not replayed.
func (s *Shot) Replay() error {
	if s.Reviewed() {
		return invalidf("shot %s is %s and is not replayed", s.ID, s.Status)
	}
	s.dropGenerated()
	s.Status = ShotPlanned
	return nil
}

func (s *Shot) move(to ShotStatus) error {
	if !s.canMove(to) {
		return invalidf("shot %s (%s): transition %s -> %s is not allowed", s.ID, s.Tier, s.Status, to)
	}
	if s.Status == ShotRejected && to == ShotPlanned {
		s.Take++
		s.dropGenerated()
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

// dropGenerated drops generated assets and line timings. Source panels and
// reference images are inputs, not outputs, so they are kept.
func (s *Shot) dropGenerated() {
	s.Dialogue = slices.Clone(s.Dialogue)
	for i := range s.Dialogue {
		s.Dialogue[i].AudioKey, s.Dialogue[i].StartSec, s.Dialogue[i].DurationSec = "", 0, 0
	}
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
	speech := 0
	for _, l := range s.Dialogue {
		speech += utf8.RuneCountInString(l.Text)
	}
	if speech > MaxShotSpeechRunes {
		return fmt.Errorf("%w: shot %s: %w: %d characters of dialogue, a shot holds at most %d (about %.0fs of speech); split the shot",
			ErrInvalid, s.ID, ErrSpeechTooLong, speech, MaxShotSpeechRunes, MaxShotSec)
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

// ValidateSaved checks scenes read back from storage: a valid plan whose
// shots are in known states. A damaged file must stop the run instead of
// being rendered or overwritten.
func ValidateSaved(scenes []Scene, b StoryBible) error {
	if err := ValidatePlan(scenes, b); err != nil {
		return err
	}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			if _, ok := allowed[s.Status]; !ok {
				return invalidf("shot %s: unknown status %q", s.ID, s.Status)
			}
			if s.Take < 0 {
				return invalidf("shot %s: negative take %d", s.ID, s.Take)
			}
		}
	}
	return nil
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
