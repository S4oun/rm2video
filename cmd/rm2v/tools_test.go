package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/claudecli"
	"rm2video/internal/domain"
)

// TestMain lets the test binary play the programs behind -claude-bin and
// -refcrop-bin.
func TestMain(m *testing.M) {
	if mode := os.Getenv("RM2V_FAKE_TOOLS"); mode != "" && len(os.Args) > 1 {
		if err := playTool(mode, os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const (
	fakeCast = `{"characters":[{"id":"char-1","name":"Аки","fixed_traits":{"hair":"black hair"}},` +
		`{"id":"char-2","name":"Рен","fixed_traits":{"hair":"silver hair"}}]}`
	fakeLayout = `{"chapter_id":"x","pages":[{"page_number":1,"layout_template":"1-splash","reading_dir":"ltr","style":"bw_manga","panels":[` +
		`{"panel_id":"p1","page_number":1,"layout_template":"1-splash","aspect_slot":"hero","shot_type":"MS","characters":[{"id":"char-2","slot":"left"}],` +
		`"action":"a boy waits at the gate","balloons":[{"type":"speech","speaker_id":"char-2","text":"Ты опоздала","order":1}],"sfx":[],"continuity_anchor":"morning"}]}]}`
)

func playTool(mode string, args []string) error {
	switch {
	case slices.Equal(args, []string{"auth", "status"}):
		method := "claude.ai"
		if mode == "api_key" {
			method = mode
		}
		fmt.Printf(`{"loggedIn":true,"authMethod":%q,"apiProvider":"firstParty"}`, method)
		return nil
	case args[0] == "--print" && mode == "hang":
		time.Sleep(time.Minute)
		return errors.New("nobody stopped it")
	case args[0] == "--print":
		in, err := io.ReadAll(os.Stdin)
		if err != nil || !strings.Contains(string(in), "<chapter>") {
			return fmt.Errorf("no chapter on stdin: %w", err)
		}
		answer := fakeCast
		if strings.Contains(args[slices.Index(args, "--json-schema")+1], `"title":"MangaChapter"`) {
			answer = fakeLayout
		}
		fmt.Println(`{"type":"result","subtype":"success","structured_output":` + answer + `}`)
		return nil
	case args[0] == "--help":
		if mode == "broken" {
			return errors.New("no Pillow")
		}
		return nil
	case mode == "crop fails":
		return errors.New("error: unreadable")
	}
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewGray(image.Rect(0, 0, 3, 3))); err != nil {
		return err
	}
	out := args[slices.Index(args, "--out")+1]
	return errors.Join(os.MkdirAll(out, 0o700), os.WriteFile(filepath.Join(out, "a.png"), pic.Bytes(), 0o600),
		os.WriteFile(filepath.Join(out, "manifest.json"), []byte(`{"sources":[{"crops":[{"file":"a.png","method":"face"}]}]}`), 0o600))
}

// playedTools makes the test binary a tool and returns its path.
func playedTools(t *testing.T, mode string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RM2V_FAKE_TOOLS", mode)
	return self
}

// illustratedDocx has a picture of Рен before the first heading.
func illustratedDocx(t *testing.T) []byte {
	t.Helper()
	var pic, doc bytes.Buffer
	if err := png.Encode(&pic, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	const ns = `xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" ` +
		`xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"`
	var body strings.Builder
	for _, line := range strings.Split("Рен.\n<pic>\nГлава 1\nКогда Аки вышла, её уже ждал Рен.\nОна ждала, и Рен молчал.\nУтро было тихим, и Аки молчала.", "\n") {
		if line == "<pic>" {
			body.WriteString(`<w:p><w:r><w:drawing><a:blip r:embed="rId1"/></w:drawing></w:r></w:p>`)
			continue
		}
		body.WriteString(`<w:p><w:r><w:t>` + line + `</w:t></w:r></w:p>`)
	}
	zw := zip.NewWriter(&doc)
	for name, data := range map[string]string{
		"word/document.xml": `<w:document ` + ns + `><w:body>` + body.String() + `</w:body></w:document>`,
		"word/_rels/document.xml.rels": `<Relationships><Relationship Id="rId1" Target="media/a.png" ` +
			`Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image"/></Relationships>`,
		"word/media/a.png": pic.String(),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return doc.Bytes()
}

func TestMangaWithClaudeCLI(t *testing.T) {
	self := playedTools(t, "ok")
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	args := []string{"-in", in, "-out", out, "-storyboarder", "claude-cli", "-claude-bin", self, "-log-level", "debug"}
	var s mangaSummary
	stderr := captureStderr(t, func() { s = runManga(t, args...) })
	// Only the fake pictures have a price, so the default limit is enough.
	if len(s.Pages) != 1 || !strings.Contains(read(t, s.Sheet), "a boy waits at the gate") {
		t.Errorf("summary %+v", s)
	}
	if strings.Contains(stderr, "-max-usd is not set") || !strings.Contains(stderr, "provider=claude-cli/default/medium/") || !strings.Contains(stderr, "estimate_usd=0 ") && !strings.Contains(stderr, "estimate_usd=0\n") {
		t.Errorf("stderr:\n%s", stderr)
	}
	for _, text := range []string{"опоздала", "waits at the gate", dir} {
		if strings.Contains(stderr, text) {
			t.Errorf("the log has %q:\n%s", text, stderr)
		}
	}
	captureStderr(t, func() { s = runManga(t, args...) })
	if s.SpentUSD != 0 || s.CacheHits != s.Steps {
		t.Errorf("rerun %+v", s)
	}
	// The flags of the run may be repeated for one panel: claude is not started.
	t.Setenv("RM2V_FAKE_TOOLS", "api_key")
	if err := dispatch(context.Background(), []string{"manga", "regen", "-project", "demo", "-panel", "1", "-out", out,
		"-storyboarder", "claude-cli", "-claude-bin", self, "-refcrop-bin", "off"}, io.Discard); err != nil {
		t.Error(err)
	}
}

func TestBuildStoryboarderClaudeCLI(t *testing.T) {
	self := playedTools(t, "ok")
	tests := []struct {
		name, mode string
		args       []string
		want       string // start of the name, or a part of the error
		wantErr    bool
	}{
		{"default model", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", self}, "claude-cli/default/", false},
		{"given model", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", self, "-llm-model", "sonnet"}, "claude-cli/sonnet/", false},
		{"billed per call", "api_key", []string{"-storyboarder", "claude-cli", "-claude-bin", self}, claudecli.ErrNoSubscription.Error(), true},
		{"not installed", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", filepath.Join(t.TempDir(), "none")}, "see -claude-bin", true},
		{"bin without the CLI", "ok", []string{"-claude-bin", self}, "-claude-bin needs -storyboarder claude-cli", true},
		{"timeout", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", self, "-claude-timeout", "45m"}, "claude-cli/default/", false},
		{"zero timeout", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", self, "-claude-timeout", "0s"}, "-claude-timeout 0s: want more than 0", true},
		{"negative timeout", "ok", []string{"-storyboarder", "claude-cli", "-claude-bin", self, "-claude-timeout", "-1m"}, "-claude-timeout -1m0s: want more than 0", true},
		{"timeout without the CLI", "ok", []string{"-claude-timeout", "20m"}, "-claude-timeout needs -storyboarder claude-cli", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RM2V_FAKE_TOOLS", tc.mode)
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			var f mangaFlags
			f.registerProviders(fs)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			s, err := f.buildStoryboarder(context.Background(), fs, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), tc.want) || err == nil && !strings.HasPrefix(s.Name(), tc.want) {
				t.Errorf("got %v, %v", s, err)
			}
		})
	}
}

// The flag reaches the program: claude hangs, and the run ends all the same.
func TestClaudeTimeoutFlag(t *testing.T) {
	self := playedTools(t, "hang")
	dir := t.TempDir()
	in := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText))
	var err error
	captureStderr(t, func() {
		err = manga(context.Background(), []string{"-in", in, "-rights", "own", "-out", filepath.Join(dir, "out"),
			"-storyboarder", "claude-cli", "-claude-bin", self, "-claude-timeout", "300ms"}, io.Discard)
	})
	if !errors.Is(err, claudecli.ErrProvider) || !strings.Contains(err.Error(), "no answer in 300ms") {
		t.Errorf("got %v", err)
	}
}

func TestMangaPortraits(t *testing.T) {
	self := playedTools(t, "ok")
	dir := t.TempDir()
	in := write(t, filepath.Join(dir, "book.docx"), illustratedDocx(t))
	// The default tool, found on PATH: a copy, because the name matters.
	onPath := filepath.Join(dir, "bin")
	if err := os.Mkdir(onPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(onPath, "rm2v-refcrop"+filepath.Ext(self)), []byte(read(t, self)), 0o700); err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(self) == ".test" { // no extension outside Windows
		if err := os.Rename(filepath.Join(onPath, "rm2v-refcrop.test"), filepath.Join(onPath, "rm2v-refcrop")); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name, mode, path string
		args             []string
		portrait         bool
		stderr           string
	}{
		{"named", "ok", "", []string{"-refcrop-bin", self}, true, ""},
		{"found on PATH", "ok", onPath, nil, true, ""},
		{"not installed", "ok", t.TempDir(), nil, false, ""},
		{"installed but broken", "broken", onPath, nil, false, "the installed rm2v-refcrop does not work"},
		{"off", "ok", onPath, []string{"-refcrop-bin", "off"}, false, ""},
		{"fails on the picture", "crop fails", "", []string{"-refcrop-bin", self}, false, "failed on 1 illustrations"},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RM2V_FAKE_TOOLS", tc.mode)
			if tc.path != "" {
				t.Setenv("PATH", tc.path)
			}
			out := filepath.Join(dir, fmt.Sprint("out", i))
			var s mangaSummary
			stderr := captureStderr(t, func() { s = runManga(t, append([]string{"-in", in, "-out", out}, tc.args...)...) })
			html := read(t, s.Sheet)
			if !strings.Contains(html, "референс: Рен") || strings.Contains(html, "assets/refcrop/") != tc.portrait ||
				strings.Contains(html, "вырезан портрет") != tc.portrait || strings.Contains(html, "assets/illustration/") == tc.portrait || (s.Portraits == 1) != tc.portrait {
				t.Errorf("portrait: want %v, summary %+v", tc.portrait, s)
			}
			if tc.stderr == "" && stderr != "" || !strings.Contains(stderr, tc.stderr) {
				t.Errorf("stderr %q, want %q", stderr, tc.stderr)
			}
		})
	}
	err := manga(context.Background(), []string{"-in", in, "-rights", "own", "-out", filepath.Join(dir, "x"), "-refcrop-bin", filepath.Join(dir, "none")}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "-refcrop-bin") {
		t.Errorf("a missing tool that was asked for: %v", err)
	}
}

// The summary and the review sheet of a rerun with -bible show the portrait as
// those of the first run do, even if the tool is off by then.
func TestMangaPortraitsWithABible(t *testing.T) {
	self := playedTools(t, "ok")
	for name, bin := range map[string]string{"on": self, "off": "off"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			in := write(t, filepath.Join(dir, "book.docx"), illustratedDocx(t))
			args := []string{"-in", in, "-out", filepath.Join(dir, "out"), "-bible", filepath.Join(dir, "bible.json"), "-refcrop-bin"}
			for i, bin := range []string{self, bin, bin} {
				var s mangaSummary
				stderr := captureStderr(t, func() { s = runManga(t, append(slices.Clone(args), bin)...) })
				html := read(t, s.Sheet)
				if s.Portraits != 1 || !strings.Contains(html, "референс: Рен (вырезан портрет)") || strings.Contains(html, "ни к кому не привязана") {
					t.Errorf("run %d: the portrait has no illustration, summary %+v, stderr %q", i+1, s, stderr)
				}
				if i > 0 && s.SpentUSD != 0 {
					t.Errorf("run %d cost $%v", i+1, s.SpentUSD)
				}
			}
		})
	}
}

// Both tools reach the jobs of the service, and the portrait its bible.
func TestServeWithTools(t *testing.T) {
	self := playedTools(t, "ok")
	url, _ := startServe(t, "-out", filepath.Join(t.TempDir(), "out"), "-storyboarder", "claude-cli", "-claude-bin", self, "-refcrop-bin", self)
	send := func(method, path, contentType string, body []byte, v any) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, url+"/api/v1"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		if closeErr := res.Body.Close(); err != nil || closeErr != nil || res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s, %v, %v", method, path, res.StatusCode, raw, err, closeErr)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	var (
		created any
		job     domain.Job
		bible   domain.CharacterBible
	)
	send(http.MethodPost, "/projects", "application/json", []byte(`{"id":"demo","title":"Книга","rights":"own"}`), &created)
	send(http.MethodPost, "/projects/demo/chapters?filename=book.docx", "application/octet-stream", illustratedDocx(t), &created)
	generate := func(body string) {
		t.Helper()
		job = domain.Job{}
		send(http.MethodPost, "/projects/demo/chapters/ch001/generate", "application/json", []byte(body), &job)
		for deadline := time.Now().Add(time.Minute); !job.Status.Final() && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			send(http.MethodGet, "/jobs/"+job.ID, "", nil, &job)
		}
		if job.Status != domain.JobSucceeded {
			t.Fatalf("job %+v, %+v", job, job.Error)
		}
	}
	// The bible of the project does not hold on to the whole picture a failure
	// of the tool left in it.
	t.Setenv("RM2V_FAKE_TOOLS", "crop fails")
	generate(`{}`)
	send(http.MethodGet, "/projects/demo/bible", "", nil, &bible)
	ren, _ := bible.Character("char-2")
	if len(ren.ReferenceImages) != 1 || !strings.HasPrefix(ren.ReferenceImages[0].Key, "illustration/") {
		t.Errorf("after the failure: bible %+v", bible)
	}
	t.Setenv("RM2V_FAKE_TOOLS", "ok")
	generate(`{}`)
	if job.SpentUSD == 0 {
		t.Error("the panels are not redrawn with the portrait")
	}
	generate(`{}`)
	if job.SpentUSD != 0 {
		t.Errorf("the rerun cost $%v", job.SpentUSD)
	}
	bible = domain.CharacterBible{}
	send(http.MethodGet, "/projects/demo/bible", "", nil, &bible)
	ren, _ = bible.Character("char-2")
	if ren.FixedTraits.Hair != "silver hair" || len(ren.ReferenceImages) != 1 || !strings.HasPrefix(ren.ReferenceImages[0].Key, "refcrop/") {
		t.Errorf("bible %+v", bible)
	}
	// The fake is there too, and claude is not asked: it would fail now.
	var panels domain.ChapterPanels
	send(http.MethodGet, "/projects/demo/chapters/ch001/panels", "", nil, &panels)
	if panels.Pages[0].Panels[0].Action != "a boy waits at the gate" {
		t.Errorf("the default is not claude: %+v", panels)
	}
	t.Setenv("RM2V_FAKE_TOOLS", "broken")
	generate(`{"storyboarder":"fake","illustrations":false}`)
	send(http.MethodGet, "/projects/demo/chapters/ch001/panels", "", nil, &panels)
	if panels.Pages[0].Panels[0].Action == "a boy waits at the gate" {
		t.Error("the fake was not used")
	}
	http.DefaultClient.CloseIdleConnections()
}
