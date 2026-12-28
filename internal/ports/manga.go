package ports

import (
	"context"
	"encoding/json"

	"rm2video/internal/domain"
)

// CharacterBibleRequest asks for the characters of one chapter as they are
// drawn. Prev is the bible so far, without reference images: every character
// in it must be kept under the same id and name.
type CharacterBibleRequest struct {
	Chapter domain.Chapter
	Prev    domain.CharacterBible
}

// LayoutRequest asks for the pages and panels of one chapter.
type LayoutRequest struct {
	Chapter    domain.Chapter
	Bible      domain.CharacterBible // without reference images
	ReadingDir domain.ReadingDir
	Style      domain.MangaStyle
	// Revision, if set, asks to fix an earlier answer instead of writing a
	// new one.
	Revision *LayoutRevision
}

// LayoutRevision is an answer that broke rules of domain.LintMangaChapter.
type LayoutRevision struct {
	Attempt    int // 1 for the first correction
	Previous   domain.MangaChapter
	Violations []domain.LintViolation
}

// MangaStoryboarder turns a chapter into a storyboard in two passes: first
// who is in it and how they look, then pages and panels that refer to them.
//
// Name and the Estimate* methods follow the same rules as in StoryAnalyzer.
// An implementation answers with a structure that passes the domain's
// Validate, retrying on its own if a model returns something else. The rules
// of the linter are the pipeline's: it asks again with a Revision.
type MangaStoryboarder interface {
	Name() string
	EstimateCharacterBible(ctx context.Context, req CharacterBibleRequest) (float64, error)
	ExtractCharacterBible(ctx context.Context, req CharacterBibleRequest) (domain.CharacterBible, LLMCall, error)
	EstimateLayout(ctx context.Context, req LayoutRequest) (float64, error)
	WriteLayout(ctx context.Context, req LayoutRequest) (domain.MangaChapter, LLMCall, error)
}

// PanelImage is the clean picture of one panel, without any lettering.
type PanelImage struct {
	PanelID string
	Data    []byte
}

// ComposeRequest is one page ready for the typesetter. Panels holds one
// picture per Page.Panels, in the same order. Only fields that change the
// page belong here: the pipeline hashes them into the cache key.
type ComposeRequest struct {
	Page   domain.MangaPage
	Panels []PanelImage
}

// ComposedPage is a finished page: Generated.Data is a PNG.
type ComposedPage struct {
	Generated
	// BalloonsLayout is the JSON document that says where each balloon
	// went. The pipeline stores and exports it as is: its format belongs to
	// the typesetter.
	BalloonsLayout json.RawMessage
}

// PageComposer lays panels out on a page and draws the balloons and sound
// effects over them.
//
// Name identifies the recipe (tool, fonts, page size) and is part of the
// cache key. EstimateCompose must not be lower than what Compose will be
// billed; a local typesetter bills nothing.
type PageComposer interface {
	Name() string
	EstimateCompose(ctx context.Context, req ComposeRequest) (float64, error)
	Compose(ctx context.Context, req ComposeRequest) (ComposedPage, error)
}

// CropRequest is one illustration of the source document.
type CropRequest struct {
	Image []byte // PNG or JPEG
}

// Portrait is what a RefCropper found. Generated.Data is a PNG of the head and
// shoulders, set only if Faces is 1: with several heads nobody can tell whose
// portrait is wanted.
type Portrait struct {
	Generated
	Faces int // heads found; more than one may be reported as 2
}

// RefCropper cuts the portrait of a character out of an illustration, for the
// image generator to take the face from. A picture without a head is a result,
// not an error.
//
// Name identifies the tool and its settings and is part of the cache key.
// EstimateCrop must not be lower than what Crop will be billed; a local tool
// bills nothing.
type RefCropper interface {
	Name() string
	EstimateCrop(ctx context.Context, req CropRequest) (float64, error)
	Crop(ctx context.Context, req CropRequest) (Portrait, error)
}

// MangaRepository persists what a manga run made of a chapter. LoadManga
// returns ErrNotFound, wrapped, for a chapter that was never saved, and so
// does LoadMangaStart. The start is kept apart from the result: it is saved
// before the first paid call, so a run that fails later can be repeated.
type MangaRepository interface {
	SaveManga(ctx context.Context, projectID string, m domain.MangaAdaptation) error
	LoadManga(ctx context.Context, projectID string, chapterIndex int) (domain.MangaAdaptation, error)
	SaveMangaStart(ctx context.Context, projectID string, s domain.MangaStart) error
	LoadMangaStart(ctx context.Context, projectID string, chapterIndex int) (domain.MangaStart, error)
}
