package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// maxJSONBody is far more than the longest text a request may carry.
const maxJSONBody = 64 << 10

// Codes of errors that are only about HTTP. The others are app.ErrorCode.
const (
	codeForbidden  app.ErrorCode = "forbidden"
	codeMethod     app.ErrorCode = "method_not_allowed"
	codeTooLarge   app.ErrorCode = "payload_too_large"
	codeMediaType  app.ErrorCode = "unsupported_media_type"
	codeBadRequest               = app.CodeInvalidRequest
)

// statusOf tells the HTTP status of an error code; 500 for the rest.
var statusOf = map[app.ErrorCode]int{
	app.CodeInvalidRequest: http.StatusBadRequest,
	app.CodeRightsRequired: http.StatusBadRequest,
	app.CodeBadSource:      http.StatusBadRequest,
	app.CodeBadFormat:      http.StatusUnsupportedMediaType,
	app.CodeNotFound:       http.StatusNotFound,
	app.CodeAlreadyExists:  http.StatusConflict,
	app.CodeJobActive:      http.StatusConflict,
	app.CodeNoSource:       http.StatusConflict,
	app.CodeNotDrawn:       http.StatusConflict,
	app.CodeChapterEdited:  http.StatusConflict,
	app.CodeStopping:       http.StatusServiceUnavailable,
	codeForbidden:          http.StatusForbidden,
	codeMethod:             http.StatusMethodNotAllowed,
	codeTooLarge:           http.StatusRequestEntityTooLarge,
	codeMediaType:          http.StatusUnsupportedMediaType,
}

func httpError(code app.ErrorCode, format string, args ...any) error {
	return &app.ServiceError{Code: code, Message: fmt.Sprintf(format, args...)}
}

type apiConfig struct {
	maxUpload int64    // bytes of a whole upload request
	origins   []string // that may use the API from a browser
	loopback  bool     // only this computer can connect
	style     string   // of a request without one
	log       *slog.Logger
}

// api is the HTTP side of an app.MangaService. It turns requests into calls
// and results into JSON; every rule is in app and domain.
type api struct {
	svc *app.MangaService
	apiConfig
}

type apiHandler func(w http.ResponseWriter, r *http.Request) error

func newAPI(svc *app.MangaService, cfg apiConfig) http.Handler {
	a := &api{svc: svc, apiConfig: cfg}
	const (
		project = "/api/v1/projects/{projectId}"
		chapter = project + "/chapters/{chapterId}"
	)
	mux := http.NewServeMux()
	for path, methods := range map[string]map[string]apiHandler{
		"/{$}":                    {http.MethodGet: webIndex},
		"/assets/{name}":          {http.MethodGet: webAsset},
		"/healthz":                {http.MethodGet: health},
		"/api/v1/config":          {http.MethodGet: a.getConfig},
		"/api/v1/projects":        {http.MethodGet: a.listProjects, http.MethodPost: a.createProject},
		project:                   {http.MethodGet: a.getProject},
		project + "/bible":        {http.MethodGet: a.getBible},
		project + "/bible/log":    {http.MethodGet: a.getCanonLog},
		project + "/jobs":         {http.MethodGet: a.listProjectJobs},
		project + "/chapters":     {http.MethodGet: a.listChapters, http.MethodPost: a.addChapter},
		chapter:                   {http.MethodGet: a.getChapter},
		chapter + "/jobs":         {http.MethodGet: a.listChapterJobs},
		chapter + "/generate":     {http.MethodPost: a.generate},
		chapter + "/regen":        {http.MethodPost: a.regen},
		chapter + "/edit-balloon": {http.MethodPost: a.editBalloon},
		chapter + "/panels":       {http.MethodGet: a.listPanels},
		chapter + "/pages":        {http.MethodGet: a.listPages},
		chapter + "/pages/{page}": {http.MethodGet: a.getPage},
		chapter + "/chapter.cbz":  {http.MethodGet: a.getCBZ},
		"/api/v1/jobs/{jobId}":    {http.MethodGet: a.getJob},
	} {
		var allow []string
		for method, h := range methods {
			mux.Handle(method+" "+path, a.handle(h))
			allow = append(allow, method)
			if method == http.MethodGet {
				allow = append(allow, http.MethodHead)
			}
		}
		slices.Sort(allow)
		mux.Handle(path, a.handle(func(w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			return httpError(codeMethod, "the method is not allowed here")
		}))
	}
	mux.Handle("/", a.handle(func(http.ResponseWriter, *http.Request) error {
		return httpError(app.CodeNotFound, "there is nothing at this address")
	}))
	return a.logged(a.recovered(webHeaders(a.guarded(mux))))
}

// handle writes the error of h, if any.
func (a *api) handle(h apiHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			a.fail(w, r, err)
		}
	})
}

type errorBody struct {
	Error domain.JobError `json:"error"`
}

// fail answers with an error. Only the message of a ServiceError goes to the
// client; anything else is logged and reported as internal.
func (a *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	body := domain.JobError{Code: string(app.CodeInternal), Message: "internal error, see the log of the service"}
	status := http.StatusInternalServerError
	var se *app.ServiceError
	if errors.As(err, &se) && statusOf[se.Code] != 0 {
		status, body = statusOf[se.Code], domain.JobError{Code: string(se.Code), Message: se.Message}
	} else if r.Context().Err() == nil { // else the client is gone
		a.log.LogAttrs(r.Context(), slog.LevelError, "request failed", slog.String("route", r.Pattern), slog.Any("error", ports.LogError(err)))
	}
	if err := reply(w, status, errorBody{body}); err != nil {
		a.log.LogAttrs(r.Context(), slog.LevelDebug, "answer not sent", slog.Any("error", err))
	}
}

// reply writes v as JSON.
func reply(w http.ResponseWriter, status int, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode the answer: %w", err)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(raw, '\n')) // the client is gone, there is nobody to tell
	return nil
}

// statusWriter remembers what was answered.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err //nolint:wrapcheck // a transparent wrapper
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logged writes one record per request. It names the route, never the path or
// the query: a client may put a file name or a title there.
func (a *api) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, ctx := time.Now(), r.Context()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			a.log.LogAttrs(ctx, slog.LevelInfo, "request", slog.String("method", knownMethod(r.Method)), slog.String("route", r.Pattern),
				slog.Int("status", sw.status), slog.Int64("bytes", sw.bytes), slog.Duration("duration", time.Since(start)))
		}()
		next.ServeHTTP(sw, r)
	})
}

// knownMethod keeps a made-up method, which is any text, out of the log.
func knownMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return m
	}
	return "other"
}

func (a *api) recovered(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler { //nolint:errorlint // the sentinel itself, as net/http compares it
				panic(v)
			}
			// The value may quote the request.
			a.log.LogAttrs(ctx, slog.LevelError, "request panicked", slog.String("route", r.Pattern),
				slog.String("type", fmt.Sprintf("%T", v)), slog.String("stack", string(debug.Stack())))
			if sw, ok := w.(*statusWriter); ok && sw.status != 0 {
				panic(http.ErrAbortHandler) // half an answer must not look whole
			}
			a.fail(w, r, errors.New("panic"))
		}()
		next.ServeHTTP(w, r)
	})
}

// guarded refuses what a web page of somebody else could send. There is no
// authentication, and a job spends money, so CORS alone is not enough: a
// browser sends a form or a plain text request without asking first and only
// hides the answer.
func (a *api) guarded(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Add("Vary", "Origin")
		// A page may point its own name at 127.0.0.1 and be of the same
		// origin then, but the name stays in Host.
		if a.loopback && !localHost(r.Host) {
			a.fail(w, r, httpError(codeForbidden, "use the address of this computer, e.g. 127.0.0.1"))
			return
		}
		origin := r.Header.Get("Origin")
		listed := slices.Contains(a.origins, origin)
		if listed {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Expose-Headers", "Location, Content-Disposition")
		}
		preflight := r.Method == http.MethodOptions && origin != "" && r.Header.Get("Access-Control-Request-Method") != ""
		if origin != "" && !listed && origin != "http://"+r.Host && (preflight || r.Method != http.MethodGet && r.Method != http.MethodHead) {
			a.fail(w, r, httpError(codeForbidden, "this origin may not use the API, see -cors-origin"))
			return
		}
		if preflight {
			h.Add("Vary", "Access-Control-Request-Method")
			h.Add("Vary", "Access-Control-Request-Headers")
			h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST")
			h.Set("Access-Control-Allow-Headers", "Content-Type")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !plainPath(r.URL) {
			a.fail(w, r, httpError(app.CodeNotFound, "there is nothing at this address"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// plainPath reports whether ServeMux would take the path as it is. It answers
// others with a redirect to a cleaned path, which no client needs.
func plainPath(u *url.URL) bool {
	parts := strings.Split(u.EscapedPath(), "/")
	if len(parts) < 2 || parts[0] != "" {
		return false
	}
	for i, part := range parts[1:] {
		if part == "." || part == ".." || part == "" && i != len(parts)-2 {
			return false
		}
	}
	return true
}

func health(w http.ResponseWriter, _ *http.Request) error {
	return reply(w, http.StatusOK, map[string]string{"status": "ok"})
}

// getConfig tells what a generate request may choose. Paths, models and other
// flags stay out of it.
func (a *api) getConfig(w http.ResponseWriter, _ *http.Request) error {
	return reply(w, http.StatusOK, struct {
		Storyboarder  string   `json:"storyboarder"` // the default
		Storyboarders []string `json:"storyboarders"`
	}{a.svc.DefaultStoryboarder(), a.svc.Storyboarders})
}

func (a *api) listProjects(w http.ResponseWriter, r *http.Request) error {
	projects, err := a.svc.ListProjects(r.Context())
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"projects": projects})
}

func (a *api) createProject(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		ID     *string            `json:"id"`
		Title  string             `json:"title"`
		Rights domain.RightsBasis `json:"rights"`
	}
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	id := ""
	if req.ID != nil {
		if id = *req.ID; id == "" {
			return httpError(codeBadRequest, "id is empty; leave it out to get a new one")
		}
	}
	p, err := a.svc.CreateProject(r.Context(), id, req.Title, req.Rights)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/api/v1/projects/"+p.ID)
	return reply(w, http.StatusCreated, p)
}

func (a *api) getProject(w http.ResponseWriter, r *http.Request) error {
	p, err := a.svc.Project(r.Context(), r.PathValue("projectId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, p)
}

func (a *api) getBible(w http.ResponseWriter, r *http.Request) error {
	b, err := a.svc.Bible(r.Context(), r.PathValue("projectId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, b)
}

func (a *api) getCanonLog(w http.ResponseWriter, r *http.Request) error {
	entries, err := a.svc.CanonEntries(r.Context(), r.PathValue("projectId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"canon_log": entries})
}

func (a *api) listChapters(w http.ResponseWriter, r *http.Request) error {
	p, err := a.svc.Project(r.Context(), r.PathValue("projectId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"chapters": p.Chapters})
}

// getChapter does not return the text: the client has the file, and what is
// not sent cannot leak.
func (a *api) getChapter(w http.ResponseWriter, r *http.Request) error {
	_, ch, err := a.svc.Chapter(r.Context(), r.PathValue("projectId"), r.PathValue("chapterId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, ch)
}

func (a *api) addChapter(w http.ResponseWriter, r *http.Request) error {
	projectID := r.PathValue("projectId")
	// Do not read a large file for a project that is not there.
	if _, err := a.svc.Project(r.Context(), projectID); err != nil {
		return err
	}
	up, err := a.readUpload(w, r)
	if err != nil {
		return err
	}
	ch, err := a.svc.AddChapter(r.Context(), projectID, up)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/api/v1/projects/"+projectID+"/chapters/"+ch.ID)
	return reply(w, http.StatusCreated, ch)
}

// readUpload reads a form with a file, or a file as the whole body with its
// name in the query.
func (a *api) readUpload(w http.ResponseWriter, r *http.Request) (app.Upload, error) {
	r.Body = http.MaxBytesReader(w, r.Body, a.maxUpload)
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && mediaType == "multipart/form-data" {
		return readForm(r)
	}
	query := r.URL.Query()
	up := app.Upload{FileName: query.Get("filename"), Title: query.Get("title"), Rights: domain.RightsBasis(query.Get("rights"))}
	if up.FileName == "" {
		return up, httpError(codeBadRequest, "send multipart/form-data with a file, or the file itself with ?filename=")
	}
	if up.Chapter, err = sourceChapter(query.Get("chapter")); err != nil {
		return up, err
	}
	up.Data, err = io.ReadAll(r.Body)
	return up, bodyError(err)
}

func readForm(r *http.Request) (app.Upload, error) {
	up := app.Upload{Chapter: 1}
	form, err := r.MultipartReader()
	if err != nil {
		return up, httpError(codeBadRequest, "the form cannot be read")
	}
	seen := map[string]bool{}
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return up, bodyError(err)
		}
		if err := readField(part, seen, &up); err != nil {
			return up, err
		}
	}
	if !seen["file"] {
		return up, httpError(codeBadRequest, "the form has no field file")
	}
	return up, nil
}

func readField(part *multipart.Part, seen map[string]bool, up *app.Upload) error {
	name := part.FormName()
	if seen[name] {
		return httpError(codeBadRequest, "the form has a field twice")
	}
	seen[name] = true
	switch name {
	case "file":
		up.FileName = part.FileName()
		var err error
		up.Data, err = io.ReadAll(part)
		return bodyError(err)
	case "title", "chapter", "rights":
		const longest = 4 << 10
		value, err := io.ReadAll(io.LimitReader(part, longest+1))
		if err != nil {
			return bodyError(err)
		}
		if len(value) > longest {
			return httpError(codeBadRequest, "the field %s is too long", name)
		}
		switch name {
		case "title":
			up.Title = string(value)
		case "rights":
			up.Rights = domain.RightsBasis(value)
		default:
			up.Chapter, err = sourceChapter(string(value))
		}
		return err
	}
	return httpError(codeBadRequest, "unknown field in the form: want file, chapter, title and rights")
}

// sourceChapter reads the index of the chapter inside the file, 1 if it is not
// given.
func sourceChapter(value string) (int, error) {
	if value == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, httpError(codeBadRequest, "chapter must be a number from 0")
	}
	return n, nil
}

// bodyError explains why a body could not be read.
func bodyError(err error) error {
	if err == nil {
		return nil
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return httpError(codeTooLarge, "the request is larger than %d bytes", tooLarge.Limit)
	}
	return httpError(codeBadRequest, "the request body cannot be read")
}

// readJSON reads one JSON object. No body at all leaves v as it is.
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		return bodyError(err)
	}
	if len(raw) == 0 {
		return nil
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return httpError(codeMediaType, "want Content-Type: application/json")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err = dec.Decode(v)
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) && wrongType.Field != "" {
		return httpError(codeBadRequest, "the field %q has a value of the wrong type", wrongType.Field)
	}
	if err != nil {
		return httpError(codeBadRequest, "the body is not a JSON object with the fields of this request")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return httpError(codeBadRequest, "there is something after the JSON object")
	}
	return nil
}

// orDefault is the value of an optional field.
func orDefault[T any](v *T, def T) T {
	if v == nil {
		return def
	}
	return *v
}

func (a *api) generate(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		MaxUSD        *float64           `json:"max_usd"`
		ReadingDir    *domain.ReadingDir `json:"reading_dir"`
		MangaStyle    *domain.MangaStyle `json:"manga_style"`
		Style         *string            `json:"style"`
		DiscardEdits  bool               `json:"discard_edits"`
		Illustrations *bool              `json:"illustrations"`
		Storyboarder  string             `json:"storyboarder"`
	}
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	return a.accept(w, r, func(ctx context.Context, project, chapter string) (domain.Job, error) {
		return a.svc.Generate(ctx, project, chapter, app.GenerateRequest{
			Settings: domain.MangaSettings{
				ReadingDir: orDefault(req.ReadingDir, domain.ReadLTR),
				MangaStyle: orDefault(req.MangaStyle, domain.StyleBWManga),
				Style:      orDefault(req.Style, a.style),
			},
			Storyboarder: req.Storyboarder,
			MaxUSD:       orDefault(req.MaxUSD, app.DefaultMaxUSD),
			DiscardEdits: req.DiscardEdits, Illustrations: orDefault(req.Illustrations, true),
		})
	})
}

// panelRef is the id of a panel or its number, as a string or a number.
type panelRef string

func (p *panelRef) UnmarshalJSON(raw []byte) error {
	var n int
	if json.Unmarshal(raw, &n) == nil {
		*p = panelRef(strconv.Itoa(n))
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("panel: %w", err)
	}
	*p = panelRef(s)
	return nil
}

func (a *api) regen(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Panel  panelRef `json:"panel"`
		Seed   *int     `json:"seed"`
		MaxUSD *float64 `json:"max_usd"`
	}
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	if req.Panel == "" {
		return httpError(codeBadRequest, "panel is required: its id, or its number in the chapter from 1")
	}
	return a.accept(w, r, func(ctx context.Context, project, chapter string) (domain.Job, error) {
		return a.svc.Regen(ctx, project, chapter, app.RegenRequest{
			Panel: string(req.Panel), Take: req.Seed, MaxUSD: orDefault(req.MaxUSD, app.DefaultMaxUSD),
		})
	})
}

func (a *api) editBalloon(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Panel   panelRef `json:"panel"`
		Balloon *int     `json:"balloon"`
		SFX     *int     `json:"sfx"`
		Text    *string  `json:"text"`
		MaxUSD  *float64 `json:"max_usd"`
	}
	if err := readJSON(w, r, &req); err != nil {
		return err
	}
	if req.Panel == "" {
		return httpError(codeBadRequest, "panel is required: its id, or its number in the chapter from 1")
	}
	if (req.Balloon == nil) == (req.SFX == nil) {
		return httpError(codeBadRequest, "give exactly one of balloon and sfx")
	}
	if req.Text == nil {
		return httpError(codeBadRequest, "text is required")
	}
	return a.accept(w, r, func(ctx context.Context, project, chapter string) (domain.Job, error) {
		return a.svc.EditBalloon(ctx, project, chapter, app.EditRequest{
			Panel: string(req.Panel), Balloon: orDefault(req.Balloon, 0), SFX: orDefault(req.SFX, 0), Text: *req.Text,
			MaxUSD: orDefault(req.MaxUSD, app.DefaultMaxUSD),
		})
	})
}

// accept queues a job for the chapter in the URL and tells where to follow it.
func (a *api) accept(w http.ResponseWriter, r *http.Request, queue func(ctx context.Context, project, chapter string) (domain.Job, error)) error {
	job, err := queue(r.Context(), r.PathValue("projectId"), r.PathValue("chapterId"))
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/api/v1/jobs/"+job.ID)
	return reply(w, http.StatusAccepted, job)
}

func (a *api) getJob(w http.ResponseWriter, r *http.Request) error {
	job, err := a.svc.Job(r.Context(), r.PathValue("jobId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, job)
}

func (a *api) listProjectJobs(w http.ResponseWriter, r *http.Request) error {
	jobs, err := a.svc.ProjectJobs(r.Context(), r.PathValue("projectId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (a *api) listChapterJobs(w http.ResponseWriter, r *http.Request) error {
	jobs, err := a.svc.ChapterJobs(r.Context(), r.PathValue("projectId"), r.PathValue("chapterId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (a *api) listPanels(w http.ResponseWriter, r *http.Request) error {
	panels, err := a.svc.ChapterPanels(r.Context(), r.PathValue("projectId"), r.PathValue("chapterId"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, panels)
}

type pageLink struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

func (a *api) listPages(w http.ResponseWriter, r *http.Request) error {
	project, chapter := r.PathValue("projectId"), r.PathValue("chapterId")
	numbers, err := a.svc.PageNumbers(r.Context(), project, chapter)
	if err != nil {
		return err
	}
	pages := make([]pageLink, len(numbers))
	for i, n := range numbers {
		// The ids are valid by now: no character of theirs needs escaping.
		pages[i] = pageLink{n, fmt.Sprintf("/api/v1/projects/%s/chapters/%s/pages/%d", project, chapter, n)}
	}
	return reply(w, http.StatusOK, map[string]any{"pages": pages})
}

func (a *api) getPage(w http.ResponseWriter, r *http.Request) error {
	page, err := pageNumber(r.PathValue("page"))
	if err != nil {
		return err
	}
	data, err := a.svc.Page(r.Context(), r.PathValue("projectId"), r.PathValue("chapterId"), page)
	if err != nil {
		return err
	}
	sendFile(w, r, "image/png", data)
	return nil
}

// pageNumber reads 7, or page-007 as the page is named in the archive.
func pageNumber(s string) (int, error) {
	digits := strings.TrimPrefix(s, "page-")
	n, err := strconv.Atoi(digits)
	if err != nil || n < 1 || strings.ContainsAny(digits, "+-") {
		return 0, httpError(codeBadRequest, "the page must be a number from 1, or a name like page-001")
	}
	return n, nil
}

func (a *api) getCBZ(w http.ResponseWriter, r *http.Request) error {
	project, chapter := r.PathValue("projectId"), r.PathValue("chapterId")
	data, err := a.svc.CBZ(r.Context(), project, chapter)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.cbz"`, project, chapter))
	sendFile(w, r, "application/vnd.comicbook+zip", data)
	return nil
}

// sendFile answers with a file that a job may replace: the client asks every
// time, and gets the bytes only if they are new.
func sendFile(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	h := sha256.Sum256(data)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+hex.EncodeToString(h[:16])+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}
