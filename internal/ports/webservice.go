package ports

import (
	"context"
	"errors"

	"rm2video/internal/domain"
)

// ErrExists is what ProjectStore.CreateProject returns, wrapped, for an id
// that is taken.
var ErrExists = errors.New("already exists")

// ProjectStore keeps the projects of the web service: uploaded sources and
// exported pages (docs/adr/0021-http-api-serve.md). What a pipeline saves of
// a chapter is in MangaRepository, over the same projects.
//
// Everything that was never saved is ErrNotFound, wrapped. Ids are checked by
// the caller with domain.ValidateServiceID; an implementation must still not
// let one lead outside its storage.
type ProjectStore interface {
	// CreateProject saves a new project. Its Chapters are ignored.
	CreateProject(ctx context.Context, p domain.WebProject) error
	// WebProject returns a project with its chapters by index.
	WebProject(ctx context.Context, projectID string) (domain.WebProject, error)
	// WebProjects returns every project, by id. Those that cannot be read are
	// left out and named in the error: a list that is not nil can be used.
	WebProjects(ctx context.Context) ([]domain.WebProject, error)

	// AddChapter saves a source as the next chapter of the project and
	// returns ch with its ID and Index. No other chapter gets the same ones,
	// even if it is added at the same moment.
	AddChapter(ctx context.Context, projectID string, ch domain.WebChapter, source []byte) (domain.WebChapter, error)
	// SetDrawn records the settings the pages of a chapter were made with.
	SetDrawn(ctx context.Context, projectID string, chapterIndex int, s domain.MangaSettings) error
	// ChapterSource returns the uploaded file.
	ChapterSource(ctx context.Context, projectID string, chapterIndex int) ([]byte, error)

	// ProjectBible returns the character bible the chapters share.
	ProjectBible(ctx context.Context, projectID string) (domain.CharacterBible, error)

	// PageNumbers lists the exported pages of a chapter in order, none if it
	// was not exported.
	PageNumbers(ctx context.Context, projectID string, chapterIndex int) ([]int, error)
	// PagePNG returns one exported page.
	PagePNG(ctx context.Context, projectID string, chapterIndex, page int) ([]byte, error)
	// ChapterCBZ returns the exported archive.
	ChapterCBZ(ctx context.Context, projectID string, chapterIndex int) ([]byte, error)
}

// JobStore keeps the jobs of the web service.
type JobStore interface {
	// CreateJob saves a new job and returns the id it was given.
	CreateJob(ctx context.Context, j domain.Job) (string, error)
	// UpdateJob replaces a job that CreateJob saved.
	UpdateJob(ctx context.Context, j domain.Job) error
	// Job returns one job, ErrNotFound, wrapped, if there is none.
	Job(ctx context.Context, id string) (domain.Job, error)
	// Jobs returns the jobs of a project, or of all projects if projectID is
	// empty, oldest first. Like WebProjects it returns what it can read together
	// with an error about the rest.
	Jobs(ctx context.Context, projectID string) ([]domain.Job, error)
}
