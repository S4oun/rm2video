package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rm2video/internal/domain"
)

func parseBible(t *testing.T, path string) domain.CharacterBible {
	t.Helper()
	b, err := domain.ParseCharacterBible([]byte(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMangaBible(t *testing.T) {
	dir := t.TempDir()
	out, bible := filepath.Join(dir, "out"), filepath.Join(dir, "new", "bible.json")
	// Every chapter is a file, hence a project, of its own.
	one := write(t, filepath.Join(dir, "one.txt"), []byte("Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\nУтро было тихим, и Аки молчала."))
	two := write(t, filepath.Join(dir, "two.txt"), []byte("Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи."))
	runManga(t, "-in", one, "-out", out, "-bible", bible)
	first := parseBible(t, bible)
	if len(first.Characters) != 2 || len(first.Characters[0].ReferenceImages) != 1 {
		t.Fatalf("new bible %+v", first)
	}
	if raw := read(t, bible); !strings.HasSuffix(raw, "}\n") || !strings.Contains(raw, "\n  \"characters\": [\n") {
		t.Errorf("not indented or no line end: %q", raw)
	}

	// The author corrects the canon by hand; the next chapter keeps to it.
	first.Characters[0].FixedTraits.Hair, first.Characters[0].ArcState = "white hair", "bandaged arm"
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	write(t, bible, raw)
	s := runManga(t, "-in", two, "-out", out, "-bible", bible)
	second := parseBible(t, bible)
	if len(second.Characters) != 3 || second.Characters[2].Name != "Юна" {
		t.Fatalf("bible after chapter two %+v", second)
	}
	for i, was := range first.Characters {
		now := second.Characters[i]
		if now.ID != was.ID || now.Name != was.Name || now.FixedTraits.Hair != was.FixedTraits.Hair || now.ArcState != was.ArcState ||
			now.ReferenceImages[0] != was.ReferenceImages[0] {
			t.Errorf("%s changed:\n%+v\n%+v", was.Name, was, now)
		}
	}
	if !strings.Contains(read(t, s.Sheet), "white hair") {
		t.Error("the chapter was not drawn from the bible")
	}

	// A run that fails leaves the file alone.
	before := read(t, bible)
	var stdout bytes.Buffer
	err = dispatch(context.Background(), []string{"manga", "-rights", "own", "-in", one, "-out", filepath.Join(dir, "other"),
		"-bible", bible, "-max-usd", "0.0001"}, &stdout)
	if err == nil || read(t, bible) != before {
		t.Errorf("failed run: %v, bible changed: %v", err, read(t, bible) != before)
	}
}

func TestMangaRefusesABadBible(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "a.txt"), []byte(demoText)), filepath.Join(dir, "out")
	for name, data := range map[string]string{
		"broken":        `{"characters":[`,
		"unknown field": `{"characters":[],"extra":1}`,
		"invalid":       `{"characters":[{"id":"","name":"Аки","fixed_traits":{}}]}`,
	} {
		path := write(t, filepath.Join(dir, "bible.json"), []byte(data))
		var stdout bytes.Buffer
		err := manga(context.Background(), []string{"-in", in, "-out", out, "-rights", "own", "-bible", path}, &stdout)
		if err == nil || !strings.Contains(err.Error(), "-bible "+path) {
			t.Errorf("%s: %v", name, err)
		}
		if read(t, path) != data {
			t.Errorf("%s: the file was changed", name)
		}
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a refused run left files")
	}
}

func TestMangaFromEpub(t *testing.T) {
	var pic, book bytes.Buffer
	if err := png.Encode(&pic, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(&book)
	for name, data := range map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="b/book.opf"/></rootfiles></container>`,
		"b/book.opf": `<package><manifest><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/>` +
			`<item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest>` +
			`<spine><itemref idref="a"/><itemref idref="c"/></spine></package>`,
		"b/a.xhtml": `<html><body><p>Рен.</p><img src="i/a.png"/></body></html>`,
		"b/c.xhtml": `<html><body><p>Когда Аки вышла, её уже ждал Рен.</p><p>Она ждала, и Рен молчал.</p><p>Утро было тихим, и Аки молчала.</p></body></html>`,
		"b/i/a.png": pic.String(),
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
	in := write(t, filepath.Join(dir, "book.epub"), book.Bytes())
	s := runManga(t, "-in", in, "-out", filepath.Join(dir, "out"), "-chapter", "2", "-refcrop-bin", "off")
	if html := read(t, s.Sheet); s.Illustrations != 1 || !strings.Contains(html, "референс: Рен") || !strings.Contains(html, "Аки вышла") {
		t.Errorf("summary %+v", s)
	}
	// The commands that have no document still list its pictures.
	if err := dispatch(context.Background(), []string{"manga", "regen", "-project", "book", "-chapter", "2", "-panel", "1",
		"-out", filepath.Join(dir, "out")}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if html := read(t, s.Sheet); !strings.Contains(html, "Иллюстрации из документа") || !strings.Contains(html, "референс: Рен") {
		t.Error("regen lost the illustrations of the sheet")
	}
}

// cbzPages unpacks an archive of pages, checking every one of them.
func cbzPages(t *testing.T, path string) []string {
	t.Helper()
	raw := read(t, path)
	zr, err := zip.NewReader(strings.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r) // checks the CRC
		if err != nil {
			t.Fatal(err)
		}
		if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
		out = append(out, string(data))
	}
	return out
}

func TestMangaRegenAndEditBalloon(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(strings.Repeat("Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\n— Пора, Аки, — сказал Рен.\nУтро было тихим, и Аки молчала.\n", 2))), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out, "-reading", "rtl", "-style", "bold")
	pages := cbzPages(t, s.CBZ)
	if len(pages) != 2 {
		t.Fatalf("%d pages", len(pages))
	}
	change := func(args ...string) (sum struct {
		mangaSummary
		Panel string `json:"panel"`
		Page  int    `json:"page"`
		Take  int    `json:"take"`
	}) {
		t.Helper()
		var stdout bytes.Buffer
		args = append([]string{"manga", args[0], "-project", "demo", "-out", out, "-style", "bold"}, args[1:]...)
		if err := dispatch(context.Background(), args, &stdout); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}

	r := change("regen", "-panel", "6")
	if r.Panel != "demo-ch001-p002-2" || r.Page != 2 || r.Take != 1 || r.Steps-r.CacheHits != 2 || r.CBZ != s.CBZ {
		t.Errorf("regen: %+v", r)
	}
	redrawn := cbzPages(t, s.CBZ)
	if redrawn[0] != pages[0] || redrawn[1] == pages[1] || read(t, s.Pages[1]) != redrawn[1] {
		t.Error("regen must change page 2 and nothing else")
	}

	// The storyboarder flags of the original run need no key here.
	t.Setenv("ANTHROPIC_API_KEY", "")
	e := change("edit-balloon", "-panel", "demo-ch001-p002-3", "-balloon", "1", "-text", "Идём <скорее>", "-storyboarder", "anthropic", "-reading", "rtl")
	if e.Page != 2 || e.SpentUSD != 0 || e.Steps-e.CacheHits != 1 {
		t.Errorf("edit-balloon: %+v", e)
	}
	if html := read(t, s.Sheet); !strings.Contains(html, "Идём &lt;скорее&gt;") || !strings.Contains(html, "справа налево") {
		t.Error("the sheet does not show the new text")
	}
	if layout := read(t, strings.TrimSuffix(s.Pages[1], ".png")+".balloons_layout.json"); !strings.Contains(layout, "Идём") {
		t.Errorf("balloons layout %s", layout)
	}
	if edited := cbzPages(t, s.CBZ); edited[0] != pages[0] {
		t.Error("edit-balloon changed page 1")
	}
	change("edit-balloon", "-panel", "1", "-sfx", "1", "-text", "БАМ")
	if !strings.Contains(read(t, s.Sheet), "SFX: БАМ") {
		t.Error("the sheet does not show the new sound effect")
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no project", []string{"regen", "-panel", "1"}, "-project is required"},
		{"no panel", []string{"regen", "-project", "demo"}, "-panel is required"},
		{"negative seed", []string{"regen", "-project", "demo", "-panel", "1", "-seed", "-1"}, "-seed -1"},
		{"unknown panel", []string{"regen", "-project", "demo", "-panel", "x"}, `no panel "x"`},
		{"unknown project", []string{"regen", "-project", "none", "-panel", "1"}, "no saved manga of chapter 1"},
		{"unknown chapter", []string{"edit-balloon", "-project", "demo", "-chapter", "3", "-panel", "1", "-sfx", "1", "-text", "x"}, "no saved manga of chapter 3"},
		{"another direction", []string{"regen", "-project", "demo", "-panel", "1", "-reading", "ltr"}, "reads rtl, not ltr"},
		{"another manga style", []string{"regen", "-project", "demo", "-panel", "1", "-manga-style", "color_webtoon"}, "drawn as bw_manga"},
		{"forgotten style", []string{"regen", "-project", "demo", "-panel", "1"}, "made with other settings"},
		{"extra argument", []string{"regen", "-project", "demo", "-panel", "1", "x"}, "unexpected argument"},
		{"storyboarder", []string{"regen", "-project", "demo", "-panel", "1", "-storyboarder", "gpt"}, "unknown -storyboarder"},
		{"image generator", []string{"regen", "-project", "demo", "-panel", "1", "-image", "x"}, "unknown generator"},
		{"no target", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-text", "x"}, "exactly one of -balloon and -sfx"},
		{"two targets", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-balloon", "1", "-sfx", "1", "-text", "x"}, "exactly one of"},
		{"balloon zero", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-balloon", "0", "-text", "x"}, "counted from 1"},
		{"unknown balloon", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-balloon", "5", "-text", "x"}, "no balloon 5"},
		{"no text", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-balloon", "1"}, "-text is required"},
		{"empty text", []string{"edit-balloon", "-project", "demo", "-panel", "1", "-balloon", "1", "-text", " "}, "is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := manga(context.Background(), append(tc.args[:1:1], append([]string{"-out", out}, tc.args[1:]...)...), &stdout)
			if err == nil || !strings.Contains(err.Error(), tc.want) || stdout.Len() != 0 {
				t.Errorf("want an error with %q, got %v", tc.want, err)
			}
		})
	}
}
