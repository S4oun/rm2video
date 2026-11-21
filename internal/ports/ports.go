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
// policy. Adapters wrap it and do not retry: the same input will be
// declined again. Any generative adapter (LLM, image, video) returns it.
var ErrContentPolicy = errors.New("declined by the provider's content policy")

// Generated is the raw output of any generative provider.
type Generated struct {
	Data        []byte
	ContentType string
	Provider    string  // e.g. "fake", "seedance-2.5", "kling-4.0"
	CostUSD     float64 // what this single call cost
}

// LLMAttempt is one billed model response within an LLM call.
type LLMAttempt struct {
	CostUSD float64
	// Rejected means the response was paid for but not used: it failed
	// validation, was refused or truncated, or the call broke after it.
	Rejected bool
	// Estimated means the real bill is unknown, e.g. the response could
	// not be read, and CostUSD is the attempt's upper bound.
	Estimated bool
}

// LLMCall describes one structured LLM call as billed: who served it and
// every billed response, in order. An adapter that retries invalid answers
// reports each retry as its own attempt. It returns LLMCall also together
// with an error: attempts paid before the failure are still money spent.
type LLMCall struct {
	Provider string
	Attempts []LLMAttempt
}

// StoryAnalyzer builds or extends the Story Bible from source chapters.
//
// Name identifies everything that changes the output for the same input
// (provider, model, prompt). It is part of the cache key, so a different
// analyzer never gets another analyzer's cached bible. EstimateBible must
// not be lower than what ExtractBible will be billed, every retry included
// (docs/adr/0006-run-budget.md).
type StoryAnalyzer interface {
	Name() string
	EstimateBible(ctx context.Context, chapters []domain.Chapter, prev domain.StoryBible) (float64, error)
	ExtractBible(ctx context.Context, chapters []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, LLMCall, error)
}

// ScenesRequest asks for the shot list of one chapter.
type ScenesRequest struct {
	Chapter domain.Chapter
	Bible   domain.StoryBible
	Mode    domain.AdaptationMode
	// TargetSec is the intended length of the video for this chapter in
	// seconds (60 in phase 0). Zero means no target.
	TargetSec float64
}

// Screenwriter turns a chapter into scenes with planned shots.
// Implementations must only reference ids that exist in the bible.
// Name and EstimateScenes follow the same rules as in StoryAnalyzer.
type Screenwriter interface {
	Name() string
	EstimateScenes(ctx context.Context, req ScenesRequest) (float64, error)
	WriteScenes(ctx context.Context, req ScenesRequest) ([]domain.Scene, LLMCall, error)
}

// KeyframeRequest asks for one still image of a shot.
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
