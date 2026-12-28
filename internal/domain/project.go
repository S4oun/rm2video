// Package domain holds the core model of RM2Video: projects, the Story Bible,
// scenes and shots. It has no dependencies on other internal packages and no
// I/O. Every rule that must hold regardless of providers lives here.
package domain

import (
	"errors"
	"fmt"
	"strings"
)

// AdaptationMode decides how a chapter is turned into video.
type AdaptationMode string

const (
	// ModeRecap is a narrator voice over illustrative shots.
	ModeRecap AdaptationMode = "recap"
	// ModeDramatization voices dialogue per character.
	ModeDramatization AdaptationMode = "dramatization"
)

// Valid reports whether m is a known mode.
func (m AdaptationMode) Valid() bool {
	return m == ModeRecap || m == ModeDramatization
}

// SourceKind is the type of the original work.
type SourceKind string

const (
	SourceRanobe SourceKind = "ranobe"
	SourceManga  SourceKind = "manga"
)

// RightsBasis is the ground on which the project owner may adapt the source
// work. It is a declaration by the owner, not something the system verifies.
// See docs/adr/0007-project-rights.md.
type RightsBasis string

const (
	// RightsOwn means the owner wrote or drew the source work.
	RightsOwn RightsBasis = "own"
	// RightsLicensed means the rights holder gave permission to adapt it.
	RightsLicensed RightsBasis = "licensed"
	// RightsPublicDomain means the work is not protected by copyright.
	RightsPublicDomain RightsBasis = "public_domain"
)

// Valid reports whether r is a known basis. The empty value is not valid:
// rights are never assumed.
func (r RightsBasis) Valid() bool {
	return r == RightsOwn || r == RightsLicensed || r == RightsPublicDomain
}

// AspectRatio is the frame format of the video, width:height. Every
// keyframe is drawn in it and the assembled video is cut to it, so it is
// part of the keyframe cache key.
type AspectRatio string

const (
	// AspectVertical is the Shorts, Reels and TikTok format.
	AspectVertical   AspectRatio = "9:16"
	AspectHorizontal AspectRatio = "16:9"
	AspectSquare     AspectRatio = "1:1"
)

// Valid reports whether a is a known format. The empty value is not valid:
// the frame format is set by the project, not guessed by a step.
func (a AspectRatio) Valid() bool {
	return a == AspectVertical || a == AspectHorizontal || a == AspectSquare
}

// Chapter is one unit of source material.
type Chapter struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// ErrEmptyChapter means a chapter has no text to adapt: it is empty or only
// whitespace. Such a chapter must not reach a provider, which would bill
// for it. Errors carrying it also match ErrInvalid.
var ErrEmptyChapter = errors.New("chapter has no text")

// Validate checks that the chapter has text to adapt.
func (c Chapter) Validate() error {
	if strings.TrimSpace(c.Text) == "" {
		return fmt.Errorf("%w: chapter %d (%s): %w", ErrInvalid, c.Index, c.ID, ErrEmptyChapter)
	}
	return nil
}

// Project is the aggregate root: one source work being adapted.
type Project struct {
	ID       string         `json:"id"`
	Title    string         `json:"title"`
	Source   SourceKind     `json:"source"`
	Mode     AdaptationMode `json:"mode"`
	Rights   RightsBasis    `json:"rights"`
	Aspect   AspectRatio    `json:"aspect_ratio"`
	Chapters []Chapter      `json:"chapters"`
	Bible    StoryBible     `json:"story_bible"`
	// Voices is cast by the project owner, not by the story analyzer: an
	// LLM does not know which voices a TTS provider has.
	Voices VoiceCast `json:"voices"`
}

// VoiceCast assigns provider voices to the speakers of a project. A voice is
// the TTS provider's own id or name, so recasting is needed when the
// provider changes. See docs/adr/0010-local-tts.md.
type VoiceCast struct {
	Narrator   string            `json:"narrator,omitempty"`
	Characters map[string]string `json:"characters,omitempty"` // character id → voice
}

// Voice returns the voice cast for a speaker, where an empty characterID is
// the narrator. An empty result means nobody was cast: the TTS adapter then
// uses its default for that speaker, if it has one.
func (c VoiceCast) Voice(characterID string) string {
	if characterID == "" {
		return c.Narrator
	}
	return c.Characters[characterID]
}

func (c VoiceCast) validate() error {
	for id, voice := range c.Characters {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(voice) == "" {
			return invalidf("voice cast: empty character id or voice (%q: %q)", id, voice)
		}
	}
	return nil
}

// ErrInvalid is wrapped by every validation error in this package.
var ErrInvalid = errors.New("invalid")

// ErrRightsRequired means the project does not say on what basis its source
// may be adapted. Such a project must not be run. Errors carrying it also
// match ErrInvalid.
var ErrRightsRequired = errors.New("source rights are not declared")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// ValidateSource checks what every adaptation of the source needs, video or
// manga: an id, declared rights, a known kind, chapters and a valid bible.
func (p Project) ValidateSource() error {
	if p.ID == "" {
		return invalidf("project id is empty")
	}
	if p.Rights == "" {
		return fmt.Errorf("%w: project %s: %w (want %s, %s or %s)",
			ErrInvalid, p.ID, ErrRightsRequired, RightsOwn, RightsLicensed, RightsPublicDomain)
	}
	if !p.Rights.Valid() {
		return invalidf("project %s: unknown rights basis %q (want %s, %s or %s)",
			p.ID, p.Rights, RightsOwn, RightsLicensed, RightsPublicDomain)
	}
	if p.Source != SourceRanobe && p.Source != SourceManga {
		return invalidf("unknown source kind %q", p.Source)
	}
	if len(p.Chapters) == 0 {
		return invalidf("project %s has no chapters", p.ID)
	}
	return p.Bible.Validate()
}

// Validate checks project-level invariants of a video project.
func (p Project) Validate() error {
	if err := p.ValidateSource(); err != nil {
		return err
	}
	if !p.Aspect.Valid() {
		return invalidf("project %s: unknown frame format %q (want %s, %s or %s)",
			p.ID, p.Aspect, AspectVertical, AspectHorizontal, AspectSquare)
	}
	if !p.Mode.Valid() {
		return invalidf("unknown adaptation mode %q", p.Mode)
	}
	if err := p.Voices.validate(); err != nil {
		return fmt.Errorf("project %s: %w", p.ID, err)
	}
	return nil
}

// CheckContinues reports whether running a chapter of p may continue the
// scenes saved for it with the project saved. The scenes were written from
// that chapter's text in that adaptation mode; with either changed they no
// longer belong to p, and keeping them silently would render the old story.
func (p Project) CheckContinues(saved Project, index int) error {
	if p.Mode != saved.Mode {
		return invalidf("project %s: saved scenes were written in %s mode, not %s", p.ID, saved.Mode, p.Mode)
	}
	now, err := p.Chapter(index)
	if err != nil {
		return err
	}
	was, err := saved.Chapter(index)
	if err != nil {
		return fmt.Errorf("saved project %s: %w", p.ID, err)
	}
	if now.Text != was.Text {
		return invalidf("project %s: the text of chapter %d changed since its scenes were saved", p.ID, index)
	}
	return nil
}

// Chapter returns the chapter at the given index.
func (p Project) Chapter(index int) (Chapter, error) {
	for _, c := range p.Chapters {
		if c.Index == index {
			return c, nil
		}
	}
	return Chapter{}, invalidf("chapter %d not found", index)
}
