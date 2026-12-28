package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/domain"
)

type mangaSummary struct {
	SpentUSD      float64  `json:"spent_usd"`
	CacheHits     int      `json:"cache_hits"`
	Steps         int      `json:"steps"`
	Illustrations int      `json:"illustrations"`
	Pages         []string `json:"pages"`
	CBZ           string   `json:"cbz"`
	Sheet         string   `json:"sheet"`
}

func runManga(t *testing.T, args ...string) mangaSummary {
	t.Helper()
	var out bytes.Buffer
	if err := dispatch(context.Background(), append([]string{"manga", "-rights", "own"}, args...), &out); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var s mangaSummary
	if err := dec.Decode(&s); err != nil || dec.More() {
		t.Fatalf("stdout is not one JSON document: %v", err)
	}
	return s
}

func write(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMangaFromText(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out, "-reading-dir", "rtl")
	if len(s.Pages) != 1 || filepath.Base(s.Pages[0]) != "page-001.png" || s.SpentUSD <= 0 {
		t.Fatalf("summary %+v", s)
	}
	if _, err := png.Decode(strings.NewReader(read(t, s.Pages[0]))); err != nil {
		t.Errorf("page: %v", err)
	}
	cbz := read(t, s.CBZ)
	zr, err := zip.NewReader(strings.NewReader(cbz), int64(len(cbz)))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "page-001.png" {
		t.Errorf("cbz: %v", err)
	}
	if layout := read(t, strings.TrimSuffix(s.Pages[0], ".png")+".balloons_layout.json"); !json.Valid([]byte(layout)) {
		t.Errorf("balloons layout %q", layout)
	}
	html := read(t, s.Sheet)
	for _, want := range []string{
		"справа налево", "Ты &lt;опять&gt; опоздала", "<b>Аки</b>", "<b>рассказчик</b>", `id="demo-ch001-p001-1"`, "Страница 1",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the sheet has no %q", want)
		}
	}
	links := assetLink.FindAllStringSubmatch(html, -1)
	if len(links) != 2+1+4 { // character sheets, the page, its panels
		t.Errorf("%d links: %v", len(links), links)
	}
	for _, l := range links {
		if _, err := os.Stat(filepath.Join(filepath.Dir(s.Sheet), filepath.FromSlash(l[1]))); err != nil {
			t.Errorf("broken link: %v", err)
		}
	}

	// A page of a longer earlier version goes away, other files stay.
	pages := filepath.Dir(s.Pages[0])
	stale, kept := write(t, filepath.Join(pages, "page-002.png"), nil), write(t, filepath.Join(pages, "notes.txt"), nil)
	again := runManga(t, "-in", in, "-out", out, "-reading-dir", "rtl")
	if again.SpentUSD != 0 || again.CacheHits != again.Steps || read(t, again.CBZ) != cbz {
		t.Errorf("rerun: %+v", again)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale page: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Error(err)
	}
}

func TestMangaFromDocx(t *testing.T) {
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

	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "book.DOCX"), doc.Bytes()), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out)
	if html := read(t, s.Sheet); s.Illustrations != 1 || !strings.Contains(html, "референс: Рен") || !strings.Contains(html, "assets/illustration/") {
		t.Errorf("the illustration did not become a reference: %+v", s)
	}
	s = runManga(t, "-in", in, "-out", out, "-illustrations=false")
	if html := read(t, s.Sheet); s.Illustrations != 0 || strings.Contains(html, "assets/illustration/") {
		t.Errorf("-illustrations=false still uses it: %+v", s)
	}
}

func TestMangaRefusesBadArguments(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	dir := t.TempDir()
	txt := write(t, filepath.Join(dir, "a.txt"), []byte(demoText))
	bad := write(t, filepath.Join(dir, "a.docx"), []byte("not a zip"))
	out := filepath.Join(dir, "out")
	workflows := filepath.Join(dir, "workflows") // without panel_dual.json
	if err := os.Mkdir(workflows, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"charsheet.json", "keyframe.json", "keyframe_ref.json"} {
		write(t, filepath.Join(workflows, name), []byte(read(t, filepath.Join("../../internal/adapters/comfyui/workflows", name))))
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no input", nil, "-in is required"},
		{"missing input", []string{"-in", filepath.Join(dir, "none.txt")}, "read input"},
		{"broken docx", []string{"-in", bad, "-rights", "own"}, "not a .docx document"},
		{"no rights", []string{"-in", txt, "-out", out}, domain.ErrRightsRequired.Error()},
		{"direction", []string{"-in", txt, "-out", out, "-rights", "own", "-reading-dir", "up"}, "reading direction"},
		{"style", []string{"-in", txt, "-out", out, "-rights", "own", "-manga-style", "oil"}, "manga style"},
		{"image generator", []string{"-in", txt, "-out", out, "-rights", "own", "-image", "x"}, "unknown generator"},
		{"extra argument", []string{"-in", txt, "x"}, "unexpected argument"},
		{"short direction", []string{"-in", txt, "-out", out, "-rights", "own", "-reading", "up"}, "reading direction"},
		{"directions disagree", []string{"-in", txt, "-reading", "rtl", "-reading-dir", "ltr"}, "-reading rtl contradicts -reading-dir ltr"},
		{"storyboarder", []string{"-in", txt, "-storyboarder", "gpt"}, `unknown -storyboarder "gpt"`},
		{"storyboarder without a key", []string{"-in", txt, "-storyboarder", "anthropic"}, "-storyboarder anthropic needs the ANTHROPIC_API_KEY"},
		{"composer", []string{"-in", txt, "-composer", "latex"}, `unknown -composer "latex"`},
		{"composer is not installed", []string{"-in", txt, "-composer", "rm2v-manga", "-manga-bin", filepath.Join(dir, "none")}, "-manga-bin"},
		{"layout", []string{"-in", txt, "-layout", "spiral"}, `unknown -layout "spiral"`},
		{"webtoon with the fake composer", []string{"-in", txt, "-layout", "webtoon"}, "-layout webtoon needs -composer rm2v-manga"},
		{"page style", []string{"-in", txt, "-page-style", "sepia"}, `unknown -page-style "sepia"`},
		{"empty page style", []string{"-in", txt, "-page-style", ""}, `unknown -page-style ""`},
		{"page style with the fake composer", []string{"-in", txt, "-page-style", "none"}, "-page-style needs -composer rm2v-manga"},
		{"manga-bin with the fake composer", []string{"-in", txt, "-manga-bin", "rm2v-manga"}, "-manga-bin needs -composer rm2v-manga"},
		{"dual panels with the fake images", []string{"-in", txt, "-comfyui-dual"}, "-comfyui-dual needs -image comfyui"},
		{"dual panels without their workflow", []string{"-in", txt, "-out", out, "-rights", "own", "-image", "comfyui",
			"-comfyui-checkpoint", "c", "-comfyui-workflows", workflows, "-comfyui-dual"}, "need panel_dual.json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := manga(context.Background(), tc.args, &stdout)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want an error with %q, got %v", tc.want, err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout: %q", stdout.String())
			}
		})
	}
	if _, err := os.Stat(filepath.Join(out, "projects")); err == nil {
		t.Error("a refused run left project files")
	}
}

func TestReadingFlags(t *testing.T) {
	tests := []struct {
		args []string
		want domain.ReadingDir // empty means an error
	}{
		{nil, domain.ReadLTR},
		{[]string{"-reading-dir", "rtl"}, domain.ReadRTL},
		{[]string{"-reading", "rtl"}, domain.ReadRTL},
		{[]string{"-reading", "rtl", "-reading-dir", "rtl"}, domain.ReadRTL},
		{[]string{"-reading", "ltr", "-reading-dir", "rtl"}, ""},
		{[]string{"-reading", "rtl", "-reading-dir", "ltr"}, ""},
	}
	for _, tc := range tests {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f readingFlags
		f.register(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		if got, err := f.value(fs); got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%q: got %q, %v, want %q", tc.args, got, err, tc.want)
		}
	}
}

// The settings must reach the composer's name: it is part of the page's cache
// key. The test binary stands in for rm2v-manga: like the tool, it answers the
// trial --help with exit code 0.
func TestComposerFlags(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		args []string
		kind domain.MangaStyle
		want string // start of the name
	}{
		{nil, domain.StyleBWManga, fake.Composer{}.Name()},
		{[]string{"-layout", "grid"}, domain.StyleBWManga, fake.Composer{}.Name()},
		{[]string{"-composer", "rm2v-manga"}, domain.StyleBWManga, "rm2v-manga/v2/grid/bw_screentone/"},
		{[]string{"-composer", "rm2v-manga"}, domain.StyleColorWebtoon, "rm2v-manga/v2/grid/color/"},
		{[]string{"-composer", "rm2v-manga", "-page-style", "none"}, domain.StyleBWManga, "rm2v-manga/v2/grid/none/"},
		{[]string{"-composer", "rm2v-manga", "-layout", "webtoon", "-page-style", "bw_screentone"}, domain.StyleColorWebtoon, "rm2v-manga/v2/webtoon/bw_screentone/"},
	}
	for _, tc := range tests {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var f composerFlags
		f.register(fs)
		if slices.Contains(tc.args, "rm2v-manga") {
			tc.args = append([]string{"-manga-bin", self}, tc.args...)
		}
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		c, err := f.build(context.Background(), fs, tc.kind, nil)
		if err != nil || !strings.HasPrefix(c.Name(), tc.want) {
			t.Errorf("%q: got %v, %v, want %s", tc.args, c, err, tc.want)
		}
	}
}

// The runs stop at the missing -rights, before any call to the API.
func TestDefaultLimitWarning(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	txt := write(t, filepath.Join(dir, "a.txt"), []byte(demoText))
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"paid storyboard, default limit", []string{"-storyboarder", "anthropic"}, true},
		{"limit is given", []string{"-storyboarder", "anthropic", "-max-usd", "5"}, false},
		{"the default is given explicitly", []string{"-storyboarder", "anthropic", "-max-usd", "1"}, false},
		{"fake storyboard", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stderr := captureStderr(t, func() {
				err := manga(context.Background(), append([]string{"-in", txt, "-out", filepath.Join(dir, "out")}, tc.args...), io.Discard)
				if !errors.Is(err, domain.ErrRightsRequired) {
					t.Errorf("want ErrRightsRequired, got %v", err)
				}
			})
			if got := strings.Contains(stderr, "-max-usd is not set, the limit is $1.00"); got != tc.want {
				t.Errorf("warned: %v, want %v; stderr:\n%s", got, tc.want, stderr)
			}
		})
	}
}

func TestNewStoryboarder(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-test-not-a-real-key")
	s, err := newStoryboarder("fake", anthropic.DefaultModel, nil)
	if _, ok := s.(fake.Storyboarder); !ok || err != nil {
		t.Errorf("a key in the environment must not switch Claude on: %T, %v", s, err)
	}
	s, err = newStoryboarder("anthropic", "claude-sonnet-5-5", nil)
	if err != nil || !strings.HasPrefix(s.Name(), "anthropic/claude-sonnet-5-5/") {
		t.Errorf("got %T, %v", s, err)
	}
	if _, err = newStoryboarder("anthropic", "claude-unknown-9", nil); !errors.Is(err, anthropic.ErrUnknownModel) {
		t.Errorf("want ErrUnknownModel, got %v", err)
	}
}
