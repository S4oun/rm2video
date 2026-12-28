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

// ErrNotSignedIn means a provider cannot be used until whoever runs the
// program signs in to it. Adapters wrap it.
var ErrNotSignedIn = errors.New("the provider is not signed in")

// ErrAnswerWithheld means an adapter dropped an answer because it had private
// data of whoever runs the program in it. Adapters wrap it and quote nothing.
var ErrAnswerWithheld = errors.New("the answer of the provider is withheld")

// Generated is the raw output of any generative provider.
type Generated struct {
	Data        []byte
	ContentType string
	Provider    string  // e.g. "fake", "seedance-2.5", "kling-4.0"
	CostUSD     float64 // what this single call cost
	// Estimated means CostUSD is an upper bound, not a bill: the call failed
	// after the provider may have done and billed the work (a timeout, a
	// cut-off or unusable answer). An adapter returns such a Generated
	// together with the error, so the money is booked rather than lost.
	Estimated bool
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

// RefImage is the content of one reference picture. The pipeline loads it
// from the asset store, so adapters never read the store themselves.
type RefImage struct {
	CharacterID string
	Data        []byte
}

// KeyframeRequest asks for one still image of a shot. Shot.DurationSec and
// the line timings are zero: a still does not depend on them, and keeping
// them out of the request keeps them out of the keyframe cache key.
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
// what the call will be billed, every internal retry included: an
// underestimate lets a run overspend.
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
// (docs/adr/0009-voice-first.md).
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

// AssembleLine is one voice-over placed StartSec seconds into its shot.
type AssembleLine struct {
	StartSec float64
	Audio    []byte // WAV, as SpeechSynth.Speak returned it
}

// AssembleShot is one rendered still held for DurationSec, with the shot's
// voice lines. Shots are played in the order they appear in AssembleRequest.
type AssembleShot struct {
	ID          string
	DurationSec float64
	Image       []byte // the keyframe (or the source panel for T0)
	Lines       []AssembleLine
}

// AssembleRequest is one chapter ready to be cut into a single video.
// Aspect is the project's frame format. Only fields that change the file
// belong here: the pipeline hashes them into the cache key.
type AssembleRequest struct {
	Aspect domain.AspectRatio
	Shots  []AssembleShot
}

// Assembler cuts rendered stills and voice-over into one video file.
//
// Name identifies the recipe (tool, codecs, frame size). It is part of the
// cache key, so a different recipe never serves an older file.
// EstimateAssemble must not be lower than what Assemble will be billed. A
// local encoder bills nothing. See docs/adr/0015-ffmpeg-assembler.md.
type Assembler interface {
	Name() string
	EstimateAssemble(ctx context.Context, req AssembleRequest) (float64, error)
	Assemble(ctx context.Context, req AssembleRequest) (Generated, error)
}

// AssetStore keeps binaries by content-addressed key.
type AssetStore interface {
	Exists(ctx context.Context, key string) (bool, error)
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, data []byte, contentType string) error
}

// ErrNotFound is what ProjectRepository loads return, wrapped, for a project
// or chapter that was never saved. Any other load error means saved state
// exists but cannot be read, and must not be taken for a fresh start.
var ErrNotFound = errors.New("not found")

// ProjectRepository persists projects and their scenes. A load returns what
// the last save wrote (docs/adr/0012-review-loop.md).
type ProjectRepository interface {
	SaveProject(ctx context.Context, p domain.Project) error
	SaveScenes(ctx context.Context, projectID string, chapterIndex int, scenes []domain.Scene) error
	LoadProject(ctx context.Context, projectID string) (domain.Project, error)
	LoadScenes(ctx context.Context, projectID string, chapterIndex int) ([]domain.Scene, error)
}
