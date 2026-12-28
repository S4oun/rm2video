package app_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// secret stands in the text of every chapter: no job and no log may have it.
const secret = "Тайна"

const serviceText = "Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\n— " + secret + ", Аки, — сказал Рен."

// memoryCanon is a Canon that only counts.
type memoryCanon struct {
	saved, explained int
	err              error
}

func (c *memoryCanon) Request(req *app.MangaRequest) { req.Canon = &domain.CharacterBible{} }

func (c *memoryCanon) Save(context.Context, domain.CharacterBible) error {
	c.saved++
	return c.err
}

func (c *memoryCanon) Explain(_ context.Context, err error) error {
	c.explained++
	return err
}

// gate is an ImageGenerator that stops at every panel, if hold is set, until
// it is closed or the job is canceled.
type gate struct {
	fake.Images
	entered chan string // shot ids
	hold    chan struct{}
}

func (g *gate) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	if g.hold != nil {
		g.entered <- req.Shot.ID
		select {
		case <-g.hold:
		case <-ctx.Done():
			return ports.Generated{}, ctx.Err()
		}
	}
	return ports.Generated{Data: tinyPNG(req.Shot.ID), ContentType: "image/png", CostUSD: fake.KeyframeUSD}, nil
}

type service struct {
	*app.MangaService
	t       *testing.T
	store   *fsstore.Store
	board   *boards
	images  ports.ImageGenerator
	canon   *memoryCanon
	exports int
	export  error
	log     *syncBuffer
}

// syncBuffer is a log that several workers write.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// newMangaService has the projects one and two with a chapter each. It is not
// started.
func newMangaService(t *testing.T) *service {
	t.Helper()
	p, board, images := mangaPipeline(t, t.TempDir())
	s := &service{t: t, store: p.Store.(*fsstore.Store), board: board, images: images, canon: &memoryCanon{}, log: &syncBuffer{}}
	log := slog.New(slog.NewTextHandler(s.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s.MangaService = &app.MangaService{
		Projects: s.store, JobStore: s.store, Manga: s.store, Runs: s.store, Clock: p.Clock, Logger: log,
		Parse: func(_ domain.SourceFormat, data []byte, chapter int) (domain.Chapter, []domain.Illustration, error) {
			if chapter != 1 {
				return domain.Chapter{}, nil, errors.New("no such chapter in C:/secret/path")
			}
			return domain.Chapter{Index: 1, Title: "Глава 1", Text: string(data)}, nil, nil
		},
		NewPipeline: func(set domain.MangaSettings, _ string, maxUSD float64) (*app.Pipeline, error) {
			run := *p
			run.Images, run.Style, run.MaxUSD, run.Logger = s.images, set.Style, maxUSD, log
			return &run, nil
		},
		OpenCanon: func(context.Context, string, domain.Chapter, string) (app.Canon, error) { return s.canon, nil },
		Export: func(context.Context, domain.Project, app.MangaResult) error {
			s.exports++
			return s.export
		},
	}
	for _, id := range []string{"one", "two"} {
		if _, err := s.CreateProject(context.Background(), id, "Книга", domain.RightsOwn); err != nil {
			t.Fatal(err)
		}
		s.addChapter(id)
	}
	return s
}

func (s *service) addChapter(project string) {
	s.t.Helper()
	if _, err := s.AddChapter(context.Background(), project, app.Upload{FileName: "a.txt", Chapter: 1, Data: []byte(serviceText)}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *service) start() {
	s.t.Helper()
	if err := s.Start(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() {
		if err := s.Shutdown(context.Background()); err != nil {
			s.t.Error(err)
		}
	})
}

func generateRequest() app.GenerateRequest {
	return app.GenerateRequest{Settings: domain.MangaSettings{ReadingDir: domain.ReadLTR, MangaStyle: domain.StyleBWManga}, MaxUSD: 5}
}

func (s *service) generate(project, chapter string) domain.Job {
	s.t.Helper()
	job, err := s.Generate(context.Background(), project, chapter, generateRequest())
	if err != nil {
		s.t.Fatal(err)
	}
	return job
}

// wait returns the job once it ended.
func (s *service) wait(id string) domain.Job {
	s.t.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		job, err := s.Job(context.Background(), id)
		if err != nil {
			s.t.Fatal(err)
		}
		if job.Status.Final() {
			return job
		}
	}
	s.t.Fatalf("job %s did not end", id)
	return domain.Job{}
}

func codeOf(err error) app.ErrorCode {
	var se *app.ServiceError
	if errors.As(err, &se) {
		return se.Code
	}
	return ""
}

func TestServiceGeneratesAndChanges(t *testing.T) {
	s := newMangaService(t)
	s.start()
	job := s.generate("one", "ch001")
	if job.ID == "" || job.Status != domain.JobQueued || job.LimitUSD != 5 {
		t.Errorf("accepted %+v", job)
	}
	job = s.wait(job.ID)
	if job.Status != domain.JobSucceeded || job.Stage != domain.StageDone || job.RunID == "" || job.SpentUSD <= 0 || job.Error != nil ||
		job.StartedAt.IsZero() || job.FinishedAt.IsZero() || s.canon.saved != 1 || s.exports != 1 {
		t.Fatalf("job %+v, canon saved %d times, %d exports", job, s.canon.saved, s.exports)
	}
	_, ch, err := s.Chapter(context.Background(), "one", "ch001")
	if err != nil || ch.Status != domain.ChapterDrawn || ch.Drawn == nil || ch.Drawn.MangaStyle != domain.StyleBWManga {
		t.Errorf("chapter %+v, %v", ch, err)
	}

	edit := app.EditRequest{Panel: "3", Balloon: 1, Text: "Другое", MaxUSD: 1}
	job, err = s.EditBalloon(context.Background(), "one", "ch001", edit)
	if err != nil {
		t.Fatal(err)
	}
	if job = s.wait(job.ID); job.Status != domain.JobSucceeded || job.SpentUSD != 0 || job.Kind != domain.JobEditBalloon || s.exports != 2 {
		t.Errorf("edit %+v", job)
	}
	if _, err := s.Generate(context.Background(), "one", "ch001", generateRequest()); codeOf(err) != app.CodeChapterEdited {
		t.Errorf("generate over an edit: %v", err)
	}
	again := generateRequest()
	again.DiscardEdits = true
	if job, err = s.Generate(context.Background(), "one", "ch001", again); err != nil {
		t.Fatal(err)
	}
	if job = s.wait(job.ID); job.Status != domain.JobSucceeded || job.SpentUSD != 0 || job.CacheHits == 0 {
		t.Errorf("repeated %+v", job)
	}
	// The next job may be asked for as soon as the last one is seen to end.
	if job, err = s.Regen(context.Background(), "one", "ch001", app.RegenRequest{Panel: "1", MaxUSD: 1}); err != nil {
		t.Fatal(err)
	}
	if job = s.wait(job.ID); job.SpentUSD != fake.KeyframeUSD {
		t.Errorf("regen %+v", job)
	}
	if jobs, err := s.ChapterJobs(context.Background(), "one", "ch001"); err != nil || len(jobs) != 4 {
		t.Errorf("%d jobs, %v", len(jobs), err)
	}
	if log := s.log.String(); strings.Contains(log, secret) || strings.Contains(log, "Другое") || !strings.Contains(log, "job finished") {
		t.Errorf("log:\n%s", log)
	}
}

func TestServiceRefusesRequests(t *testing.T) {
	s := newMangaService(t)
	s.start()
	ctx := context.Background()
	negative := -1
	generate := func(change func(r *app.GenerateRequest)) error {
		r := generateRequest()
		change(&r)
		_, err := s.Generate(ctx, "one", "ch001", r)
		return err
	}
	create := func(id, title string, rights domain.RightsBasis) error {
		_, err := s.CreateProject(ctx, id, title, rights)
		return err
	}
	upload := func(up app.Upload) error {
		_, err := s.AddChapter(ctx, "one", up)
		return err
	}
	_, bibleErr := s.Bible(ctx, "one")
	_, pageErr := s.Page(ctx, "one", "ch001", 1)
	_, cbzErr := s.CBZ(ctx, "one", "ch001")
	_, jobErr := s.Job(ctx, "job-000001")
	_, regenErr := s.Regen(ctx, "one", "ch001", app.RegenRequest{Panel: "1", MaxUSD: 1})
	_, seedErr := s.Regen(ctx, "one", "ch001", app.RegenRequest{Panel: "1", MaxUSD: 1, Take: &negative})
	_, bothErr := s.EditBalloon(ctx, "one", "ch001", app.EditRequest{Panel: "1", Balloon: 1, SFX: 1, Text: "x", MaxUSD: 1})
	for name, tc := range map[string]struct {
		err  error
		want app.ErrorCode
	}{
		"no rights":        {create("new", "x", ""), app.CodeRightsRequired},
		"unknown rights":   {create("new", "x", "mine"), app.CodeInvalidRequest},
		"taken id":         {create("one", "x", domain.RightsOwn), app.CodeAlreadyExists},
		"bad id":           {create("../x", "x", domain.RightsOwn), app.CodeInvalidRequest},
		"format":           {upload(app.Upload{FileName: "a.pdf", Chapter: 1, Data: []byte("x")}), app.CodeBadFormat},
		"no text":          {upload(app.Upload{FileName: "a.txt", Chapter: 1, Data: []byte(" \n")}), app.CodeBadSource},
		"binary":           {upload(app.Upload{FileName: "a.txt", Chapter: 1, Data: []byte{0}}), app.CodeBadSource},
		"not UTF-8":        {upload(app.Upload{FileName: "a.txt", Chapter: 1, Data: []byte{0xff}}), app.CodeBadSource},
		"missing chapter":  {upload(app.Upload{FileName: "a.txt", Chapter: 2, Data: []byte("x")}), app.CodeBadSource},
		"zero limit":       {generate(func(r *app.GenerateRequest) { r.MaxUSD = 0 }), app.CodeInvalidRequest},
		"negative limit":   {generate(func(r *app.GenerateRequest) { r.MaxUSD = -1 }), app.CodeInvalidRequest},
		"direction":        {generate(func(r *app.GenerateRequest) { r.Settings.ReadingDir = "up" }), app.CodeInvalidRequest},
		"style":            {generate(func(r *app.GenerateRequest) { r.Settings.MangaStyle = "x" }), app.CodeInvalidRequest},
		"storyboarder":     {generate(func(r *app.GenerateRequest) { r.Storyboarder = "x" }), app.CodeInvalidRequest},
		"no bible":         {bibleErr, app.CodeNotFound},
		"no page":          {pageErr, app.CodeNotFound},
		"no archive":       {cbzErr, app.CodeNotFound},
		"no job":           {jobErr, app.CodeNotFound},
		"regen of nothing": {regenErr, app.CodeNotDrawn},
		"negative seed":    {seedErr, app.CodeInvalidRequest},
		"both texts":       {bothErr, app.CodeInvalidRequest},
	} {
		var se *app.ServiceError
		if !errors.As(tc.err, &se) || se.Code != tc.want {
			t.Errorf("%s: %v", name, tc.err)
		} else if strings.Contains(se.Message, "secret") {
			t.Errorf("%s: the client is told %q", name, se.Message)
		}
	}
}

// Every way a job may fail has a code, and no message quotes the cause.
func TestServiceJobFailures(t *testing.T) {
	broken := errors.New("C:/secret/path: " + secret)
	tests := []struct {
		name   string
		change func(s *service, r *app.GenerateRequest)
		want   app.ErrorCode
		spent  bool
	}{
		{"budget", func(_ *service, r *app.GenerateRequest) { r.MaxUSD = fake.CharacterSheetUSD * 1.5 }, app.CodeBudget, true},
		{"storyboard", func(s *service, _ *app.GenerateRequest) {
			s.board.spoil = func(_ int, ch *domain.MangaChapter) {
				ch.Pages[0].Panels[0].Action = secret + " runs. He jumps."
			}
		}, app.CodeLayout, false},
		{"provider", func(s *service, _ *app.GenerateRequest) { s.images = badPanels{err: broken} }, app.CodeInternal, true},
		{"policy", func(s *service, _ *app.GenerateRequest) {
			s.images = badPanels{err: fmt.Errorf("%w: %w", ports.ErrContentPolicy, broken)}
		}, app.CodeContentPolicy, true},
		{"signed out", func(s *service, _ *app.GenerateRequest) {
			s.images = badPanels{err: fmt.Errorf("%w: %w", ports.ErrNotSignedIn, broken)}
		}, app.CodeInternal, true},
		{"withheld", func(s *service, _ *app.GenerateRequest) {
			s.images = badPanels{err: fmt.Errorf("%w: %w", ports.ErrAnswerWithheld, broken)}
		}, app.CodeInternal, true},
		{"mixed cast", func(s *service, _ *app.GenerateRequest) {
			s.images = badPanels{err: fmt.Errorf("%w: %w", domain.ErrMixedCast, broken)}
		}, app.CodeMixedCast, true},
		{"canon", func(s *service, _ *app.GenerateRequest) { s.canon.err = broken }, app.CodeBible, true},
		{"export", func(s *service, _ *app.GenerateRequest) { s.export = broken }, app.CodeExport, true},
		{"panic", func(s *service, _ *app.GenerateRequest) { s.images = badPanels{panics: true} }, app.CodeInternal, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newMangaService(t)
			s.start()
			r := generateRequest()
			tc.change(s, &r)
			job, err := s.Generate(context.Background(), "one", "ch001", r)
			if err != nil {
				t.Fatal(err)
			}
			job = s.wait(job.ID)
			if job.Status != domain.JobFailed || job.Error == nil || job.Error.Code != string(tc.want) || job.RunID == "" || (job.SpentUSD > 0) != tc.spent {
				t.Fatalf("job %+v, error %+v", job, job.Error)
			}
			if m := job.Error.Message; m == "" || strings.Contains(m, "secret") || strings.Contains(m, secret) {
				t.Errorf("the client is told %q", m)
			} else if generic := strings.Contains(m, "internal error"); (tc.name == "signed out" || tc.name == "withheld") && generic {
				t.Errorf("the client is not told what to do: %q", m)
			}
			if tc.name == "mixed cast" && s.canon.explained != 1 {
				t.Error("the canon was not told")
			}
			if tc.name == "canon" && s.exports != 1 {
				t.Error("the export depends on the canon")
			}
			// The chapter is free again.
			if _, err := s.Generate(context.Background(), "one", "ch001", generateRequest()); err != nil {
				t.Errorf("after the failure: %v", err)
			}
		})
	}
}

// badPanels draws sheets, but no panels.
type badPanels struct {
	fake.Images
	err    error
	panics bool
}

func (f badPanels) CharacterSheet(_ context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	return ports.Generated{Data: tinyPNG(req.Appearance), ContentType: "image/png", CostUSD: fake.CharacterSheetUSD}, nil
}

func (f badPanels) Keyframe(context.Context, ports.KeyframeRequest) (ports.Generated, error) {
	if f.panics {
		panic(secret)
	}
	return ports.Generated{}, f.err
}

// One job per chapter, one running job per project, several projects at once.
func TestServiceQueue(t *testing.T) {
	s := newMangaService(t)
	s.addChapter("one")
	g := &gate{entered: make(chan string, 100), hold: make(chan struct{})}
	s.images, s.Workers = g, 2
	s.start()

	const callers = 8
	var (
		wg   sync.WaitGroup
		errs = make([]error, callers)
	)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.Generate(context.Background(), "one", "ch001", generateRequest())
		}()
	}
	wg.Wait()
	accepted := 0
	for _, err := range errs {
		if err == nil {
			accepted++
		} else if codeOf(err) != app.CodeJobActive {
			t.Error(err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d jobs for one chapter", accepted)
	}
	next, other := s.generate("one", "ch002"), s.generate("two", "ch001")
	first, second := <-g.entered, <-g.entered
	if strings.HasPrefix(first, "one-ch002") || strings.HasPrefix(second, "one-ch002") || first[:3] == second[:3] {
		t.Errorf("drawing %s and %s at once", first, second)
	}
	if job, err := s.Job(context.Background(), next.ID); err != nil || job.Status != domain.JobQueued {
		t.Errorf("the second chapter of a busy project: %+v, %v", job, err)
	}
	if job, err := s.Job(context.Background(), other.ID); err != nil || job.Status != domain.JobRunning || job.Stage != domain.StageRunning {
		t.Errorf("the other project: %+v, %v", job, err)
	}
	close(g.hold)
	for _, id := range []string{next.ID, other.ID} {
		if job := s.wait(id); job.Status != domain.JobSucceeded {
			t.Errorf("job %+v", job)
		}
	}
}

func TestServiceShutdown(t *testing.T) {
	s := newMangaService(t)
	s.addChapter("one")
	g := &gate{entered: make(chan string, 100), hold: make(chan struct{})}
	s.images = g
	s.start()
	running, waiting := s.generate("one", "ch001"), s.generate("one", "ch002")
	<-g.entered
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{running.ID, waiting.ID} {
		job := s.wait(id)
		if job.Status != domain.JobCanceled || job.Error == nil || job.Error.Code != string(app.CodeInterrupted) {
			t.Errorf("job %+v", job)
		}
		if started := id == running.ID; (job.RunID != "") != started || (job.SpentUSD > 0) != started {
			t.Errorf("run %q spent %v", job.RunID, job.SpentUSD)
		}
	}
	if _, err := s.Generate(context.Background(), "two", "ch001", generateRequest()); codeOf(err) != app.CodeStopping {
		t.Errorf("a job after the end: %v", err)
	}
}

// A provider that ignores cancellation must not keep the service from ending.
func TestServiceShutdownGivesUp(t *testing.T) {
	s := newMangaService(t)
	stuck := &stuckImages{entered: make(chan struct{}, 100), release: make(chan struct{})}
	s.images = stuck
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	job := s.generate("one", "ch001")
	<-stuck.entered
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
	close(stuck.release)
	s.wait(job.ID) // before the directory goes
}

type stuckImages struct {
	fake.Images
	entered, release chan struct{}
}

func (i *stuckImages) Keyframe(context.Context, ports.KeyframeRequest) (ports.Generated, error) {
	i.entered <- struct{}{}
	<-i.release
	return ports.Generated{Data: tinyPNG("x"), ContentType: "image/png"}, nil
}

// What a killed process left does not wait for ever.
func TestServiceClosesOldJobs(t *testing.T) {
	s := newMangaService(t)
	ctx := context.Background()
	now := s.Clock.Now()
	var ids []string
	for _, status := range []domain.JobStatus{domain.JobQueued, domain.JobRunning, domain.JobSucceeded} {
		job := domain.NewJob(domain.JobGenerate, "one", domain.WebChapter{ID: "ch001", Index: 1}, 1, now)
		job.Status, job.StartedAt = status, now
		id, err := s.store.CreateJob(ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, rec := range []ports.RunRecord{
		{ProjectID: "one", Chapter: 1, StartedAt: now.Add(-time.Hour), SpentUSD: 9},
		{ProjectID: "one", Chapter: 1, StartedAt: now, SpentUSD: 0.5},
		{ProjectID: "one", Chapter: 2, StartedAt: now, SpentUSD: 7},
	} {
		if _, err := s.store.StartRun(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	s.start()
	for i, want := range []domain.JobStatus{domain.JobCanceled, domain.JobFailed, domain.JobSucceeded} {
		job, err := s.Job(ctx, ids[i])
		if err != nil || job.Status != want || (job.Error != nil) != (want != domain.JobSucceeded) {
			t.Errorf("%+v, %v", job, err)
		}
		if want == domain.JobFailed && (job.RunID != "run-000002" || job.SpentUSD != 0.5) {
			t.Errorf("run %s spent %v", job.RunID, job.SpentUSD)
		}
	}
	if job := s.wait(s.generate("one", "ch001").ID); job.Status != domain.JobSucceeded {
		t.Errorf("job %+v", job)
	}
}

// A damaged run journal hides what its own job spent, nothing else.
func TestServiceStartsWithADamagedJournal(t *testing.T) {
	for name, damage := range map[string]string{"empty": "", "cut": `{"id": "run-0`} {
		t.Run(name, func(t *testing.T) {
			s := newMangaService(t)
			ctx := context.Background()
			now := s.Clock.Now()
			ids := map[string]string{}
			for _, project := range []string{"one", "two"} {
				job := domain.NewJob(domain.JobGenerate, project, domain.WebChapter{ID: "ch001", Index: 1}, 1, now)
				job.Status, job.StartedAt = domain.JobRunning, now
				id, err := s.store.CreateJob(ctx, job)
				if err != nil {
					t.Fatal(err)
				}
				ids[project] = id
				if _, err := s.store.StartRun(ctx, ports.RunRecord{ProjectID: project, Chapter: 1, StartedAt: now, SpentUSD: 0.5}); err != nil {
					t.Fatal(err)
				}
			}
			dir, err := s.store.ProjectDir("one")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "runs", "run-000001.json"), []byte(damage), 0o600); err != nil {
				t.Fatal(err)
			}
			s.start()
			for project, wantRun := range map[string]string{"one": "", "two": "run-000001"} {
				job, err := s.Job(ctx, ids[project])
				if err != nil || job.Status != domain.JobFailed || job.Error == nil || job.Error.Code != string(app.CodeInterrupted) ||
					job.RunID != wantRun || (job.SpentUSD != 0) != (wantRun != "") {
					t.Errorf("%s: job %+v, %v", project, job, err)
				}
			}
			if log := s.log.String(); strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "job="+ids["one"]) {
				t.Errorf("log:\n%s", log)
			}
			if job := s.wait(s.generate("two", "ch001").ID); job.Status != domain.JobSucceeded {
				t.Errorf("the other project: job %+v, %+v", job, job.Error)
			}
			// Without the journal nothing is paid for.
			if job := s.wait(s.generate("one", "ch001").ID); job.Status != domain.JobFailed || job.SpentUSD != 0 {
				t.Errorf("the damaged project: job %+v, %+v", job, job.Error)
			}
		})
	}
}

// A text the linter would refuse makes no job, and the client is told the
// limit, not its own text.
func TestServiceRefusesALongBalloon(t *testing.T) {
	s := newMangaService(t)
	s.start()
	s.wait(s.generate("one", "ch001").ID)
	for text, want := range map[string]string{
		strings.Repeat("ж", 91):  "91 characters, at most 90",
		strings.Repeat("q", 111): "111 characters, at most 110",
		strings.Repeat("ж", 501): "501 characters, at most 500",
	} {
		_, err := s.EditBalloon(context.Background(), "one", "ch001", app.EditRequest{Panel: "3", Balloon: 1, Text: text, MaxUSD: 1})
		var se *app.ServiceError
		if !errors.As(err, &se) || se.Code != app.CodeInvalidRequest || !strings.Contains(se.Message, want) || strings.Contains(se.Message, text[:10]) {
			t.Errorf("got %v, want %q", err, want)
		} else if !strings.Contains(want, "500") && !strings.Contains(se.Message, string(domain.RuleLineLength)) {
			t.Errorf("no rule in %q", se.Message)
		}
	}
	if jobs, err := s.ChapterJobs(context.Background(), "one", "ch001"); err != nil || len(jobs) != 1 {
		t.Errorf("%d jobs, %v", len(jobs), err)
	}
	job, err := s.EditBalloon(context.Background(), "one", "ch001", app.EditRequest{Panel: "3", Balloon: 1, Text: strings.Repeat("ж", 90), MaxUSD: 1})
	if err != nil {
		t.Fatal(err)
	}
	if job = s.wait(job.ID); job.Status != domain.JobSucceeded {
		t.Errorf("job %+v, %+v", job, job.Error)
	}
}

// brokenSettings is a store that cannot record the settings of a chapter.
type brokenSettings struct{ ports.ProjectStore }

func (brokenSettings) SetDrawn(context.Context, string, int, domain.MangaSettings) error {
	return errors.New("disk is full")
}

// The client is sent to the log, so the reason must be there.
func TestServiceLogsWhyItFailed(t *testing.T) {
	s := newMangaService(t)
	s.Projects = brokenSettings{s.Projects}
	s.start()
	job := s.wait(s.generate("one", "ch001").ID)
	if job.Status != domain.JobFailed || job.Error.Code != string(app.CodeInternal) || strings.Contains(job.Error.Message, "disk") {
		t.Errorf("job %+v, %+v", job, job.Error)
	}
	if !strings.Contains(s.log.String(), "disk is full") || s.canon.saved != 1 || s.exports != 1 {
		t.Errorf("canon saved %d times, %d exports, log:\n%s", s.canon.saved, s.exports, s.log)
	}
}

// A client cannot see that portraits are missing, so the log of the service
// has to say so, without the reason as the tool words it.
func TestServiceLogsCropFailures(t *testing.T) {
	s := newMangaService(t)
	parse, pipeline := s.Parse, s.NewPipeline
	s.Parse = func(f domain.SourceFormat, data []byte, chapter int) (domain.Chapter, []domain.Illustration, error) {
		ch, _, err := parse(f, data, chapter)
		return ch, []domain.Illustration{{
			ID: "ill-001", ContentType: "image/png", Data: tinyPNG("art"), Anchors: []domain.IllustrationAnchor{{Chapter: 1, Near: "Рен"}},
		}}, err
	}
	s.NewPipeline = func(set domain.MangaSettings, name string, maxUSD float64) (*app.Pipeline, error) {
		p, err := pipeline(set, name, maxUSD)
		p.RefCropper = &cropper{err: ports.HideFromLog(errors.New("C:/secret/path: "+secret), "exit code 1")}
		return p, err
	}
	s.start()
	r := generateRequest()
	r.Illustrations = true
	job, err := s.Generate(context.Background(), "one", "ch001", r)
	if err != nil {
		t.Fatal(err)
	}
	if job = s.wait(job.ID); job.Status != domain.JobSucceeded {
		t.Fatalf("job %+v, %+v", job, job.Error)
	}
	log := s.log.String()
	if !strings.Contains(log, `level=WARN msg="portraits not cut out`) || !strings.Contains(log, "illustrations=1") ||
		strings.Contains(log, "secret") || strings.Contains(log, secret) {
		t.Errorf("log:\n%s", log)
	}
}

// lostManga is a repository whose chapter went away after the list was made.
type lostManga struct{ ports.MangaRepository }

func (lostManga) LoadManga(context.Context, string, int) (domain.MangaAdaptation, error) {
	return domain.MangaAdaptation{}, fmt.Errorf("%w: C:/secret/path", ports.ErrNotFound)
}

func TestServiceChapterPanels(t *testing.T) {
	s, ctx := newMangaService(t), context.Background()
	s.start()
	for name, tc := range map[string]struct {
		project, chapter string
		want             app.ErrorCode
	}{
		"not drawn":       {"one", "ch001", app.CodeNotDrawn},
		"unknown chapter": {"one", "ch009", app.CodeNotFound},
		"unknown project": {"none", "ch001", app.CodeNotFound},
		"bad id":          {"../one", "ch001", app.CodeInvalidRequest},
	} {
		if _, err := s.ChapterPanels(ctx, tc.project, tc.chapter); codeOf(err) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.wait(s.generate("one", "ch001").ID)
	got, err := s.ChapterPanels(ctx, "one", "ch001")
	if err != nil || got.ChapterID != "ch001" || len(got.Pages) == 0 || len(got.Pages[0].Panels) == 0 {
		t.Errorf("panels %+v, %v", got, err)
	}
	s.Manga = lostManga{s.Manga}
	if _, err := s.ChapterPanels(ctx, "one", "ch001"); codeOf(err) != app.CodeNotDrawn || strings.Contains(err.Error(), "secret") {
		t.Errorf("lost chapter: %v", err)
	}
	if strings.Contains(s.log.String(), secret) {
		t.Error("the log has the text of the chapter")
	}
}
