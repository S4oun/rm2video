package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// twoPages is long enough for the fake storyboarder to fill two pages.
var twoPages = strings.Repeat("Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\n— Пора, Аки, — сказал Рен.\nУтро было тихим, и Аки молчала.\n", 2)

// countingImages counts what is drawn and can hold the panels until the job is
// canceled.
type countingImages struct {
	fake.Images
	panels, sheets atomic.Int32
	hold           atomic.Bool
}

func (c *countingImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	c.panels.Add(1)
	if c.hold.Load() {
		<-ctx.Done()
		return ports.Generated{}, fmt.Errorf("draw: %w", ctx.Err())
	}
	return c.Images.Keyframe(ctx, req)
}

func (c *countingImages) CharacterSheet(ctx context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	c.sheets.Add(1)
	return c.Images.CharacterSheet(ctx, req)
}

// textComposer makes a tiny page that depends on the pictures and the text,
// which the empty boxes of the fake do not, and counts what it typeset.
type textComposer struct {
	fake.Composer
	mu    sync.Mutex
	pages []int
}

func (c *textComposer) Compose(_ context.Context, req ports.ComposeRequest) (ports.ComposedPage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pages = append(c.pages, req.Page.PageNumber)
	raw, err := json.Marshal(req)
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("page: %w", err)
	}
	h, img := sha256.Sum256(raw), image.NewGray(image.Rect(0, 0, 8, 4))
	copy(img.Pix, h[:])
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return ports.ComposedPage{}, fmt.Errorf("page: %w", err)
	}
	return ports.ComposedPage{Generated: ports.Generated{Data: buf.Bytes(), ContentType: "image/png"}, BalloonsLayout: json.RawMessage("{}")}, nil
}

// typeset returns the pages made since the last call.
func (c *textComposer) typeset() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.pages
	c.pages = nil
	return out
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type testAPI struct {
	t      *testing.T
	h      http.Handler
	svc    *app.MangaService
	out    string
	images *countingImages
	pages  *textComposer
	log    *lockedBuffer
}

const allowedOrigin = "http://localhost:3000"

// namedBoard is a storyboarder with a name of its own that counts its layouts.
type namedBoard struct {
	fake.Storyboarder
	name    string
	layouts atomic.Int32
}

func (b *namedBoard) Name() string { return b.name }

func (b *namedBoard) WriteLayout(ctx context.Context, req ports.LayoutRequest) (domain.MangaChapter, ports.LLMCall, error) {
	b.layouts.Add(1)
	return b.Storyboarder.WriteLayout(ctx, req)
}

// newTestAPI is the service over fakes, writing to out.
func newTestAPI(t *testing.T, out string) *testAPI {
	t.Helper()
	return newTestAPIWith(t, out, &namedBoard{name: fakeBoard})
}

// newTestAPIWith offers the given storyboarders, the default first.
func newTestAPIWith(t *testing.T, out string, boards ...*namedBoard) *testAPI {
	t.Helper()
	byName, names := map[string]*namedBoard{}, []string{}
	for _, b := range boards {
		byName[b.name], names = b, append(names, b.name)
	}
	store, err := fsstore.New(out)
	if err != nil {
		t.Fatal(err)
	}
	a := &testAPI{t: t, out: out, images: &countingImages{}, pages: &textComposer{}, log: &lockedBuffer{}}
	replace, err := storePaths(out)
	if err != nil {
		t.Fatal(err)
	}
	log, err := newLoggerWith("debug", a.log, replace)
	if err != nil {
		t.Fatal(err)
	}
	a.svc = newService(store, out, log, func(s domain.MangaSettings, storyboarder string, maxUSD float64) (*app.Pipeline, error) {
		p := mangaPipeline(store, a.images, a.pages, log, s.Style, maxUSD)
		p.Storyboarder = byName[storyboarder]
		return p, nil
	}, names, "", 1)
	if err := a.svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.svc.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	a.h = newAPI(a.svc, apiConfig{maxUpload: 100 << 10, origins: []string{allowedOrigin}, loopback: true, log: log})
	return a
}

// wantNoPaths checks that the log does not tell where the store is.
func (a *testAPI) wantNoPaths() {
	a.t.Helper()
	log := strings.ReplaceAll(a.log.String(), `\\`, `\`) // as it was before quoting
	if strings.Contains(log, a.out) {
		a.t.Errorf("the log has absolute paths:\n%s", log)
	}
}

// do sends a request as it is on the wire: target is not cleaned.
func (a *testAPI) do(method, target string, body io.Reader, header ...string) *httptest.ResponseRecorder {
	a.t.Helper()
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:8080"
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, r)
	return w
}

func (a *testAPI) get(target string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.do(http.MethodGet, target, nil)
}

func (a *testAPI) post(target, body string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.do(http.MethodPost, target, strings.NewReader(body), "Content-Type", "application/json")
}

// decode checks the status and reads the JSON of an answer.
func decode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var v T
	if w.Code != status || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return v
}

// wantError checks an answer in the one form all errors have.
func wantError(t *testing.T, name string, w *httptest.ResponseRecorder, status int, code app.ErrorCode) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	dec.DisallowUnknownFields()
	var body errorBody
	err := dec.Decode(&body)
	if w.Code != status || err != nil || body.Error.Code != string(code) || body.Error.Message == "" ||
		w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s: status %d, want %d %s: %s (%v)", name, w.Code, status, code, w.Body, err)
	}
}

func (a *testAPI) project(id string) string {
	a.t.Helper()
	decode[domain.WebProject](a.t, a.post("/api/v1/projects", fmt.Sprintf(`{"id":%q,"title":"Книга","rights":"own"}`, id)), http.StatusCreated)
	return "/api/v1/projects/" + id
}

// upload adds a text chapter and returns its address.
func (a *testAPI) upload(project, text string) string {
	a.t.Helper()
	w := a.do(http.MethodPost, project+"/chapters?filename=skazka.txt", strings.NewReader(text))
	ch := decode[domain.WebChapter](a.t, w, http.StatusCreated)
	if want := project + "/chapters/" + ch.ID; w.Header().Get("Location") != want {
		a.t.Errorf("Location %q", w.Header().Get("Location"))
	}
	return project + "/chapters/" + ch.ID
}

// finish follows an accepted job to its end.
func (a *testAPI) finish(w *httptest.ResponseRecorder) domain.Job {
	a.t.Helper()
	job := decode[domain.Job](a.t, w, http.StatusAccepted)
	where := w.Header().Get("Location")
	if job.ID == "" || where != "/api/v1/jobs/"+job.ID || job.Status != domain.JobQueued {
		a.t.Fatalf("accepted %+v at %q", job, where)
	}
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if job = decode[domain.Job](a.t, a.get(where), http.StatusOK); job.Status.Final() {
			return job
		}
	}
	a.t.Fatal("the job did not end")
	return job
}

func (a *testAPI) succeed(w *httptest.ResponseRecorder) domain.Job {
	a.t.Helper()
	job := a.finish(w)
	if job.Status != domain.JobSucceeded || job.Error != nil {
		a.t.Fatalf("job %+v, error %+v", job, job.Error)
	}
	return job
}

// archive is the pages of the chapter's cbz, checked against the page files.
func (a *testAPI) archive(chapter string) []string {
	a.t.Helper()
	w := a.get(chapter + "/chapter.cbz")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/vnd.comicbook+zip" ||
		!strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment; ") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		a.t.Fatalf("archive: %d %v", w.Code, w.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		a.t.Fatal(err)
	}
	var pages []string
	for i, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			a.t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			a.t.Fatal(err)
		}
		if page := a.get(fmt.Sprintf("%s/pages/%d", chapter, i+1)); page.Body.String() != string(data) {
			a.t.Errorf("page %d is not the one in the archive", i+1)
		}
		pages = append(pages, string(data))
	}
	return pages
}

func TestAPIFromUploadToPages(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	if got := a.get("/healthz").Body.String(); got != "{\"status\":\"ok\"}\n" {
		t.Errorf("health %q", got)
	}
	project := a.project("demo")
	wantError(t, "bible of nothing", a.get(project+"/bible"), http.StatusNotFound, app.CodeNotFound)
	chapter := a.upload(project, twoPages)
	if w := a.get(chapter); strings.Contains(w.Body.String(), "молчал") || decode[domain.WebChapter](t, w, http.StatusOK).Status != domain.ChapterUploaded {
		t.Errorf("chapter %s", w.Body)
	}
	if pages := decode[struct{ Pages []pageLink }](t, a.get(chapter+"/pages"), http.StatusOK); pages.Pages == nil || len(pages.Pages) != 0 {
		t.Errorf("pages before the job: %+v", pages)
	}

	job := a.succeed(a.post(chapter+"/generate", `{"max_usd":2,"reading_dir":"rtl","style":"bold"}`))
	if job.Kind != domain.JobGenerate || job.ProjectID != "demo" || job.ChapterID != "ch001" || job.RunID == "" || job.SpentUSD <= 0 || job.LimitUSD != 2 {
		t.Errorf("job %+v", job)
	}
	if a.images.panels.Load() != 8 {
		t.Errorf("%d panels drawn", a.images.panels.Load())
	}
	links := decode[struct{ Pages []pageLink }](t, a.get(chapter+"/pages"), http.StatusOK).Pages
	if len(links) != 2 || links[1].Number != 2 {
		t.Fatalf("pages %+v", links)
	}
	w := a.get(links[0].URL)
	if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("page: %v, %v", err, w.Header())
	}
	if again := a.do(http.MethodGet, links[0].URL, nil, "If-None-Match", w.Header().Get("ETag")); again.Code != http.StatusNotModified {
		t.Errorf("the same page again: %d", again.Code)
	}
	if named := a.get(chapter + "/pages/page-001"); named.Body.String() != w.Body.String() {
		t.Error("page-001 is not page 1")
	}
	wantError(t, "page 3", a.get(chapter+"/pages/3"), http.StatusNotFound, app.CodeNotFound)
	if b := decode[domain.CharacterBible](t, a.get(project+"/bible"), http.StatusOK); len(b.Characters) != 2 {
		t.Errorf("bible %+v", b)
	}
	first := a.archive(chapter)

	// The style of the chapter is remembered: nothing but one panel is drawn.
	a.images.panels.Store(0)
	a.images.sheets.Store(0)
	a.pages.typeset()
	job = a.succeed(a.post(chapter+"/edit-balloon", `{"panel":3,"balloon":1,"text":"Секрет!"}`))
	edited := a.archive(chapter)
	if a.images.panels.Load() != 0 || job.SpentUSD != 0 || edited[0] == first[0] || edited[1] != first[1] ||
		!slices.Equal(a.pages.typeset(), []int{1}) {
		t.Errorf("edit: %d panels, job %+v", a.images.panels.Load(), job)
	}
	job = a.succeed(a.post(chapter+"/regen", `{"panel":"demo-ch001-p002-2"}`))
	redrawn := a.archive(chapter)
	if a.images.panels.Load() != 1 || a.images.sheets.Load() != 0 || job.SpentUSD != fake.KeyframeUSD || redrawn[0] != edited[0] || redrawn[1] == edited[1] ||
		!slices.Equal(a.pages.typeset(), []int{2}) {
		t.Errorf("regen: %d panels, job %+v", a.images.panels.Load(), job)
	}
	job = a.succeed(a.post(chapter+"/regen", `{"panel":6,"seed":0}`))
	if back := a.archive(chapter); a.images.panels.Load() != 1 || job.SpentUSD != 0 || back[1] != edited[1] {
		t.Errorf("seed 0: job %+v", job)
	}

	wantError(t, "generate over edits", a.post(chapter+"/generate", `{"reading_dir":"rtl","style":"bold"}`), http.StatusConflict, app.CodeChapterEdited)
	a.succeed(a.post(chapter+"/generate", `{"reading_dir":"rtl","style":"bold","discard_edits":true}`))
	if got := a.archive(chapter); a.images.panels.Load() != 1 || got[0] != first[0] || got[1] != first[1] {
		t.Error("the chapter was not made anew from the cache")
	}
	for _, target := range []string{project + "/jobs", chapter + "/jobs"} {
		if jobs := decode[struct{ Jobs []domain.Job }](t, a.get(target), http.StatusOK).Jobs; len(jobs) != 5 || jobs[1].Kind != domain.JobEditBalloon {
			t.Errorf("%s: %+v", target, jobs)
		}
	}
	list := decode[struct{ Projects []domain.WebProject }](t, a.get("/api/v1/projects"), http.StatusOK).Projects
	one := decode[domain.WebProject](t, a.get(project), http.StatusOK)
	chapters := decode[struct{ Chapters []domain.WebChapter }](t, a.get(project+"/chapters"), http.StatusOK).Chapters
	if len(list) != 1 || one.Rights != domain.RightsOwn || len(one.Chapters) != 1 || len(chapters) != 1 || chapters[0].Status != domain.ChapterDrawn {
		t.Errorf("list %+v, project %+v, chapters %+v", list, one, chapters)
	}

	log := a.log.String()
	for _, text := range []string{"Секрет", "молчал", "Пора", "Книга", "skazka"} {
		if strings.Contains(log, text) {
			t.Errorf("%q is in the log", text)
		}
	}
	if !strings.Contains(log, `route="POST /api/v1/projects/{projectId}/chapters/{chapterId}/regen"`) || !strings.Contains(log, "step=panel") {
		t.Errorf("log:\n%.2000s", log)
	}
}

// Chapters of a project share their characters, as with rm2v manga -bible.
func TestAPIChaptersShareTheBible(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	project := a.project("demo")
	one := a.upload(project, "Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\nУтро было тихим, и Аки молчала.")
	two := a.upload(project, "Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи.")
	a.succeed(a.post(one+"/generate", ""))
	first := decode[domain.CharacterBible](t, a.get(project+"/bible"), http.StatusOK)
	a.succeed(a.post(two+"/generate", "{}"))
	both := decode[domain.CharacterBible](t, a.get(project+"/bible"), http.StatusOK)
	if len(first.Characters) != 2 || len(both.Characters) != 3 || a.images.sheets.Load() != 3 || both.Characters[0].ID != first.Characters[0].ID {
		t.Fatalf("%d sheets, bible %+v", a.images.sheets.Load(), both)
	}
	if job := a.succeed(a.post(one+"/generate", "")); job.SpentUSD != 0 {
		t.Errorf("the first chapter again: %+v", job)
	}
}

// What rm2v manga drew can be read and changed here, and continued.
func TestAPIOverAProjectOfTheCLI(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out)
	a := newTestAPI(t, out)
	p := decode[domain.WebProject](t, a.get("/api/v1/projects/demo"), http.StatusOK)
	if p.Rights != domain.RightsOwn || len(p.Chapters) != 1 || p.Chapters[0].ID != "ch001" || p.Chapters[0].HasSource() {
		t.Fatalf("project %+v", p)
	}
	const chapter = "/api/v1/projects/demo/chapters/ch001"
	if pages := a.archive(chapter); len(pages) != 1 || pages[0] != read(t, s.Pages[0]) {
		t.Error("not the pages of the CLI")
	}
	wantError(t, "no source", a.post(chapter+"/generate", ""), http.StatusConflict, app.CodeNoSource)
	a.succeed(a.post(chapter+"/regen", `{"panel":1}`))
	if a.images.panels.Load() != 1 {
		t.Errorf("%d panels drawn", a.images.panels.Load())
	}
	// The rights were declared for the file of the CLI, not for this one.
	const project, more = "/api/v1/projects/demo", "Когда Аки вернулась, её ждала Юна.\nОна ждала, и Юна молчала.\nБыл вечер."
	upload := func(rights string) *httptest.ResponseRecorder {
		body, contentType := form(t, "file:b.txt", more, "rights", rights)
		return a.do(http.MethodPost, project+"/chapters", body, "Content-Type", contentType)
	}
	raw := a.do(http.MethodPost, project+"/chapters?filename=b.txt", strings.NewReader(more))
	wantError(t, "no rights", raw, http.StatusBadRequest, app.CodeRightsRequired)
	wantError(t, "empty rights", upload(""), http.StatusBadRequest, app.CodeRightsRequired)
	wantError(t, "unknown rights", upload("mine"), http.StatusBadRequest, app.CodeInvalidRequest)
	next := decode[domain.WebChapter](t, upload("public_domain"), http.StatusCreated)
	job := a.succeed(a.post(project+"/chapters/"+next.ID+"/generate", ""))
	store, err := fsstore.New(out)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(context.Background(), "demo")
	if err != nil || runs[len(runs)-1].ID != job.RunID || runs[len(runs)-1].Rights != domain.RightsPublicDomain {
		t.Errorf("runs %+v, %v", runs, err)
	}
	// The next file needs its own again.
	raw = a.do(http.MethodPost, project+"/chapters?filename=b.txt", strings.NewReader(more))
	wantError(t, "rights of the last upload", raw, http.StatusBadRequest, app.CodeRightsRequired)
	raw = a.do(http.MethodPost, project+"/chapters?filename=b.txt&rights=own", strings.NewReader(more))
	if ch := decode[domain.WebChapter](t, raw, http.StatusCreated); ch.Rights != domain.RightsOwn {
		t.Errorf("chapter %+v", ch)
	}
	b := decode[domain.CharacterBible](t, a.get("/api/v1/projects/demo/bible"), http.StatusOK)
	if len(b.Characters) != 3 || a.images.sheets.Load() != 1 {
		t.Errorf("%d new sheets, bible %+v", a.images.sheets.Load(), b)
	}
}

func TestAPIStoryboarder(t *testing.T) {
	cli, other := &namedBoard{name: claudeCLI}, &namedBoard{name: fakeBoard}
	a := newTestAPIWith(t, t.TempDir(), cli, other)
	w := a.get("/api/v1/config")
	if want := `{"storyboarder":"claude-cli","storyboarders":["claude-cli","fake"]}` + "\n"; w.Code != http.StatusOK || w.Body.String() != want ||
		w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("config: %d %v %s", w.Code, w.Header(), w.Body)
	}
	w = a.post("/api/v1/config", `{"storyboarder":"fake"}`)
	wantError(t, "config is read-only", w, http.StatusMethodNotAllowed, codeMethod)
	if w.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("Allow %q", w.Header().Get("Allow"))
	}

	chapter := a.upload(a.project("demo"), demoText)
	for _, name := range []string{"anthropic", "gpt", "FAKE", " fake", strings.Repeat("x", 5000)} {
		w := a.post(chapter+"/generate", fmt.Sprintf(`{"storyboarder":%q}`, name))
		wantError(t, name, w, http.StatusBadRequest, app.CodeInvalidRequest)
		if !strings.Contains(w.Body.String(), "claude-cli, fake") || w.Body.Len() > 300 {
			t.Errorf("%.20s: %s", name, w.Body)
		}
	}
	wantError(t, "number", a.post(chapter+"/generate", `{"storyboarder":1}`), http.StatusBadRequest, app.CodeInvalidRequest)
	if jobs := decode[struct{ Jobs []domain.Job }](t, a.get(chapter+"/jobs"), http.StatusOK).Jobs; len(jobs) != 0 {
		t.Errorf("refused requests left jobs %+v", jobs)
	}

	for _, tc := range []struct {
		body             string
		cliRuns, theFake int32
	}{
		{`{"storyboarder":"fake"}`, 0, 1},
		{``, 1, 1},
		{`{"storyboarder":""}`, 1, 1}, // the same question: from the cache
		{`{"storyboarder":"claude-cli","reading_dir":"rtl"}`, 2, 1},
	} {
		a.succeed(a.post(chapter+"/generate", tc.body))
		if cli.layouts.Load() != tc.cliRuns || other.layouts.Load() != tc.theFake {
			t.Errorf("after %s: claude-cli %d, fake %d", tc.body, cli.layouts.Load(), other.layouts.Load())
		}
	}
	// A change of a panel asks no storyboarder.
	a.succeed(a.post(chapter+"/regen", `{"panel":1}`))
	if cli.layouts.Load() != 2 || other.layouts.Load() != 1 {
		t.Error("regen asked for a storyboard")
	}
}

func form(t *testing.T, fields ...string) (body *bytes.Buffer, contentType string) {
	t.Helper()
	body = &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	for i := 0; i < len(fields); i += 2 {
		var w io.Writer
		var err error
		if name, file, ok := strings.Cut(fields[i], ":"); ok {
			w, err = mw.CreateFormFile(name, file)
		} else {
			w, err = mw.CreateFormField(name)
		}
		if err == nil {
			_, err = io.WriteString(w, fields[i+1])
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return body, mw.FormDataContentType()
}

func zipped(t *testing.T, files ...string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i := 0; i < len(files); i += 2 {
		w, err := zw.Create(files[i])
		if err == nil {
			_, err = io.WriteString(w, files[i+1])
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestAPIUpload(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	project := a.project("demo")
	docx := zipped(t, "word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`+
		`<w:p><w:r><w:t>Глава 1</w:t></w:r></w:p><w:p><w:r><w:t>Утро.</w:t></w:r></w:p></w:body></w:document>`)
	epub := zipped(t, "META-INF/container.xml", `<container><rootfiles><rootfile full-path="b.opf"/></rootfiles></container>`,
		"b.opf", `<package><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/><item id="b" href="b.xhtml" media-type="application/xhtml+xml"/>`+
			`</manifest><spine><itemref idref="a"/><itemref idref="b"/></spine></package>`,
		"a.xhtml", `<html><body><p>Утро.</p></body></html>`, "b.xhtml", `<html><body><p>Вечер.</p><p`)
	for _, tc := range []struct {
		name          string
		fields        []string
		status        int
		code          app.ErrorCode
		title, stored string
	}{
		{"text", []string{"file:a.txt", "Глава 1. Утро\nТихо.\nГлава 2. Вечер\nТемно.", "chapter", "2"}, 201, "", "Глава 2. Вечер", "a.txt"},
		{"own title", []string{"title", " Ночь ", "file:a.TXT", "Тихо."}, 201, "", "Ночь", "a.TXT"},
		{"docx", []string{"file:book.docx", docx}, 201, "", "Глава 1", "book.docx"},
		{"epub", []string{"file:book.epub", epub}, 201, "", "", "book.epub"},
		{"damaged chapter", []string{"file:book.epub", epub, "chapter", "2"}, 400, app.CodeBadSource, "", ""},
		{"missing chapter", []string{"file:a.txt", "Тихо.", "chapter", "7"}, 400, app.CodeBadSource, "", ""},
		{"docx by name only", []string{"file:a.docx", "Тихо."}, 400, app.CodeBadSource, "", ""},
		{"empty file", []string{"file:a.txt", ""}, 400, app.CodeBadSource, "", ""},
		{"binary text", []string{"file:a.txt", "a\x00b"}, 400, app.CodeBadSource, "", ""},
		{"extension", []string{"file:a.pdf", "Тихо."}, 415, app.CodeBadFormat, "", ""},
		{"no extension", []string{"file:a", "Тихо."}, 415, app.CodeBadFormat, "", ""},
		{"chapter is no number", []string{"file:a.txt", "Тихо.", "chapter", "one"}, 400, app.CodeInvalidRequest, "", ""},
		{"no file", []string{"title", "x"}, 400, app.CodeInvalidRequest, "", ""},
		{"unknown field", []string{"file:a.txt", "Тихо.", "x", "y"}, 400, app.CodeInvalidRequest, "", ""},
		{"two files", []string{"file:a.txt", "Тихо.", "file:b.txt", "Тихо."}, 400, app.CodeInvalidRequest, "", ""},
		{"too large", []string{"file:a.txt", strings.Repeat("a", 101<<10)}, 413, codeTooLarge, "", ""},
	} {
		body, contentType := form(t, tc.fields...)
		w := a.do(http.MethodPost, project+"/chapters", body, "Content-Type", contentType)
		if tc.code != "" {
			wantError(t, tc.name, w, tc.status, tc.code)
			continue
		}
		if ch := decode[domain.WebChapter](t, w, tc.status); ch.Title != tc.title || ch.FileName != tc.stored {
			t.Errorf("%s: %+v", tc.name, ch)
		}
	}
	for name, tc := range map[string]struct {
		target, body string
		status       int
		code         app.ErrorCode
	}{
		"no name":       {project + "/chapters", "Тихо.", 400, app.CodeInvalidRequest},
		"raw too large": {project + "/chapters?filename=a.txt", strings.Repeat("a", 101<<10), 413, codeTooLarge},
		"no project":    {"/api/v1/projects/nope/chapters?filename=a.txt", "Тихо.", 404, app.CodeNotFound},
	} {
		wantError(t, name, a.do(http.MethodPost, tc.target, strings.NewReader(tc.body)), tc.status, tc.code)
	}
	// A name is never a path.
	w := a.do(http.MethodPost, project+"/chapters?filename=..%2F..%5C%2Fetc%2Fx.txt", strings.NewReader("Тихо."))
	if ch := decode[domain.WebChapter](t, w, http.StatusCreated); ch.FileName != "x.txt" || ch.ID != "ch005" {
		t.Errorf("%+v", ch)
	}
	if log := a.log.String(); strings.Contains(log, "Тихо") || strings.Contains(log, "book.") || strings.Contains(log, "x.txt") {
		t.Errorf("log:\n%s", log)
	}
}

func TestAPIRefusesBadRequests(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	project := a.project("demo")
	chapter := a.upload(project, demoText)
	drawn := a.upload(project, demoText)
	a.succeed(a.post(drawn+"/generate", ""))
	const projects = "/api/v1/projects"
	for _, tc := range []struct {
		target, body string
		status       int
		code         app.ErrorCode
	}{
		{projects, `{"title":"x"}`, 400, app.CodeRightsRequired},
		{projects, `{"title":"x","rights":""}`, 400, app.CodeRightsRequired},
		{projects, `{"title":"x","rights":"mine"}`, 400, app.CodeInvalidRequest},
		{projects, `{"rights":"own"}`, 400, app.CodeInvalidRequest},
		{projects, `{"id":"","title":"x","rights":"own"}`, 400, app.CodeInvalidRequest},
		{projects, `{"id":"../x","title":"x","rights":"own"}`, 400, app.CodeInvalidRequest},
		{projects, `{"id":"demo","title":"x","rights":"own"}`, 409, app.CodeAlreadyExists},
		{projects, `{"title":"x","rights":"own","admin":true}`, 400, app.CodeInvalidRequest},
		{projects, `{"title":`, 400, app.CodeInvalidRequest},
		{projects, `{"title":"x","rights":"own"} {}`, 400, app.CodeInvalidRequest},
		{projects, `{"title":"` + strings.Repeat("a", maxJSONBody) + `"}`, 413, codeTooLarge},
		{chapter + "/generate", `{"max_usd":-1}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"max_usd":0}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"max_usd":NaN}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"max_usd":"NaN"}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"max_usd":1e999}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"reading_dir":"up"}`, 400, app.CodeInvalidRequest},
		{chapter + "/generate", `{"manga_style":"oil"}`, 400, app.CodeInvalidRequest},
		{chapter + "/regen", `{"panel":1}`, 409, app.CodeNotDrawn},
		{project + "/chapters/ch009/generate", ``, 404, app.CodeNotFound},
		{projects + "/nope/chapters/ch001/generate", ``, 404, app.CodeNotFound},
		{drawn + "/regen", `{}`, 400, app.CodeInvalidRequest},
		{drawn + "/regen", `{"panel":99}`, 400, app.CodeInvalidRequest},
		{drawn + "/regen", `{"panel":"nope"}`, 400, app.CodeInvalidRequest},
		{drawn + "/regen", `{"panel":[1]}`, 400, app.CodeInvalidRequest},
		{drawn + "/regen", `{"panel":1,"seed":-1}`, 400, app.CodeInvalidRequest},
		{drawn + "/regen", `{"panel":1,"max_usd":0}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"text":"x"}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":1,"sfx":1,"text":"x"}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":0,"text":"x"}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":-1,"text":"x"}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":9,"text":"x"}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":1}`, 400, app.CodeInvalidRequest},
		{drawn + "/edit-balloon", `{"panel":3,"balloon":1,"text":" "}`, 400, app.CodeInvalidRequest},
	} {
		wantError(t, fmt.Sprintf("%s %.60s", tc.target, tc.body), a.post(tc.target, tc.body), tc.status, tc.code)
	}
	wantError(t, "a form that looks like JSON", a.do(http.MethodPost, projects, strings.NewReader(`{"title":"x","rights":"own"}`), "Content-Type", "text/plain"),
		http.StatusUnsupportedMediaType, codeMediaType)
	if p := decode[domain.WebProject](t, a.post(projects, `{"title":"Без id","rights":"public_domain"}`), http.StatusCreated); domain.ValidateServiceID(p.ID) != nil {
		t.Errorf("new id %q", p.ID)
	}
	if a.images.panels.Load() != 4 {
		t.Errorf("a refused request drew something: %d panels", a.images.panels.Load())
	}
}

func TestAPIBudget(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	chapter := a.upload(a.project("demo"), demoText)
	job := a.finish(a.post(chapter+"/generate", `{"max_usd":0.0001}`))
	if job.Status != domain.JobFailed || job.Error == nil || job.Error.Code != string(app.CodeBudget) || job.SpentUSD != 0 || job.LimitUSD != 0.0001 {
		t.Errorf("job %+v, %+v", job, job.Error)
	}
	if a.images.sheets.Load()+a.images.panels.Load() != 0 {
		t.Error("something was drawn past the limit")
	}
	wantError(t, "no archive", a.get(chapter+"/chapter.cbz"), http.StatusNotFound, app.CodeNotFound)
	a.succeed(a.post(chapter+"/generate", ``))
}

func TestAPIMethodsAndUnknownPaths(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	const chapter = "/api/v1/projects/demo/chapters/ch001"
	for target, allow := range map[string]string{
		"/healthz": "GET, HEAD", "/api/v1/projects": "GET, HEAD, POST", "/api/v1/projects/demo": "GET, HEAD",
		"/": "GET, HEAD", "/assets/app.js": "GET, HEAD", "/api/v1/projects/demo/bible/log": "GET, HEAD", chapter + "/panels": "GET, HEAD",
		"/api/v1/projects/demo/bible": "GET, HEAD", "/api/v1/projects/demo/jobs": "GET, HEAD", "/api/v1/projects/demo/chapters": "GET, HEAD, POST",
		chapter: "GET, HEAD", chapter + "/jobs": "GET, HEAD", chapter + "/pages": "GET, HEAD", chapter + "/pages/1": "GET, HEAD",
		chapter + "/chapter.cbz": "GET, HEAD", chapter + "/generate": "POST", chapter + "/regen": "POST", chapter + "/edit-balloon": "POST",
		"/api/v1/jobs/job-000001": "GET, HEAD",
	} {
		w := a.do(http.MethodDelete, target, nil)
		wantError(t, target, w, http.StatusMethodNotAllowed, codeMethod)
		if got := w.Header().Get("Allow"); got != allow {
			t.Errorf("%s: Allow %q, want %q", target, got, allow)
		}
	}
	for _, target := range []string{"/unknown", "/index.html", "/api", "/api/v1/unknown", "/api/v1/", "/api/v1/projects/", "/api/v2/projects", chapter + "/source", "/healthz/x"} {
		wantError(t, target, a.get(target), http.StatusNotFound, app.CodeNotFound)
	}
}

func TestAPIPathTraversal(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	a := newTestAPI(t, out)
	a.upload(a.project("demo"), demoText)
	// What an escape would find.
	for _, path := range []string{filepath.Join(dir, "secret"), filepath.Join(out, "secret")} {
		if err := os.MkdirAll(filepath.Join(path, "service"), 0o750); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(path, "service", "project.json"), []byte(`{"id":"secret","title":"SECRET"}`))
		write(t, filepath.Join(path, "bible.json"), []byte(`{"characters":[]}`))
	}
	ids := []string{
		"..", "../secret", "../../secret", "..%2fsecret", "..%2F..%2Fsecret", "%2e%2e", "%2e%2e%2fsecret", "%2e%2e/secret", `..%5csecret`, "%5c%5chost%5cshare",
		"%2fetc", "c:%5cwindows", "c:", "demo.", "demo%00", ".", "%2e", "demo..", "nul", "DEMO", "demo%20", "%252e%252e", "", "/etc/passwd",
	}
	for _, id := range ids {
		for _, target := range []string{
			"/api/v1/projects/" + id, "/api/v1/projects/" + id + "/bible", "/api/v1/projects/" + id + "/chapters/ch001/chapter.cbz",
			"/api/v1/projects/demo/chapters/" + id, "/api/v1/projects/demo/chapters/" + id + "/pages/1", "/api/v1/jobs/" + id,
			"/api/v1/projects/demo/chapters/ch001/pages/" + id,
		} {
			w := a.get(target)
			// An empty id leaves the path of the list of pages or nothing.
			if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "SECRET") || strings.Contains(w.Body.String(), "out") {
				t.Errorf("%s: %d %s", target, w.Code, w.Body)
			}
		}
	}
	for _, page := range []string{"0", "-1", "+1", "1.5", "one", "page-", "page-0", "page--1", "page-001.png", "0x1", "99999999999999999999", "page-page-1"} {
		wantError(t, "page "+page, a.get("/api/v1/projects/demo/chapters/ch001/pages/"+page), http.StatusBadRequest, app.CodeInvalidRequest)
	}
}

func TestAPIOrigins(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	const target, body = "/api/v1/projects", `{"title":"x","rights":"own"}`
	for _, tc := range []struct {
		method, origin string
		status         int
		allowed        bool
	}{
		{http.MethodGet, "", 200, false},
		{http.MethodGet, allowedOrigin, 200, true},
		{http.MethodGet, "http://evil.example", 200, false}, // the browser hides the answer
		{http.MethodPost, allowedOrigin, 201, true},
		{http.MethodPost, "http://127.0.0.1:8080", 201, false}, // the same origin
		{http.MethodPost, "http://evil.example", 403, false},
		{http.MethodPost, "null", 403, false},
		{http.MethodPost, allowedOrigin + ".evil.example", 403, false},
	} {
		w := a.do(tc.method, target, strings.NewReader(body), "Origin", tc.origin, "Content-Type", "application/json")
		if w.Code != tc.status || !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Origin") {
			t.Errorf("%s from %q: %d %s", tc.method, tc.origin, w.Code, w.Body)
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); (got != "") != tc.allowed || tc.allowed && got != tc.origin {
			t.Errorf("%s from %q: allowed %q", tc.method, tc.origin, got)
		}
	}
	preflight := func(origin string) *httptest.ResponseRecorder {
		return a.do(http.MethodOptions, target, nil, "Origin", origin, "Access-Control-Request-Method", "POST", "Access-Control-Request-Headers", "content-type")
	}
	if w := preflight(allowedOrigin); w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != allowedOrigin ||
		!strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "POST") || w.Header().Get("Access-Control-Allow-Headers") != "Content-Type" {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
	wantError(t, "preflight of a stranger", preflight("http://evil.example"), http.StatusForbidden, codeForbidden)
	wantError(t, "OPTIONS that is no preflight", a.do(http.MethodOptions, target, nil), http.StatusMethodNotAllowed, codeMethod)

	// DNS rebinding: a name of somebody else that points here.
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Host = "evil.example:8080"
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, r)
	wantError(t, "foreign host", w, http.StatusForbidden, codeForbidden)
	for host, want := range map[string]bool{"localhost": true, "LOCALHOST:1": true, "127.0.0.1": true, "[::1]:80": true, "[::1]": true, "10.0.0.1": false, "": false} {
		if localHost(host) != want {
			t.Errorf("host %q", host)
		}
	}
}

// Neither a panic nor an error of the store tells the client anything.
func TestAPIInternalErrors(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	project := a.project("demo")
	write(t, filepath.Join(a.out, "projects", "demo", "service", "project.json"), []byte("{"))
	wantError(t, "damaged project", a.get(project), http.StatusInternalServerError, app.CodeInternal)

	h := &api{apiConfig: apiConfig{log: slog.New(slog.NewTextHandler(a.log, nil))}}
	a.h = h.logged(h.recovered(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		panic(errors.New("SECRET"))
	})))
	wantError(t, "panic", a.get("/x"), http.StatusInternalServerError, app.CodeInternal)
	if log := a.log.String(); strings.Contains(log, "SECRET") || !strings.Contains(log, "request panicked") || !strings.Contains(log, "status=500") {
		t.Errorf("log:\n%s", log)
	}
}

// The bible is saved after the chapter. If that fails, the chapter still asks
// the same question when it is repeated, so nothing is paid for twice.
func TestAPIRepeatAfterTheBibleWasNotSaved(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	project := a.project("demo")
	chapter := a.upload(project, demoText)
	const lock = "bible.json.lock"
	blocker := filepath.Join(a.out, "projects", "demo", lock)
	if err := os.Mkdir(blocker, 0o750); err != nil {
		t.Fatal(err)
	}
	job := a.finish(a.post(chapter+"/generate", ""))
	if job.Status != domain.JobFailed || job.Error.Code != string(app.CodeBible) {
		t.Fatalf("job %+v, %+v", job, job.Error)
	}
	if !strings.Contains(job.Error.Message, "lock file") || !strings.Contains(job.Error.Message, "log of the service") {
		t.Errorf("the client is told %q", job.Error.Message)
	}
	if log := a.log.String(); !strings.Contains(log, lock) {
		t.Errorf("the log does not name the lock:\n%s", log)
	}
	a.wantNoPaths()
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	a.succeed(a.post(chapter+"/generate", ""))
	store, err := fsstore.New(a.out)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(context.Background(), "demo")
	if err != nil || len(runs) != 2 {
		t.Fatalf("%d runs, %v", len(runs), err)
	}
	var ledger app.Ledger
	if err := json.Unmarshal(runs[1].Ledger, &ledger); err != nil {
		t.Fatal(err)
	}
	if ledger.CacheHits() == 0 || ledger.CacheHits() != len(ledger.Entries) { // the fake storyboard costs nothing, so count steps
		t.Errorf("asked again: %+v", ledger.Entries)
	}
}

// One damaged file hides what is in it, not everything else.
func TestAPIOutlivesDamagedRecords(t *testing.T) {
	out := t.TempDir()
	a := newTestAPI(t, out)
	a.project("good")
	a.project("bad")
	write(t, filepath.Join(out, "projects", "bad", "service", "project.json"), nil)
	list := decode[struct{ Projects []domain.WebProject }](t, a.get("/api/v1/projects"), http.StatusOK).Projects
	if len(list) != 1 || list[0].ID != "good" || !strings.Contains(a.log.String(), "level=WARN") {
		t.Errorf("projects %+v", list)
	}
	wantError(t, "damaged project", a.get("/api/v1/projects/bad"), http.StatusInternalServerError, app.CodeInternal)
	if !strings.Contains(a.log.String(), "decode projects") {
		t.Errorf("the log does not name the file:\n%s", a.log)
	}
	a.wantNoPaths()
	if err := os.MkdirAll(filepath.Join(out, "jobs"), 0o750); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(out, "jobs", "job-000001.json"), nil)
	next := newTestAPI(t, out)
	next.succeed(next.post(next.upload("/api/v1/projects/good", demoText)+"/generate", ""))
	if jobs := decode[struct{ Jobs []domain.Job }](t, next.get("/api/v1/projects/good/jobs"), http.StatusOK).Jobs; len(jobs) != 1 || jobs[0].ID != "job-000002" {
		t.Errorf("jobs %+v", jobs)
	}
}
