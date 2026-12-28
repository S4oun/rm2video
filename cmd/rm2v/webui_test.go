package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"rm2video/internal/app"
	"rm2video/internal/domain"
)

func wantWebHeaders(t *testing.T, name string, w *httptest.ResponseRecorder) {
	t.Helper()
	for header, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; " +
			"connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
	} {
		if got := w.Header().Values(header); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %s is %q", name, header, got)
		}
	}
}

func TestWebUIFiles(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	for _, tc := range []struct{ target, file, contentType, cache string }{
		{"/", "index.html", "text/html; charset=utf-8", "no-store"},
		{"/assets/styles.css", "styles.css", "text/css; charset=utf-8", "no-cache"},
		{"/assets/app.js", "app.js", "application/javascript; charset=utf-8", "no-cache"},
	} {
		want, err := webFiles.ReadFile("web/" + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			name := method + " " + tc.target
			w := a.do(method, tc.target, nil)
			body := string(want)
			if method == http.MethodHead {
				body = ""
			}
			if w.Code != http.StatusOK || w.Body.String() != body || w.Header().Get("Content-Type") != tc.contentType ||
				w.Header().Get("Cache-Control") != tc.cache {
				t.Errorf("%s: %d, %d bytes, %v", name, w.Code, w.Body.Len(), w.Header())
			}
			wantWebHeaders(t, name, w)
		}
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			w := a.do(method, tc.target, nil)
			wantError(t, method+" "+tc.target, w, http.StatusMethodNotAllowed, codeMethod)
			wantWebHeaders(t, method+" "+tc.target, w)
			if got := w.Header().Get("Allow"); got != "GET, HEAD" {
				t.Errorf("%s %s: Allow %q", method, tc.target, got)
			}
		}
	}
	first := a.get("/assets/app.js")
	if again := a.do(http.MethodGet, "/assets/app.js", nil, "If-None-Match", first.Header().Get("ETag")); again.Code != http.StatusNotModified {
		t.Errorf("the same file again: %d", again.Code)
	}
}

func TestWebUIUnknownFiles(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	for _, target := range []string{
		"/assets/", "/assets", "/assets/none.js", "/assets/index.html", "/assets/APP.JS", "/assets/app.js/", "/assets/web/app.js",
		"/assets/../app.js", "/assets/../webui.go", "/assets/..%2fwebui.go", "/assets/%2e%2e/webui.go", "/assets/%2e%2e%2fwebui.go",
		`/assets/..%5cwebui.go`, "/assets//app.js", "/assets/app.js%00", "/assets/.",
		"/index.html", "/web/index.html", "/unknown", "/api/v1/unknown",
	} {
		w := a.get(target)
		wantError(t, target, w, http.StatusNotFound, app.CodeNotFound)
		wantWebHeaders(t, target, w)
	}
	for _, target := range []string{"/healthz", "/api/v1/projects", "/api/v1/config"} {
		w := a.get(target)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
		wantWebHeaders(t, target, w)
	}
}

func TestWebUIHost(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	for _, target := range []string{"/", "/assets/app.js", "/assets/styles.css", "/api/v1/projects"} {
		for host, status := range map[string]int{
			"evil.example:8080": http.StatusForbidden, "127.0.0.1.evil.example": http.StatusForbidden, "10.0.0.1:8080": http.StatusForbidden,
			"localhost:8080": http.StatusOK, "[::1]:8080": http.StatusOK,
		} {
			r := httptest.NewRequest(http.MethodGet, target, nil)
			r.Host = host
			w := httptest.NewRecorder()
			a.h.ServeHTTP(w, r)
			if status == http.StatusForbidden {
				wantError(t, host+target, w, status, codeForbidden)
			} else if w.Code != status {
				t.Errorf("%s%s: %d", host, target, w.Code)
			}
			wantWebHeaders(t, host+target, w)
		}
	}
	w := a.do(http.MethodPost, "/api/v1/projects", nil, "Origin", "http://evil.example")
	wantError(t, "another origin", w, http.StatusForbidden, codeForbidden)
	wantWebHeaders(t, "another origin", w)
}

// The policy of the page forbids inline code, and a text of a chapter must
// never be parsed as markup.
func TestWebUIHasNoUnsafeCode(t *testing.T) {
	forbidden := map[string][]*regexp.Regexp{
		"any file": {
			regexp.MustCompile(`(?i)innerHTML|outerHTML|insertAdjacentHTML|document\.write|createContextualFragment|DOMParser|srcdoc`),
			regexp.MustCompile(`\beval\s*\(|\bnew\s+Function\b|\bset(?:Timeout|Interval)\s*\(\s*['"` + "`" + `]`),
			regexp.MustCompile(`(?i)javascript:|https?://|@import`),
			regexp.MustCompile(`(?i)[\s"'.]on[a-z]+\s*=[^=>]`),
			regexp.MustCompile(`\r`),
		},
		".html": {
			regexp.MustCompile(`(?i)<style|\sstyle\s*=|<base|<iframe|<object|<embed`),
		},
		".js": {
			regexp.MustCompile(`setAttribute\(\s*['"](?:style|on)`),
		},
	}
	scripts := regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)
	var names []string
	err := fs.WalkDir(webFiles, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		names = append(names, path)
		data, err := webFiles.ReadFile(path)
		if err != nil {
			return err
		}
		for _, kind := range []string{"any file", filepath.Ext(path)} {
			for _, re := range forbidden[kind] {
				if found := re.Find(data); found != nil {
					t.Errorf("%s has %q", path, found)
				}
			}
		}
		for _, m := range scripts.FindAllSubmatch(data, -1) {
			if !strings.Contains(string(m[1]), ` src="/assets/`) || strings.TrimSpace(string(m[2])) != "" {
				t.Errorf("%s has an inline script %q", path, m[0])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web/app.js", "web/index.html", "web/styles.css"}; !slices.Equal(names, want) {
		t.Errorf("embedded %q", names)
	}
	index, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<link rel="stylesheet" href="/assets/styles.css">`, `<script defer src="/assets/app.js"></script>`} {
		if strings.Count(string(index), want) != 1 {
			t.Errorf("index.html has no %s", want)
		}
	}
	// Rights have no default (docs/adr/0007-project-rights.md).
	rights := regexp.MustCompile(`(?s)<select name="rights">\s*<option value="" selected>.*?</select>`).FindAllString(string(index), -1)
	if len(rights) != 2 || strings.Count(string(index), `name="rights"`) != 2 {
		t.Errorf("%d choices of rights begin with an empty one", len(rights))
	}
	for _, choice := range rights {
		if strings.Count(choice, "selected") != 1 {
			t.Errorf("rights are chosen in advance: %s", choice)
		}
	}
}

// The options come from the service: one written in the page could offer a
// storyboarder that is not there.
func TestWebUIStoryboarder(t *testing.T) {
	a := newTestAPI(t, t.TempDir())
	index, script := a.get("/").Body.String(), a.get("/assets/app.js").Body.String()
	_, form, _ := strings.Cut(index, `<form id="generate-form"`)
	form, _, _ = strings.Cut(form, "</form>")
	if !regexp.MustCompile(`<label>Раскадровщик\s*<select name="storyboarder" id="storyboarder-select" disabled></select>\s*</label>`).MatchString(form) {
		t.Errorf("the form has no empty choice of storyboarders:\n%s", form)
	}
	for _, want := range []string{
		"api('/config')", "document.createElement('option')", "option.textContent = ", "body.storyboarder = fields.storyboarder.value",
		"'claude-cli': 'Claude CLI ($0 по подписке)'", "anthropic: 'Anthropic API'", "fake: 'Заглушка (fake, тест)'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js has no %s", want)
		}
	}
}

func TestAPIPanels(t *testing.T) {
	out := t.TempDir()
	a := newTestAPI(t, out)
	project := a.project("demo")
	wantError(t, "unknown project", a.get("/api/v1/projects/none/chapters/ch001/panels"), http.StatusNotFound, app.CodeNotFound)
	wantError(t, "unknown chapter", a.get(project+"/chapters/ch001/panels"), http.StatusNotFound, app.CodeNotFound)
	wantError(t, "bad id", a.get(project+"/chapters/CH/panels"), http.StatusBadRequest, app.CodeInvalidRequest)
	chapter := a.upload(project, twoPages)
	wantError(t, "not drawn", a.get(chapter+"/panels"), http.StatusConflict, app.CodeNotDrawn)

	a.succeed(a.post(chapter+"/generate", `{"reading_dir":"rtl","manga_style":"color_webtoon"}`))
	panels := func() domain.ChapterPanels {
		t.Helper()
		w := a.get(chapter + "/panels")
		if strings.Contains(w.Body.String(), "null") || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("panels %v: %s", w.Header(), w.Body)
		}
		return decode[domain.ChapterPanels](t, w, http.StatusOK)
	}
	got := panels()
	if got.ChapterID != "ch001" || got.ReadingDir != domain.ReadRTL || got.MangaStyle != domain.StyleColorWebtoon || len(got.Pages) != 2 {
		t.Fatalf("chapter %+v", got)
	}
	number := 0
	for i, page := range got.Pages {
		if page.Number != i+1 || page.Layout != domain.LayoutStandard || len(page.Panels) != 4 {
			t.Errorf("page %+v", page)
		}
		for _, p := range page.Panels {
			number++
			if p.Number != number || p.ID == "" || p.Page != page.Number || p.Slot == "" || p.ShotType == "" || p.Action == "" {
				t.Errorf("panel %d: %+v", number, p)
			}
		}
	}
	first, third := got.Pages[0].Panels[0], got.Pages[0].Panels[2]
	if len(first.SFX) != 1 || first.SFX[0] != (domain.SFXInfo{Index: 1, Text: "шшш"}) || len(first.Characters) != 2 {
		t.Errorf("panel 1: %+v", first)
	}
	if len(third.Balloons) != 1 || third.Balloons[0].Index != 1 || third.Balloons[0].Kind != domain.BalloonSpeech ||
		third.Balloons[0].Speaker == "" || !strings.Contains(third.Balloons[0].Text, "Пора") {
		t.Errorf("panel 3: %+v", third)
	}

	// What it says is what the changes take.
	a.succeed(a.post(chapter+"/edit-balloon", `{"panel":3,"balloon":1,"text":"Секрет!"}`))
	a.succeed(a.post(chapter+"/edit-balloon", `{"panel":"`+first.ID+`","sfx":1,"text":"Грохот"}`))
	edited := panels().Pages[0].Panels
	if edited[2].Balloons[0].Text != "Секрет!" || edited[0].SFX[0].Text != "Грохот" || edited[2].ID != third.ID {
		t.Errorf("after the changes: %+v", edited)
	}

	// A damaged file is an error of the service, told without its text.
	saved := filepath.Join(out, "projects", "demo", "chapter-001.manga.json")
	raw, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(raw), `"Грохот"`, `" "`, 1)
	if broken == string(raw) {
		t.Fatal("the file has no edited text")
	}
	write(t, saved, []byte(broken))
	wantError(t, "damaged", a.get(chapter+"/panels"), http.StatusInternalServerError, app.CodeInternal)

	log := a.log.String()
	for _, text := range []string{"Секрет", "Грохот", "Пора", "молчал", "шшш"} {
		if strings.Contains(log, text) {
			t.Errorf("%q is in the log", text)
		}
	}
	if !strings.Contains(log, `route="GET /api/v1/projects/{projectId}/chapters/{chapterId}/panels"`) {
		t.Error("the request is not in the log")
	}
	a.wantNoPaths()
}

func TestAPICanonLog(t *testing.T) {
	out := t.TempDir()
	a := newTestAPI(t, out)
	type answer struct {
		CanonLog []domain.CanonEntry `json:"canon_log"`
	}
	wantError(t, "unknown project", a.get("/api/v1/projects/none/bible/log"), http.StatusNotFound, app.CodeNotFound)
	project := a.project("demo")
	if got := decode[answer](t, a.get(project+"/bible/log"), http.StatusOK); got.CanonLog == nil || len(got.CanonLog) != 0 {
		t.Errorf("log of nothing: %+v", got)
	}
	one := a.upload(project, "Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\nУтро было тихим, и Аки молчала.")
	two := a.upload(project, "Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи.")
	a.succeed(a.post(one+"/generate", ""))
	a.succeed(a.post(two+"/generate", ""))
	w := a.get(project + "/bible/log")
	got := decode[answer](t, w, http.StatusOK).CanonLog
	if len(got) != 2 || got[0].ProjectID != "demo" || got[0].ChapterIndex != 1 || len(got[0].Added) != 2 ||
		got[1].ChapterIndex != 2 || len(got[1].Added) != 1 {
		t.Errorf("log %+v", got)
	}
	if strings.Contains(w.Body.String(), "sha256") || strings.Contains(w.Body.String(), "start") {
		t.Errorf("the log says too much: %s", w.Body)
	}

	// A damaged file is an error of the service, told without its path and text.
	logs, err := filepath.Glob(filepath.Join(out, "bibles", "*.json"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs %q, %v", logs, err)
	}
	write(t, logs[0], []byte(`{"chapters":"Секрет"`))
	w = a.get(project + "/bible/log")
	wantError(t, "damaged", w, http.StatusInternalServerError, app.CodeInternal)
	for _, text := range []string{"Секрет", "bibles", filepath.Base(logs[0]), filepath.Base(out)} {
		if strings.Contains(w.Body.String(), text) {
			t.Errorf("the answer has %q: %s", text, w.Body)
		}
	}
	if strings.Contains(a.log.String(), "Секрет") {
		t.Error("the text of the file is in the log")
	}
	a.wantNoPaths()
}
