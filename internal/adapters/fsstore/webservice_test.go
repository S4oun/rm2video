package fsstore_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

var created = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func webProject(id string) domain.WebProject {
	return domain.WebProject{ID: id, Title: "Книга", Rights: domain.RightsOwn, CreatedAt: created, Chapters: []domain.WebChapter{}}
}

func TestWebProjectRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	if ps, err := s.WebProjects(ctx); err != nil || ps == nil || len(ps) != 0 {
		t.Errorf("empty store: %v, %v", ps, err)
	}
	if _, err := s.WebProject(ctx, "demo"); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("got %v", err)
	}
	want := webProject("demo")
	if err := s.CreateProject(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(ctx, want); !errors.Is(err, ports.ErrExists) {
		t.Errorf("second project under the id: %v", err)
	}
	ch, err := s.AddChapter(ctx, "demo", domain.WebChapter{Title: "Утро", Format: domain.SourceTxt, SourceChapter: 1, Status: domain.ChapterUploaded}, []byte("text"))
	if err != nil || ch.ID != "ch001" || ch.Index != 1 {
		t.Fatalf("%+v, %v", ch, err)
	}
	if data, err := s.ChapterSource(ctx, "demo", 1); err != nil || string(data) != "text" {
		t.Errorf("source %q, %v", data, err)
	}
	settings := domain.MangaSettings{ReadingDir: domain.ReadRTL, MangaStyle: domain.StyleBWManga, Style: "bold"}
	if err := s.SetDrawn(ctx, "demo", 1, settings); err != nil {
		t.Fatal(err)
	}
	ch.Drawn = &settings
	want.Chapters = []domain.WebChapter{ch}
	if got, err := s.WebProject(ctx, "demo"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	// What the CLI reads as a project is not there.
	if _, err := s.LoadProject(ctx, "demo"); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("project.json: %v", err)
	}
	// An upload that broke off is no chapter, and its number is not reused.
	if err := os.MkdirAll(filepath.Join(root, "projects", "demo", "service", "chapters", "ch002"), 0o750); err != nil {
		t.Fatal(err)
	}
	if ch, err = s.AddChapter(ctx, "demo", domain.WebChapter{}, nil); err != nil || ch.ID != "ch003" {
		t.Errorf("%+v, %v", ch, err)
	}
	if got, err := s.WebProject(ctx, "demo"); err != nil || len(got.Chapters) != 2 {
		t.Errorf("got %+v, %v", got, err)
	}
}

// Projects of the CLI: one of rm2v manga, which leaves no project.json, and
// one of the video run.
func TestWebProjectsOfTheCLI(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	rec := ports.RunRecord{ProjectID: "manga", Chapter: 2, Rights: domain.RightsLicensed, StartedAt: created}
	if _, err := s.StartRun(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if ps, err := s.WebProjects(ctx); err != nil || len(ps) != 0 {
		t.Errorf("a run alone is a project: %v, %v", ps, err)
	}
	bible := domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: "c", Name: "Аки"}}}
	if err := s.SaveManga(ctx, "manga", domain.MangaAdaptation{ChapterIndex: 2, Bible: bible}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveProject(ctx, domain.Project{ID: "video", Title: "Видео", Rights: domain.RightsOwn}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "projects", "Моя книга"), 0o750); err != nil {
		t.Fatal(err)
	}
	got, err := s.WebProjects(ctx)
	want := []domain.WebProject{
		{ID: "manga", Title: "manga", Rights: domain.RightsLicensed, CreatedAt: created, FromCLI: true,
			Chapters: []domain.WebChapter{{ID: "ch002", Index: 2, Status: domain.ChapterDrawn}}},
		{ID: "video", Title: "Видео", Rights: domain.RightsOwn, FromCLI: true, Chapters: []domain.WebChapter{}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if b, err := s.ProjectBible(ctx, "manga"); err != nil || len(b.Characters) != 1 {
		t.Errorf("bible of the last chapter: %+v, %v", b, err)
	}
	if _, err := s.ProjectBible(ctx, "video"); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("got %v", err)
	}
	if err := s.CreateProject(ctx, webProject("manga")); !errors.Is(err, ports.ErrExists) {
		t.Errorf("took over a project of the CLI: %v", err)
	}
	if ch, err := s.AddChapter(ctx, "manga", domain.WebChapter{}, nil); err != nil || ch.Index != 3 {
		t.Errorf("the next chapter is %+v, %v", ch, err)
	}
}

func TestMangaExport(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	page := func(name string) fsstore.PageExport {
		return fsstore.PageExport{Image: []byte(name), Balloons: []byte("{}")}
	}
	if ps, err := s.PageNumbers(ctx, "demo", 1); err != nil || len(ps) != 0 {
		t.Errorf("before the export: %v, %v", ps, err)
	}
	for _, pages := range [][]fsstore.PageExport{{page("a"), page("b"), page("c")}, {page("d"), page("e")}} {
		paths, err := s.SaveMangaExport("demo", 1, fsstore.MangaExport{Pages: pages, CBZ: []byte("zip"), Sheet: []byte("html")})
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "projects", "demo", "manga", "chapter-001", "chapter.cbz"); paths.CBZ != want || len(paths.Pages) != len(pages) {
			t.Errorf("paths %+v", paths)
		}
	}
	if ps, err := s.PageNumbers(ctx, "demo", 1); err != nil || !slices.Equal(ps, []int{1, 2}) {
		t.Errorf("pages %v, %v", ps, err)
	}
	if left, err := filepath.Glob(filepath.Join(root, "projects", "demo", "manga", "chapter-001", "pages", "*")); err != nil || len(left) != 4 {
		t.Errorf("files %v, %v", left, err)
	}
	if data, err := s.PagePNG(ctx, "demo", 1, 2); err != nil || string(data) != "e" {
		t.Errorf("page %q, %v", data, err)
	}
	if data, err := s.ChapterCBZ(ctx, "demo", 1); err != nil || string(data) != "zip" {
		t.Errorf("archive %q, %v", data, err)
	}
	for name, err := range map[string]error{
		"page":    second(s.PagePNG(ctx, "demo", 1, 3)),
		"archive": second(s.ChapterCBZ(ctx, "demo", 2)),
		"source":  second(s.ChapterSource(ctx, "demo", 1)),
	} {
		if !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func second[T any](_ T, err error) error { return err }

func TestJobsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	job := domain.NewJob(domain.JobGenerate, "demo", domain.WebChapter{ID: "ch001", Index: 1}, 1.5, created)
	id, err := s.CreateJob(ctx, job)
	if err != nil || domain.ValidateServiceID(id) != nil {
		t.Fatalf("id %q, %v", id, err)
	}
	job.ID = id
	if err := errors.Join(job.Start(created), s.UpdateJob(ctx, job)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Job(ctx, id); err != nil || !reflect.DeepEqual(got, job) {
		t.Errorf("got %+v, %v", got, err)
	}
	other := job
	other.ProjectID = "other"
	if _, err := s.CreateJob(ctx, other); err != nil {
		t.Fatal(err)
	}
	for project, want := range map[string]int{"": 2, "demo": 1, "nope": 0} {
		if got, err := s.Jobs(ctx, project); err != nil || got == nil || len(got) != want {
			t.Errorf("jobs of %q: %v, %v", project, got, err)
		}
	}
	for _, id := range []string{"", "job-000009", "../job-000001", "ch001"} {
		if _, err := s.Job(ctx, id); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("job %q: %v", id, err)
		}
		if err := s.UpdateJob(ctx, domain.Job{ID: id}); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("update %q: %v", id, err)
		}
	}
}

// The caller checks ids, but the store does not rely on it.
func TestWebStoreStaysInItsRoot(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	outside := filepath.Join(filepath.Dir(root), "outside")
	for _, id := range []string{"", ".", "..", "../x", `..\x`, "a/b", outside} {
		for name, err := range map[string]error{
			"CreateProject": s.CreateProject(ctx, webProject(id)),
			"WebProject":    second(s.WebProject(ctx, id)),
			"AddChapter":    second(s.AddChapter(ctx, id, domain.WebChapter{}, nil)),
			"SetDrawn":      s.SetDrawn(ctx, id, 1, domain.MangaSettings{}),
			"ChapterSource": second(s.ChapterSource(ctx, id, 1)),
			"ProjectBible":  second(s.ProjectBible(ctx, id)),
			"PageNumbers":   second(s.PageNumbers(ctx, id, 1)),
			"PagePNG":       second(s.PagePNG(ctx, id, 1, 1)),
			"ChapterCBZ":    second(s.ChapterCBZ(ctx, id, 1)),
			"export":        second(s.SaveMangaExport(id, 1, fsstore.MangaExport{})),
		} {
			if err == nil || errors.Is(err, ports.ErrNotFound) {
				t.Errorf("%s(%q): %v", name, id, err)
			}
		}
	}
	for _, path := range []string{outside, filepath.Join(root, "..", "x")} {
		if err := s.WriteFile(path, nil); err == nil {
			t.Errorf("wrote %s", path)
		}
		if _, err := s.ReadFile(path); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("read %s: %v", path, err)
		}
	}
}

func TestWebStoreAtTheSameTime(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	const n = 12
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		creators int
		indexes  []int
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.CreateProject(ctx, webProject("demo"))
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				creators++
			} else if !errors.Is(err, ports.ErrExists) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if creators != 1 {
		t.Errorf("%d callers created the project", creators)
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch, err := s.AddChapter(ctx, "demo", domain.WebChapter{}, []byte(fmt.Sprint(i)))
			if err != nil {
				t.Error(err)
				return
			}
			if data, err := s.ChapterSource(ctx, "demo", ch.Index); err != nil || string(data) != fmt.Sprint(i) {
				t.Errorf("chapter %d has the source %q of another, %v", ch.Index, data, err)
			}
			mu.Lock()
			defer mu.Unlock()
			indexes = append(indexes, ch.Index)
		}()
	}
	wg.Wait()
	slices.Sort(indexes)
	if len(slices.Compact(indexes)) != n {
		t.Errorf("indexes %v", indexes)
	}

	// Readers never see half a file, nor keep a writer from replacing it.
	id, err := s.CreateJob(ctx, domain.Job{ProjectID: "demo", Status: domain.JobQueued})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				if _, err := s.Job(ctx, id); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := range 100 {
		job := domain.Job{ID: id, ProjectID: strings.Repeat("x", i*50)}
		if err := s.UpdateJob(ctx, job); err != nil {
			t.Error(err)
			break
		}
	}
	close(done)
	wg.Wait()
	err = filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if strings.HasPrefix(filepath.Base(path), ".tmp-") {
			t.Errorf("left over: %s", path)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}

// The CLI and the service are two processes over one directory: neither may
// fail because the other reads a file at that moment.
func TestTwoProcessesShareTheStore(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	other, err := fsstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	rec := ports.RunRecord{ProjectID: "demo", Rights: domain.RightsOwn}
	if rec.ID, err = s.StartRun(ctx, rec); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if _, err := other.Runs(ctx, "demo"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 300 {
		if err := s.UpdateRun(ctx, rec); err != nil {
			t.Error(err)
			break
		}
	}
	close(done)
	wg.Wait()
}
