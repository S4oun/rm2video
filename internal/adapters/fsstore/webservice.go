package fsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Files of the web service (docs/adr/0021-http-api-serve.md):
//
//	jobs/job-NNNNNN.json
//	projects/<id>/service/project.json         title and rights
//	projects/<id>/service/chapters/chNNN/      chapter.json and source
//	projects/<id>/bible.json                   a -bible file shared by the chapters
//
// Everything else in a project is what the CLI writes too. A project that
// only the CLI worked on is read as well: its title, rights and chapters come
// from its own files.

var (
	_ ports.ProjectStore = (*Store)(nil)
	_ ports.JobStore     = (*Store)(nil)

	jobFile    = regexp.MustCompile(`^job-([0-9]{6,})\.json$`)
	chapterDir = regexp.MustCompile(`^ch([0-9]{3,})$`)
	mangaFile  = regexp.MustCompile(`^chapter-([0-9]{3,})\.manga\.json$`)
	pageImage  = regexp.MustCompile(`^page-([0-9]{3,})\.png$`)
	pageFile   = regexp.MustCompile(`^page-([0-9]{3,})\.(?:png|balloons_layout\.json)$`)
)

// webDir is where the web service keeps its files of a project.
func (s *Store) webDir(projectID string) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "service"), nil
}

func (s *Store) webChapterDir(projectID string, index int) (string, error) {
	dir, err := s.webDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "chapters", domain.WebChapterID(index)), nil
}

// CreateProject also refuses the id of a project made by the CLI.
func (s *Store) CreateProject(ctx context.Context, p domain.WebProject) error {
	dir, err := s.webDir(p.ID)
	if err != nil {
		return err
	}
	taken := fmt.Errorf("project %s %w", p.ID, ports.ErrExists)
	if _, err := s.WebProject(ctx, p.ID); err == nil {
		return taken
	} else if !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	p.Chapters = nil
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	err = createExclusive(filepath.Join(dir, "project.json"), b)
	if errors.Is(err, fs.ErrExist) {
		return taken
	}
	return err
}

func (s *Store) WebProject(ctx context.Context, projectID string) (domain.WebProject, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return domain.WebProject{}, err
	}
	drawn, err := numbers(dir, mangaFile)
	if err != nil {
		return domain.WebProject{}, err
	}
	var p domain.WebProject
	err = s.readJSON(filepath.Join(dir, "service", "project.json"), &p)
	if errors.Is(err, ports.ErrNotFound) {
		p, err = s.cliProject(ctx, projectID, len(drawn) > 0)
	}
	if err != nil {
		return domain.WebProject{}, err
	}
	p.Chapters, err = s.webChapters(projectID, drawn)
	return p, err
}

// cliProject describes a project the service did not create. manga tells that
// it has a manga chapter; without one it needs a project.json.
func (s *Store) cliProject(ctx context.Context, projectID string, manga bool) (domain.WebProject, error) {
	p := domain.WebProject{ID: projectID, Title: projectID, FromCLI: true}
	saved, err := s.LoadProject(ctx, projectID)
	if err != nil && (!manga || !errors.Is(err, ports.ErrNotFound)) {
		return domain.WebProject{}, err
	}
	if saved.Title != "" {
		p.Title = saved.Title
	}
	// rm2v manga leaves the rights only in the run journal.
	runs, err := s.Runs(ctx, projectID)
	if err != nil {
		return domain.WebProject{}, err
	}
	p.Rights = saved.Rights
	for _, rec := range slices.Backward(runs) {
		if p.Rights.Valid() {
			break
		}
		p.Rights = rec.Rights
	}
	if len(runs) > 0 {
		p.CreatedAt = runs[0].StartedAt
	}
	return p, nil
}

// webChapters are the uploaded chapters and those of the CLI, by index. drawn
// lists the chapters with a saved manga.
func (s *Store) webChapters(projectID string, drawn []int) ([]domain.WebChapter, error) {
	dir, err := s.webDir(projectID)
	if err != nil {
		return nil, err
	}
	uploaded, err := numbers(filepath.Join(dir, "chapters"), chapterDir)
	if err != nil {
		return nil, err
	}
	out := []domain.WebChapter{}
	for _, n := range uploaded {
		var ch domain.WebChapter
		err := s.readJSON(filepath.Join(dir, "chapters", domain.WebChapterID(n), "chapter.json"), &ch)
		if errors.Is(err, ports.ErrNotFound) {
			continue // the upload is not finished, or never was
		}
		if err != nil {
			return nil, err
		}
		ch.Status = domain.ChapterUploaded
		if slices.Contains(drawn, n) {
			ch.Status = domain.ChapterDrawn
		}
		out = append(out, ch)
	}
	for _, n := range drawn {
		if !slices.ContainsFunc(out, func(ch domain.WebChapter) bool { return ch.Index == n }) {
			out = append(out, domain.WebChapter{ID: domain.WebChapterID(n), Index: n, Status: domain.ChapterDrawn})
		}
	}
	slices.SortFunc(out, func(a, b domain.WebChapter) int { return a.Index - b.Index })
	return out, nil
}

// WebProjects leaves out directories whose names are no ids of the service:
// rm2v names a project after its input file, which may be any text.
func (s *Store) WebProjects(ctx context.Context) ([]domain.WebProject, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "projects"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := []domain.WebProject{}
	var damaged []error
	for _, e := range entries {
		if !e.IsDir() || domain.ValidateServiceID(e.Name()) != nil {
			continue
		}
		p, err := s.WebProject(ctx, e.Name())
		if errors.Is(err, ports.ErrNotFound) {
			continue // e.g. only a run that failed
		}
		if err != nil {
			damaged = append(damaged, fmt.Errorf("project %s: %w", e.Name(), err))
			continue
		}
		out = append(out, p)
	}
	return out, errors.Join(damaged...)
}

// AddChapter reserves the number by creating its directory. chapter.json goes
// last: without it the chapter does not exist.
func (s *Store) AddChapter(_ context.Context, projectID string, ch domain.WebChapter, source []byte) (domain.WebChapter, error) {
	project, err := s.ProjectDir(projectID)
	if err != nil {
		return ch, err
	}
	dir := filepath.Join(project, "service", "chapters")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ch, err
	}
	uploaded, err := lastNumber(dir, chapterDir)
	if err != nil {
		return ch, err
	}
	drawn, err := lastNumber(project, mangaFile)
	if err != nil {
		return ch, err
	}
	last := max(uploaded, drawn)
	for n := last + 1; n <= last+maxStartAttempts; n++ {
		ch.ID, ch.Index = domain.WebChapterID(n), n
		own := filepath.Join(dir, ch.ID)
		err := os.Mkdir(own, 0o755)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return ch, err
		}
		if err := s.write(filepath.Join(own, "source"), source); err != nil {
			return ch, err
		}
		return ch, s.writeJSON(filepath.Join(own, "chapter.json"), ch)
	}
	return ch, fmt.Errorf("add a chapter to %s: no free number after %d attempts", projectID, maxStartAttempts)
}

// SetDrawn is only for uploaded chapters: those of the CLI have no chapter.json.
func (s *Store) SetDrawn(_ context.Context, projectID string, chapterIndex int, settings domain.MangaSettings) error {
	dir, err := s.webChapterDir(projectID, chapterIndex)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "chapter.json")
	var ch domain.WebChapter
	if err := s.readJSON(path, &ch); err != nil {
		return err
	}
	ch.Drawn = &settings
	return s.writeJSON(path, ch)
}

func (s *Store) ChapterSource(_ context.Context, projectID string, chapterIndex int) ([]byte, error) {
	dir, err := s.webChapterDir(projectID, chapterIndex)
	if err != nil {
		return nil, err
	}
	return s.readSaved(filepath.Join(dir, "source"))
}

// BiblePath is the character bible file of a project. rm2v manga can use it as
// -bible.
func (s *Store) BiblePath(projectID string) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bible.json"), nil
}

// ProjectBible reads the file at BiblePath. A project without one, i.e. of the
// CLI, has the bible of its last manga chapter.
func (s *Store) ProjectBible(ctx context.Context, projectID string) (domain.CharacterBible, error) {
	path, err := s.BiblePath(projectID)
	if err != nil {
		return domain.CharacterBible{}, err
	}
	raw, err := s.readSaved(path)
	if err == nil {
		return domain.ParseCharacterBible(raw)
	}
	if !errors.Is(err, ports.ErrNotFound) {
		return domain.CharacterBible{}, err
	}
	drawn, listErr := numbers(filepath.Dir(path), mangaFile)
	if listErr != nil {
		return domain.CharacterBible{}, listErr
	}
	if len(drawn) == 0 {
		return domain.CharacterBible{}, err
	}
	m, err := s.LoadManga(ctx, projectID, drawn[len(drawn)-1])
	return m.Bible, err
}

// MangaExport is a finished chapter as files for the reader.
type MangaExport struct {
	Pages      []PageExport // from page 1
	CBZ, Sheet []byte
}

// PageExport is one page and the layout of its balloons.
type PageExport struct{ Image, Balloons []byte }

// MangaExportPaths are the files of a saved MangaExport.
type MangaExportPaths struct {
	Pages      []string
	CBZ, Sheet string
}

// MangaDir is the directory with the exported files of a manga chapter.
func (s *Store) MangaDir(projectID string, chapterIndex int) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "manga", fmt.Sprintf("chapter-%03d", chapterIndex)), nil
}

func pageName(page int) string { return fmt.Sprintf("page-%03d", page) }

// SaveMangaExport writes the files of a chapter over those of an earlier
// export, and removes its pages past the last one.
func (s *Store) SaveMangaExport(projectID string, chapterIndex int, e MangaExport) (MangaExportPaths, error) {
	var out MangaExportPaths
	dir, err := s.MangaDir(projectID, chapterIndex)
	if err != nil {
		return out, fmt.Errorf("export manga: %w", err)
	}
	pages := filepath.Join(dir, "pages")
	for i, page := range e.Pages {
		name := filepath.Join(pages, pageName(i+1))
		if err := errors.Join(s.write(name+".png", page.Image), s.write(name+".balloons_layout.json", page.Balloons)); err != nil {
			return out, fmt.Errorf("export page %d: %w", i+1, err)
		}
		out.Pages = append(out.Pages, name+".png")
	}
	if err := s.dropStalePages(pages, len(e.Pages)); err != nil {
		return out, err
	}
	out.CBZ, out.Sheet = filepath.Join(dir, "chapter.cbz"), filepath.Join(dir, "review.html")
	if err := s.write(out.CBZ, e.CBZ); err != nil {
		return out, fmt.Errorf("export cbz: %w", err)
	}
	if err := s.write(out.Sheet, e.Sheet); err != nil {
		return out, fmt.Errorf("review sheet: %w", err)
	}
	return out, nil
}

// dropStalePages removes exported pages past the last one: an earlier run
// may have made a longer chapter. The pages themselves stay in the store.
func (s *Store) dropStalePages(dir string, last int) error {
	names, err := numberedFiles(dir, pageFile)
	if err != nil {
		return fmt.Errorf("export pages: %w", err)
	}
	for _, name := range names {
		if n, err := strconv.Atoi(pageFile.FindStringSubmatch(name)[1]); err != nil || n <= last {
			continue
		}
		err := unlessBusy(func() error {
			s.mu.Lock()
			defer s.mu.Unlock()
			return os.Remove(filepath.Join(dir, name))
		})
		if err != nil {
			return fmt.Errorf("remove a page of an earlier run: %w", err)
		}
	}
	return nil
}

func (s *Store) PageNumbers(_ context.Context, projectID string, chapterIndex int) ([]int, error) {
	dir, err := s.MangaDir(projectID, chapterIndex)
	if err != nil {
		return nil, err
	}
	return numbers(filepath.Join(dir, "pages"), pageImage)
}

func (s *Store) PagePNG(_ context.Context, projectID string, chapterIndex, page int) ([]byte, error) {
	dir, err := s.MangaDir(projectID, chapterIndex)
	if err != nil {
		return nil, err
	}
	return s.readSaved(filepath.Join(dir, "pages", pageName(page)+".png"))
}

func (s *Store) ChapterCBZ(_ context.Context, projectID string, chapterIndex int) ([]byte, error) {
	dir, err := s.MangaDir(projectID, chapterIndex)
	if err != nil {
		return nil, err
	}
	return s.readSaved(filepath.Join(dir, "chapter.cbz"))
}

// readSaved is read with ports.ErrNotFound for a missing file.
func (s *Store) readSaved(path string) ([]byte, error) {
	b, err := s.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ports.ErrNotFound, path)
	}
	return b, err
}

// ReadFile reads a file in the store by its path, e.g. BiblePath. Other
// packages must use it and WriteFile for a file the store reads too.
func (s *Store) ReadFile(path string) ([]byte, error) {
	if err := s.inRoot(path); err != nil {
		return nil, err
	}
	return s.read(path)
}

// WriteFile atomically writes a file in the store by its path.
func (s *Store) WriteFile(path string, data []byte) error {
	if err := s.inRoot(path); err != nil {
		return err
	}
	return s.write(path, data)
}

func (s *Store) inRoot(path string) error {
	rel, err := filepath.Rel(s.root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not in the store", path)
	}
	return nil
}

func (s *Store) jobsDir() string { return filepath.Join(s.root, "jobs") }

func (s *Store) CreateJob(_ context.Context, j domain.Job) (string, error) {
	return createNumbered(s.jobsDir(), jobFile, "job-%06d", func(id string) any {
		j.ID = id
		return j
	})
}

func (s *Store) UpdateJob(ctx context.Context, j domain.Job) error {
	if _, err := s.Job(ctx, j.ID); err != nil {
		return err
	}
	return s.writeJSON(filepath.Join(s.jobsDir(), j.ID+".json"), j)
}

func (s *Store) Job(_ context.Context, id string) (domain.Job, error) {
	name := id + ".json"
	if !jobFile.MatchString(name) {
		return domain.Job{}, fmt.Errorf("job %q: %w", id, ports.ErrNotFound)
	}
	var j domain.Job
	err := s.readJSON(filepath.Join(s.jobsDir(), name), &j)
	return j, err
}

func (s *Store) Jobs(ctx context.Context, projectID string) ([]domain.Job, error) {
	names, err := numberedFiles(s.jobsDir(), jobFile)
	if err != nil {
		return nil, err
	}
	out := []domain.Job{}
	var damaged []error
	for _, name := range names {
		j, err := s.Job(ctx, strings.TrimSuffix(name, ".json"))
		if err != nil {
			damaged = append(damaged, err)
			continue
		}
		if projectID == "" || j.ProjectID == projectID {
			out = append(out, j)
		}
	}
	return out, errors.Join(damaged...)
}
