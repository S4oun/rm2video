package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
)

const demoText = `Утро было тихим.
Когда Аки вышла из дома, её уже ждал Рен.
— Ты <опять> опоздала, Аки, — сказал Рен.
Они пошли к школе, и Рен молчал всю дорогу.`

const lineShot = "demo-ch001-sc1-sh3"

// fakeChapter renders the demo text with fakes only, so no ffmpeg is needed.
func fakeChapter(t *testing.T) (*app.Pipeline, *fsstore.Store, chapterRef) {
	t.Helper()
	c := chapterRef{out: t.TempDir(), project: "demo", chapter: 1}
	store, err := fsstore.New(c.out)
	if err != nil {
		t.Fatal(err)
	}
	p := &app.Pipeline{
		Analyzer: fake.Analyzer{}, Writer: fake.Screenwriter{}, Images: fake.Images{},
		Video: app.NewVideoRouter(fake.Video{}), Speech: fake.Speech{}, Assembler: fake.Assembler{},
		Store: store, Repo: store, Runs: store, Clock: &fake.Clock{Step: time.Second}, MaxUSD: 10,
	}
	proj := domain.Project{
		ID: "demo", Title: "Demo", Source: domain.SourceRanobe, Mode: domain.ModeDramatization,
		Rights: domain.RightsOwn, Aspect: domain.AspectHorizontal,
		Chapters: []domain.Chapter{{ID: "demo-ch001", Index: 1, Text: demoText}},
	}
	if _, err := p.RunChapter(context.Background(), proj, 1); err != nil {
		t.Fatal(err)
	}
	return p, store, c
}

var assetLink = regexp.MustCompile(`(?:src|href)="([^"]+)"`)

func TestReviewSheetRejectRegen(t *testing.T) {
	ctx := context.Background()
	p, store, c := fakeChapter(t)
	args := func(name string, rest ...string) []string {
		return append([]string{"review", name, "-out", c.out, "-project", c.project}, rest...)
	}

	var out bytes.Buffer
	if err := dispatch(ctx, args("sheet"), &out); err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSpace(out.String())
	sheet := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	html := sheet()
	for _, want := range []string{
		`id="demo-ch001-sc1-sh1"`, `id="demo-ch001-sc1-sh4"`, "keyframed", "animated", "дубль 0", "aspect-ratio: 16 / 9",
		"Ты &lt;опять&gt; опоздала", "<b>Аки:</b>", " " + lineShot + "</code>",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the sheet has no %q", want)
		}
	}
	links := assetLink.FindAllStringSubmatch(html, -1)
	if len(links) != 6 { // 4 pictures, 1 line, 1 clip
		t.Errorf("%d asset links, want 6: %v", len(links), links)
	}
	for _, l := range links {
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), filepath.FromSlash(l[1]))); err != nil {
			t.Errorf("broken link: %v", err)
		}
	}

	out.Reset()
	if err := dispatch(ctx, args("reject", lineShot), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "rm2v review regen") {
		t.Errorf("reject does not say what to run next: %q", out.String())
	}
	if html = sheet(); strings.Count(html, `class="rejected"`) != 1 {
		t.Error("reject did not refresh the sheet")
	}

	// regen is called below its flags: those would need a real ffmpeg.
	out.Reset()
	if err := regen(ctx, p, store, c, &out); err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Retaken   []string `json:"retaken"`
		SpentUSD  float64  `json:"spent_usd"`
		Video     string   `json:"video"`
		Subtitles string   `json:"subtitles"`
	}
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Retaken) != 1 || summary.Retaken[0] != lineShot || summary.SpentUSD <= 0 {
		t.Errorf("summary %+v", summary)
	}
	for _, f := range []string{summary.Video, summary.Subtitles} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("chapter not written again: %v", err)
		}
	}
	if html = sheet(); strings.Contains(html, `class="rejected"`) || !strings.Contains(html, "дубль 1") {
		t.Error("the sheet does not show the new take")
	}

	out.Reset()
	if err := regen(ctx, p, store, c, &out); err != nil || !strings.Contains(out.String(), "no rejected shots") {
		t.Errorf("nothing to regenerate: %q, %v", out.String(), err)
	}
}

// The new takes are saved before the mp4 and srt are written, so a failed
// write (a player holds the file on Windows) must say how to get the files,
// and that way must work without paying again.
func TestRegenExplainsFailedWrite(t *testing.T) {
	const hint = "run the chapter again"
	for _, ext := range []string{".mp4", ".srt"} {
		t.Run(ext, func(t *testing.T) {
			ctx := context.Background()
			p, store, c := fakeChapter(t)
			if err := p.RejectShots(ctx, c.project, c.chapter, lineShot); err != nil {
				t.Fatal(err)
			}
			// A directory in place of the file refuses the rename on every OS.
			blocked := filepath.Join(c.out, c.project+ext)
			if err := os.Mkdir(blocked, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := regen(ctx, p, store, c, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), hint) {
				t.Errorf("want an error that says %q, got %v", hint, err)
			}
			var out bytes.Buffer
			if err := regen(ctx, p, store, c, &out); err != nil || !strings.Contains(out.String(), hint) {
				t.Errorf("second regen does not say %q: %q, %v", hint, out.String(), err)
			}

			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			proj, err := store.LoadProject(ctx, c.project)
			if err != nil {
				t.Fatal(err)
			}
			proj.Bible = domain.StoryBible{} // the CLI never brings one
			res, err := p.RunChapter(ctx, proj, c.chapter)
			if err != nil {
				t.Fatal(err)
			}
			if spent := res.Ledger.Total(); spent != 0 {
				t.Errorf("the advised run spent $%v", spent)
			}
			if take := res.Scenes[0].Shots[2].Take; take != 1 {
				t.Errorf("the advised run cut take %d, want the new take 1", take)
			}
			if _, _, err := writeChapter(ctx, store, c.out, res); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestChapterSummaryTellsContinuedRun(t *testing.T) {
	for _, continued := range []bool{false, true} {
		s := chapterSummary(app.Result{}, 1, 1, "v.mp4", "v.srt", "anthropic", continued)
		if s["continued"] != continued || s["llm"] != "anthropic" {
			t.Errorf("continued=%v: summary %v", continued, s)
		}
	}
}

func TestReviewRefusesBadArguments(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "typo")
	dir := t.TempDir()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no command", nil, "needs a command"},
		{"unknown command", []string{"approve"}, "unknown review command"},
		{"no project", []string{"sheet", "-out", dir}, "-project is required"},
		{"missing store", []string{"sheet", "-out", missing, "-project", "demo"}, "open store"},
		{"never rendered", []string{"sheet", "-out", dir, "-project", "demo"}, "not found"},
		{"nothing to reject", []string{"reject", "-out", dir, "-project", "demo"}, "name the shots"},
		{"extra argument", []string{"sheet", "-out", dir, "-project", "demo", "x"}, "unexpected argument"},
		{"project outside the store", []string{"sheet", "-out", dir, "-project", "../x"}, "invalid project id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := review(context.Background(), tc.args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want an error with %q, got %v", tc.want, err)
			}
		})
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("a mistyped -out was created")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"out/глава-1": "out/глава-1", "my book": "'my book'", `C:\out`: `'C:\out'`, "a;b": "'a;b'", "": "''", "it's": `'it'\''s'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}
