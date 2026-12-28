package mangapage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// fakeRunner stands in for rm2v-manga: it records what it was given and
// writes page as the result.
type fakeRunner struct {
	t     *testing.T
	page  []byte // written as page-01.png unless nil
	res   result
	err   error
	onRun func()

	calls int
	bin   string
	args  []string
	dir   string // the temporary directory of the run
	spec  string
	files map[string][]byte // the pictures next to the spec
}

func (r *fakeRunner) run(_ context.Context, bin string, args []string) (result, error) {
	r.calls++
	r.bin, r.args = bin, args
	specPath, outDir := argAfter(r.t, args, "--spec"), argAfter(r.t, args, "--out")
	r.dir = filepath.Dir(specPath)
	raw, err := os.ReadFile(specPath)
	if err != nil {
		r.t.Fatal(err)
	}
	r.spec = string(raw)
	r.files = map[string][]byte{}
	paths, _ := filepath.Glob(filepath.Join(r.dir, "*.png"))
	for _, p := range paths {
		if r.files[filepath.Base(p)], err = os.ReadFile(p); err != nil {
			r.t.Fatal(err)
		}
	}
	if r.page != nil {
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "page-01.png"), r.page, 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	if r.onRun != nil {
		r.onRun()
	}
	return r.res, r.err
}

func argAfter(t *testing.T, args []string, flag string) string {
	t.Helper()
	i := slices.Index(args, flag)
	if i < 0 || i+1 == len(args) {
		t.Fatalf("no %s in %q", flag, args)
	}
	return args[i+1]
}

func pagePNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 40, 60))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func composer(t *testing.T, cfg Config, r *fakeRunner) *Composer {
	t.Helper()
	r.t = t
	if cfg.Bin == "" {
		cfg.Bin = DefaultBin
	}
	c, err := newComposer(cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// request is a page of n panels; the first has the given balloons.
func request(n int, dir domain.ReadingDir, balloons ...domain.Balloon) ports.ComposeRequest {
	req := ports.ComposeRequest{Page: domain.MangaPage{PageNumber: 7, ReadingDir: dir}}
	for i := range n {
		id := string(rune('a' + i))
		req.Page.Panels = append(req.Page.Panels, domain.MangaPanel{PanelID: id})
		req.Panels = append(req.Panels, ports.PanelImage{PanelID: id, Data: []byte("picture " + id)})
	}
	if n > 0 {
		req.Page.Panels[0].Balloons = balloons
		req.Page.Panels[0].Characters = []domain.PanelCharacter{
			{ID: "char-1", Slot: domain.PanelLeft}, {ID: "char-2", Slot: domain.PanelRight}, {ID: "char-3", Slot: domain.PanelCenter},
		}
	}
	return req
}

// withSFX gives the sound effects to the panel with the index.
func withSFX(req ports.ComposeRequest, panel int, sfx ...domain.SFX) ports.ComposeRequest {
	req.Page.Panels[panel].SFX = sfx
	return req
}

func TestSpec(t *testing.T) {
	empty := func(image string) string { return `{"image":"` + image + `","narration":[],"dialogue":[],"sfx":[]}` }
	tests := []struct {
		name string
		cfg  Config
		req  ports.ComposeRequest
		want string
	}{
		{
			name: "defaults, one silent panel",
			req:  request(1, domain.ReadLTR),
			want: `{"pages":[{"reading_direction":"ltr","layout":"grid","style":"none","panels":[` + empty("panel-01.png") + `]}]}`,
		},
		{
			name: "balloons in reading order, sides from the slots",
			req: request(1, domain.ReadLTR,
				domain.Balloon{Type: domain.BalloonShout, SpeakerID: "char-2", Text: "third", Order: 3},
				domain.Balloon{Type: domain.BalloonNarration, Text: "fourth", Order: 4},
				domain.Balloon{Type: domain.BalloonSpeech, SpeakerID: "char-1", Text: "first", Order: 1},
				domain.Balloon{Type: domain.BalloonNarration, SpeakerID: "char-1", Text: "second", Order: 2},
				domain.Balloon{Type: domain.BalloonThought, SpeakerID: "char-3", Text: "center", Order: 5},
				domain.Balloon{Type: domain.BalloonWhisper, SpeakerID: "char-9", Text: "away", Order: 6, Offscreen: true},
			),
			want: `{"pages":[{"reading_direction":"ltr","layout":"grid","style":"none","panels":[{"image":"panel-01.png",` +
				`"narration":[{"text":"second"},{"text":"fourth"}],` +
				`"dialogue":[{"speaker":"char-1","text":"first","side":"left"},{"speaker":"char-2","text":"third","side":"right"},` +
				`{"speaker":"char-3","text":"center"},{"speaker":"char-9","text":"away"}],"sfx":[]}]}]}`,
		},
		{
			name: "sound effects as they are, whatever the anchor",
			req: withSFX(request(2, domain.ReadLTR), 1,
				domain.SFX{Text: "БАМ!", Style: "impact", Anchor: "top-right"},
				domain.SFX{Text: "шшш", Style: "ambient", Anchor: "near the door"},
				domain.SFX{Text: "топ"}),
			want: `{"pages":[{"reading_direction":"ltr","layout":"grid","style":"none","panels":[` + empty("panel-01.png") +
				`,{"image":"panel-02.png","narration":[],"dialogue":[],"sfx":[{"text":"БАМ!","style":"impact","anchor":"top-right"},` +
				`{"text":"шшш","style":"ambient","anchor":"near the door"},{"text":"топ","style":"","anchor":""}]}]}]}`,
		},
		{
			name: "rtl, webtoon and style",
			cfg:  Config{Layout: LayoutWebtoon, Style: StyleBWScreentone},
			req:  request(2, domain.ReadRTL),
			want: `{"pages":[{"reading_direction":"rtl","layout":"webtoon","style":"bw_screentone","panels":[` + empty("panel-01.png") + `,` + empty("panel-02.png") + `]}]}`,
		},
		{
			name: "four panels fit the grid",
			cfg:  Config{Style: StyleColor},
			req:  request(4, domain.ReadLTR),
			want: `{"pages":[{"reading_direction":"ltr","layout":"grid","style":"color","panels":[` +
				strings.Join([]string{empty("panel-01.png"), empty("panel-02.png"), empty("panel-03.png"), empty("panel-04.png")}, ",") + `]}]}`,
		},
		{
			name: "five panels do not: the page becomes a strip",
			req:  request(5, domain.ReadLTR),
			want: `{"pages":[{"reading_direction":"ltr","layout":"webtoon","style":"none","panels":[` +
				strings.Join([]string{empty("panel-01.png"), empty("panel-02.png"), empty("panel-03.png"), empty("panel-04.png"), empty("panel-05.png")}, ",") + `]}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{page: pagePNG(t)}
			if _, err := composer(t, tc.cfg, r).Compose(context.Background(), tc.req); err != nil {
				t.Fatal(err)
			}
			if r.spec != tc.want {
				t.Errorf("spec\n%s\nwant\n%s", r.spec, tc.want)
			}
			if len(r.files) != len(tc.req.Panels) {
				t.Errorf("%d pictures written, want %d", len(r.files), len(tc.req.Panels))
			}
			if string(r.files["panel-01.png"]) != "picture a" {
				t.Errorf("first picture is %q", r.files["panel-01.png"])
			}
		})
	}
}

func TestComposeResult(t *testing.T) {
	r := &fakeRunner{page: pagePNG(t)}
	c := composer(t, Config{}, r)
	req := withSFX(request(2, domain.ReadLTR, domain.Balloon{Type: domain.BalloonSpeech, SpeakerID: "char-1", Text: "hello", Order: 1}),
		1, domain.SFX{Text: "bang", Anchor: "top-left"})
	out, err := c.Compose(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Data, r.page) || out.ContentType != "image/png" || out.Provider != c.Name() || out.CostUSD != 0 || out.Estimated {
		t.Errorf("unexpected result: %d bytes, %s, %s, $%v", len(out.Data), out.ContentType, out.Provider, out.CostUSD)
	}
	var doc struct {
		Coordinates *bool           `json:"coordinates_available"`
		PageNumber  int             `json:"page_number"`
		PanelIDs    []string        `json:"panel_ids"`
		Page        json.RawMessage `json:"page"`
	}
	if err := json.Unmarshal(out.BalloonsLayout, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Coordinates == nil || *doc.Coordinates || doc.PageNumber != 7 || !slices.Equal(doc.PanelIDs, []string{"a", "b"}) ||
		!strings.Contains(string(doc.Page), `"sfx":[{"text":"bang","style":"","anchor":"top-left"}]`) ||
		strings.Contains(string(out.BalloonsLayout), "sfx_not_drawn") {
		t.Errorf("balloons layout %s", out.BalloonsLayout)
	}
	if want := `{"pages":[` + string(doc.Page) + `]}`; r.spec != want {
		t.Errorf("the layout describes\n%s\nthe tool was given\n%s", want, r.spec)
	}
	if est, err := c.EstimateCompose(context.Background(), req); est != 0 || err != nil {
		t.Errorf("estimate %v, %v", est, err)
	}
}

func TestComposeErrors(t *testing.T) {
	good := pagePNG(t)
	mismatched, swapped, noDir := request(3, domain.ReadLTR), request(2, domain.ReadLTR), request(1, "")
	mismatched.Panels = mismatched.Panels[:2]
	slices.Reverse(swapped.Panels)
	tests := []struct {
		name   string
		req    ports.ComposeRequest
		runner fakeRunner
		want   string
		noRun  bool
	}{
		{name: "tool fails", runner: fakeRunner{res: result{exitCode: 1, stderr: "error: text does not fit\n"}}, want: "page 7: exit code 1: error: text does not fit"},
		{name: "tool fails silently", runner: fakeRunner{page: good, res: result{exitCode: 2}}, want: "exit code 2: no error output"},
		{name: "tool does not start", runner: fakeRunner{err: errors.New("access denied")}, want: "run rm2v-manga: access denied"},
		{name: "no page written", want: "read the finished page"},
		{name: "not a PNG", runner: fakeRunner{page: []byte("GIF89a")}, want: "not a readable PNG"},
		{name: "cut-off PNG", runner: fakeRunner{page: good[:len(good)-20]}, want: "not a readable PNG"},
		{name: "fewer pictures than panels", req: mismatched, want: "2 pictures for 3 panels", noRun: true},
		{name: "pictures in another order", req: swapped, want: `picture 1 is of panel "b", want "a"`, noRun: true},
		{name: "no panels", req: request(0, domain.ReadLTR), want: "0 panels", noRun: true},
		{name: "too many panels", req: request(17, domain.ReadLTR), want: "17 panels, a page holds 1 to 16", noRun: true},
		{name: "no reading direction", req: noDir, want: "unknown reading direction", noRun: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.req.Page.PageNumber == 0 {
				tc.req = request(1, domain.ReadLTR)
			}
			r := &tc.runner
			_, err := composer(t, Config{}, r).Compose(context.Background(), tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want an error with %q, got %v", tc.want, err)
			}
			if tc.noRun != (r.calls == 0) {
				t.Errorf("the tool ran %d times", r.calls)
			}
			if r.calls > 0 {
				assertRemoved(t, r.dir)
			}
		})
	}
}

func assertRemoved(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); dir == "" || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temporary directory %q is left behind: %v", dir, err)
	}
}

func TestTempDirIsRemovedAfterSuccess(t *testing.T) {
	r := &fakeRunner{page: pagePNG(t)}
	if _, err := composer(t, Config{}, r).Compose(context.Background(), request(1, domain.ReadLTR)); err != nil {
		t.Fatal(err)
	}
	assertRemoved(t, r.dir)
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &fakeRunner{res: result{exitCode: -1}, onRun: cancel}
	c := composer(t, Config{}, r)
	if _, err := c.Compose(ctx, request(1, domain.ReadLTR)); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled while running: %v", err)
	}
	assertRemoved(t, r.dir)
	if _, err := c.Compose(ctx, request(1, domain.ReadLTR)); !errors.Is(err, context.Canceled) || r.calls != 1 {
		t.Errorf("canceled before the start: %v, %d runs", err, r.calls)
	}
}

func TestCommand(t *testing.T) {
	tests := []struct {
		bin    string
		prefix []string
	}{
		{"rm2v-manga", nil},
		{filepath.Join("venv", "bin", "python3.12"), []string{"-m", "rm2v_ml.manga_page"}},
		{filepath.Join("venv", "Python.exe"), []string{"-m", "rm2v_ml.manga_page"}},
		{"py", []string{"-m", "rm2v_ml.manga_page"}},
		{filepath.Join("Launcher", "py.EXE"), []string{"-m", "rm2v_ml.manga_page"}},
		{"pyrm2v-manga", nil},
	}
	for _, tc := range tests {
		r := &fakeRunner{page: pagePNG(t)}
		if _, err := composer(t, Config{Bin: tc.bin}, r).Compose(context.Background(), request(1, domain.ReadLTR)); err != nil {
			t.Fatal(err)
		}
		if r.bin != tc.bin || !slices.Equal(r.args[:slices.Index(r.args, "--spec")], tc.prefix) {
			t.Errorf("%s: ran %s %q", tc.bin, r.bin, r.args)
		}
		if argAfter(t, r.args, "--width") != "1240" || argAfter(t, r.args, "--height") != "1754" {
			t.Errorf("page size in %q", r.args)
		}
	}
}

func TestNameFollowsTheSettings(t *testing.T) {
	seen := map[string]Config{}
	for _, layout := range []Layout{LayoutGrid, LayoutWebtoon} {
		for _, style := range []ArtStyle{StyleNone, StyleBWScreentone, StyleColor} {
			cfg := Config{Layout: layout, Style: style}
			name := composer(t, cfg, &fakeRunner{}).Name()
			if other, ok := seen[name]; ok {
				t.Errorf("%+v and %+v share the name %s", cfg, other, name)
			}
			seen[name] = cfg
		}
	}
	const want = "rm2v-manga/v2/grid/none/1240x1754"
	if name := composer(t, Config{Bin: "/opt/rm2v-manga"}, &fakeRunner{}).Name(); name != want {
		t.Errorf("name %s, want %s wherever the tool is installed", name, want)
	}
}

func TestNewValidates(t *testing.T) {
	self, err := os.Executable() // plays the tool, see TestMain
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		tool string // RM2V_FAKE_TOOL
		cfg  Config
		want string
	}{
		{"ok", "ok", Config{Bin: self}, ""},
		{"broken tool", "fail", Config{Bin: self}, "--help failed; install it with pip install -e workers/ml: exit code 3: error: utf-8 [--help]"},
		{"no executable", "ok", Config{Bin: filepath.Join(t.TempDir(), "none")}, "not found"},
		{"layout", "ok", Config{Bin: self, Layout: "spiral"}, `unknown layout "spiral"`},
		{"style", "ok", Config{Bin: self, Style: "sepia"}, `unknown page style "sepia"`},
	}
	for _, tc := range tests {
		t.Setenv("RM2V_FAKE_TOOL", tc.tool)
		_, err := New(context.Background(), tc.cfg)
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.name, tc.want, err)
		}
	}
}

// probeRunner answers the trial run and records its command.
type probeRunner struct {
	res  result
	err  error
	hang bool // until the context is done
	got  []string
}

func (r *probeRunner) run(ctx context.Context, bin string, args []string) (result, error) {
	r.got = append([]string{bin}, args...)
	if r.hang {
		<-ctx.Done()
		return result{exitCode: -1}, ctx.Err()
	}
	return r.res, r.err
}

func TestProbe(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	probed := []string{"python3", "-m", "rm2v_ml.manga_page", "--help"}
	tests := []struct {
		name   string
		ctx    context.Context
		bin    string
		runner probeRunner
		ran    []string
		want   string // empty means no error
		is     error
	}{
		{name: "module is installed", bin: "python3", ran: probed},
		{name: "console script works", bin: "rm2v-manga", ran: []string{"rm2v-manga", "--help"}},
		{name: "console script is broken", bin: "rm2v-manga", ran: []string{"rm2v-manga", "--help"},
			runner: probeRunner{res: result{exitCode: 1, stderr: "ModuleNotFoundError: No module named 'PIL'\n"}},
			want:   "rm2v-manga --help failed; install it with pip install -e workers/ml: exit code 1: ModuleNotFoundError"},
		{name: "module is missing", bin: "python3", ran: probed,
			runner: probeRunner{res: result{exitCode: 1, stderr: "python3: No module named 'rm2v_ml'\n"}},
			want:   "install it with python3 -m pip install -e workers/ml: exit code 1: python3: No module named 'rm2v_ml'"},
		{name: "does not start", bin: "python3", ran: probed, runner: probeRunner{err: errors.New("access denied")}, want: "run python3: access denied"},
		{name: "hangs", bin: "python3", ran: probed, runner: probeRunner{hang: true}, want: "did not finish in 20ms", is: context.DeadlineExceeded},
		{name: "canceled", ctx: canceled, bin: "python3", ran: probed, runner: probeRunner{hang: true}, want: "check python3", is: context.Canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			c, err := newComposer(Config{Bin: tc.bin}, &tc.runner)
			if err != nil {
				t.Fatal(err)
			}
			err = c.probe(ctx, 20*time.Millisecond)
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) || tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("want %q, got %v", tc.want, err)
			}
			if !slices.Equal(tc.runner.got, tc.ran) {
				t.Errorf("ran %q, want %q", tc.runner.got, tc.ran)
			}
		})
	}
}

// A page in the fallback font must not reach the cache; any other warning
// leaves the page usable and only its existence is logged.
func TestWarningsOfASuccessfulRun(t *testing.T) {
	const font = "warning: no system font found, Pillow's default may lack Cyrillic; use --font"
	const secret = "MARKER-line"
	tests := []struct {
		name, stderr string
		wantErr      bool
		warnings     int
	}{
		{name: "silent"},
		{name: "blank output", stderr: "\r\n"},
		{name: "no font", stderr: font + "\r\n", wantErr: true},
		{name: "no font among other warnings", stderr: "warning: " + secret + "\n" + font + "\n", wantErr: true},
		{name: "another warning", stderr: "warning: small text: " + secret + "\n", warnings: 1},
		{name: "a balloon quotes the warning", stderr: "warning: small text: " + font + secret + "\n", warnings: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			r := &fakeRunner{page: pagePNG(t), res: result{stderr: tc.stderr}}
			out, err := composer(t, Config{Logger: rec.Logger()}, r).Compose(context.Background(), request(1, domain.ReadLTR))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "install a font") || out.Data != nil {
					t.Errorf("want an error with a hint and no page, got %d bytes, %v", len(out.Data), err)
				}
			} else if err != nil || !bytes.Equal(out.Data, r.page) {
				t.Errorf("want the page, got %d bytes, %v", len(out.Data), err)
			}
			warnings := 0
			for _, got := range rec.Records("") {
				if got.Level == slog.LevelWarn {
					warnings++
				}
				if strings.Contains(got.String(), secret) {
					t.Errorf("the log carries the text: %v", got)
				}
			}
			if warnings != tc.warnings {
				t.Errorf("%d warnings logged, want %d", warnings, tc.warnings)
			}
		})
	}
}

// The adapter recognizes the warning by its text, so the two must agree.
func TestFontWarningIsTheWorkersText(t *testing.T) {
	src, err := os.ReadFile("../../../workers/ml/rm2v_ml/manga_page.py")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `"`+fontWarning) {
		t.Errorf("manga_page.py no longer prints %q: update fontWarning", fontWarning)
	}
}

// The tool may quote a balloon in its error: the user sees it, the log does not.
func TestLogsCarryNoText(t *testing.T) {
	const secret = "MARKER-line"
	var rec logtest.Recorder
	r := &fakeRunner{res: result{exitCode: 1, stderr: "error: cannot fit " + secret}}
	c := composer(t, Config{Logger: rec.Logger()}, r)
	_, err := c.Compose(context.Background(), request(5, domain.ReadLTR, domain.Balloon{Type: domain.BalloonSpeech, SpeakerID: "char-1", Text: secret, Order: 1}))
	if err == nil || !strings.Contains(err.Error(), secret) {
		t.Errorf("the user must see the reason, got %v", err)
	}
	if text := ports.LogError(err).Error(); strings.Contains(text, secret) || !strings.Contains(text, "page 7: exit code 1") {
		t.Errorf("logged error %q", text)
	}
	got := rec.Records("")
	if len(got) != 1 || got[0].Str("exit_code") != "1" || got[0].Str("layout") != "webtoon" || got[0].Str("provider") != c.Name() || !got[0].Has("duration") {
		t.Fatalf("records %v", got)
	}
	if strings.Contains(got[0].String(), secret) {
		t.Errorf("the log carries the text: %v", got[0])
	}
}
