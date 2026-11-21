// Package ports declares the interfaces the application needs from the
// outside world. Adapters implement them; the app package depends only on
// these interfaces, never on a concrete provider. See docs/adr/0001.
package ports

import (
	"context"
	"errors"

	"rm2video/internal/domain"
)

// ErrContentPolicy means a provider declined the request under its content
// policy. Unlike a transient failure it will not succeed on retry with the
// same input, so adapters return it unretried and wrapped with the
// provider's reason. Match it with errors.Is.
var ErrContentPolicy = errors.New("provider refused the request under its content policy")

// Generated is the raw output of any generative provider.
type Generated struct {
	Data        []byte
	ContentType string
	Provider    string  // e.g. "fake", "seedance-2.5", "kling-4.0"
	CostUSD     float64 // what this single call cost
}

// StoryAnalyzer builds or extends the Story Bible from source chapters.
type StoryAnalyzer interface {
	ExtractBible(ctx context.Context, chapters []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, error)
}

// Screenwriter turns a chapter into scenes with planned shots.
// Implementations must only reference ids that exist in the bible.
type Screenwriter interface {
	WriteScenes(ctx context.Context, ch domain.Chapter, bible domain.StoryBible, mode domain.AdaptationMode) ([]domain.Scene, error)
}

// RefImage is the content of one reference picture. The pipeline loads it
// from the asset store, so adapters never read the store themselves.
type RefImage struct {
	CharacterID string
	Data        []byte
}

// KeyframeRequest asks for one still image of a shot.
type KeyframeRequest struct {
	Shot       domain.Shot
	Characters []domain.Character // resolved from the bible, with ref images
	Style      string
	Aspect     domain.AspectRatio // frame format of the project
	// References holds the bytes of every Characters[i].RefImages, in the
	// order of Characters and then of RefImages.
	References []RefImage
}

// CharacterSheetRequest asks for a reference sheet of one character: the
// same person from several angles on a plain background, used later as a
// reference for every keyframe the character appears in. Only fields that
// change the picture belong here: they form the cache key.
type CharacterSheetRequest struct {
	Appearance string
	Style      string
}

// ImageGenerator produces keyframes and character sheets.
//
// Name identifies the provider and model; it is part of every image cache
// key, so switching models never serves another model's picture.
//
// Every generative port pairs a call with an Estimate* method. The pipeline
// asks for the estimate before the call and refuses to spend past the run
// budget (docs/adr/0006-run-budget.md). An estimate must not be lower than
// what the call will be billed: an underestimate lets a run overspend.
type ImageGenerator interface {
	Name() string
	EstimateKeyframe(ctx context.Context, req KeyframeRequest) (float64, error)
	Keyframe(ctx context.Context, req KeyframeRequest) (Generated, error)
	EstimateCharacterSheet(ctx context.Context, req CharacterSheetRequest) (float64, error)
	CharacterSheet(ctx context.Context, req CharacterSheetRequest) (Generated, error)
}

// AnimateRequest asks an image-to-video model to animate a keyframe.
type AnimateRequest struct {
	Shot      domain.Shot
	Keyframe  []byte
	WithAudio bool
}

// VideoProvider is one image-to-video backend. Several can be registered;
// the router picks one per shot. See docs/adr/0003-provider-adapters.md.
type VideoProvider interface {
	Name() string
	Supports(tier domain.RenderTier) bool
	EstimateAnimate(ctx context.Context, req AnimateRequest) (float64, error)
	Animate(ctx context.Context, req AnimateRequest) (Generated, error)
}

// SpeechRequest asks for one spoken line.
type SpeechRequest struct {
	VoiceID string
	Text    string
	Mood    string
}

// SpeechSynth is a TTS backend.
type SpeechSynth interface {
	EstimateSpeak(ctx context.Context, req SpeechRequest) (float64, error)
	Speak(ctx context.Context, req SpeechRequest) (Generated, error)
}

// AssetStore keeps binaries by content-addressed key.
type AssetStore interface {
	Exists(ctx context.Context, key string) (bool, error)
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, data []byte, contentType string) error
}

// ProjectRepository persists projects and their scenes.
type ProjectRepository interface {
	SaveProject(ctx context.Context, p domain.Project) error
	SaveScenes(ctx context.Context, projectID string, chapterIndex int, scenes []domain.Scene) error
}
