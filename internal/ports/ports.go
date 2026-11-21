// Package ports declares the interfaces the application needs from the
// outside world. Adapters implement them; the app package depends only on
// these interfaces, never on a concrete provider. See docs/adr/0001.
package ports

import (
	"context"

	"rm2video/internal/domain"
)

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

// KeyframeRequest asks for one still image of a shot. Shot.DurationSec and
// the line timings are zero: a still does not depend on them, and keeping
// them out of the request keeps them out of the keyframe cache key.
type KeyframeRequest struct {
	Shot       domain.Shot
	Characters []domain.Character // resolved from the bible, with ref images
	Style      string
}

// ImageGenerator produces keyframes and character sheets.
//
// Every generative port pairs a call with an Estimate* method. The pipeline
// asks for the estimate before the call and refuses to spend past the run
// budget (docs/adr/0006-run-budget.md). An estimate must not be lower than
// what the call will be billed: an underestimate lets a run overspend.
type ImageGenerator interface {
	EstimateKeyframe(ctx context.Context, req KeyframeRequest) (float64, error)
	Keyframe(ctx context.Context, req KeyframeRequest) (Generated, error)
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
	// Voice is the provider voice the project cast for the speaker
	// (domain.VoiceCast). Empty means nobody was cast: the adapter uses
	// its default for Speaker or fails if it has none.
	Voice string
	// Speaker is the character id, empty for the narrator. Adapters use it
	// to pick a stable default voice.
	Speaker string
	Text    string
	Mood    string
}

// SpeechSynth is a TTS backend. Speech is generated before the keyframe and
// the clip: the length of a shot's audio fixes the shot's duration
// (docs/adr/0008-voice-first.md).
type SpeechSynth interface {
	// Name identifies the provider and its output format. It is part of
	// the speech cache key, so switching providers does not serve audio
	// made by the previous one.
	Name() string
	EstimateSpeak(ctx context.Context, req SpeechRequest) (float64, error)
	Speak(ctx context.Context, req SpeechRequest) (Generated, error)
	// Duration returns the length in seconds of audio that Speak returned.
	// It is pure: no I/O, the same bytes always give the same length. The
	// pipeline calls it on fresh and on cached audio alike, so a rerun
	// fixes the same duration and hits the same animation cache key.
	Duration(audio []byte) (float64, error)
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
