// Package mangapage implements ports.PageComposer by running rm2v-manga, the
// typesetter of workers/ml (rm2v_ml/manga_page.py), as a local process: one
// run per page. What it cannot do yet is listed in
// docs/adr/0020-story-to-manga.md.
package mangapage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"rm2video/internal/adapters/logkit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Layout is how rm2v-manga arranges the panels of a page.
type Layout string

const (
	LayoutGrid    Layout = "grid"
	LayoutWebtoon Layout = "webtoon" // one vertical strip of full-width panels
)

// Valid reports whether l is a known layout.
func (l Layout) Valid() bool { return l == LayoutGrid || l == LayoutWebtoon }

// ArtStyle is the filter rm2v-manga applies to the art, not to the text.
type ArtStyle string

const (
	StyleNone         ArtStyle = "none"
	StyleBWScreentone ArtStyle = "bw_screentone"
	StyleColor        ArtStyle = "color"
)

// Valid reports whether s is a known style.
func (s ArtStyle) Valid() bool {
	return s == StyleNone || s == StyleBWScreentone || s == StyleColor
}

const (
	// DefaultBin is the console script the workers/ml package installs.
	DefaultBin = "rm2v-manga"

	// recipe is part of the page cache key. Bump it when the page changes for
	// the same inputs: here or in manga_page.py.
	recipe = "rm2v-manga/v2"

	// module is what a Python interpreter runs.
	module = "rm2v_ml.manga_page"
	// probeTimeout bounds the trial run in New. The first import of Pillow
	// from a cold disk takes seconds.
	probeTimeout = 30 * time.Second

	// fontWarning starts the line manga_page.py prints before it falls back
	// to a font that may draw boxes instead of Cyrillic.
	fontWarning = "warning: no system font found"

	// Panels a page holds in rm2v-manga.
	maxGridPanels    = 4
	maxWebtoonPanels = 16

	// Page size in pixels, the defaults of rm2v-manga. Passed explicitly
	// because they are in the name. A webtoon page has no fixed height.
	pageWidth  = 1240
	pageHeight = 1754
)

// Config configures a Composer. Zero values take the defaults.
type Config struct {
	// Bin is the rm2v-manga executable, a name on PATH or a path; default
	// DefaultBin. A Python interpreter (python, python3, python3.12) or the
	// Windows launcher py runs the tool as python -m rm2v_ml.manga_page.
	Bin    string
	Layout Layout   // default LayoutGrid
	Style  ArtStyle // default StyleNone
	// Logger gets a record per run; nil means no logging. The text of the
	// balloons is never logged.
	Logger *slog.Logger
}

// Composer is an rm2v-manga-backed PageComposer.
type Composer struct {
	command []string // executable and the arguments before our own
	layout  Layout
	style   ArtStyle
	runner  runner
	log     *slog.Logger
}

var _ ports.PageComposer = (*Composer)(nil)

// New checks the configuration, finds the executable and tries it with
// --help, so a missing or broken one is an error before a run spends anything
// on the storyboard and the panels.
func New(ctx context.Context, cfg Config) (*Composer, error) {
	if cfg.Bin == "" {
		cfg.Bin = DefaultBin
	}
	path, err := exec.LookPath(cfg.Bin)
	if err != nil {
		return nil, fmt.Errorf("rm2v-manga: %q not found; install it with pip install -e workers/ml: %w", cfg.Bin, err)
	}
	cfg.Bin = path
	c, err := newComposer(cfg, execRunner{})
	if err != nil {
		return nil, err
	}
	if err := c.probe(ctx, probeTimeout); err != nil {
		return nil, err
	}
	return c, nil
}

// probe runs the tool with --help: it imports everything the tool needs and
// draws nothing. A Python interpreter may lack workers/ml, and a console
// script may outlive the environment it was installed in.
func (c *Composer) probe(parent context.Context, timeout time.Duration) error {
	command := strings.Join(c.command, " ")
	install := "pip install -e workers/ml"
	if len(c.command) > 1 {
		install = c.command[0] + " -m " + install
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	res, err := c.runner.run(ctx, c.command[0], append(slices.Clone(c.command[1:]), "--help"))
	switch {
	case parent.Err() != nil:
		return fmt.Errorf("rm2v-manga: check %s: %w", c.command[0], parent.Err())
	case ctx.Err() != nil:
		return fmt.Errorf("rm2v-manga: %s --help did not finish in %s: %w", command, timeout, ctx.Err())
	case err != nil:
		return fmt.Errorf("rm2v-manga: run %s: %w", c.command[0], err)
	case res.exitCode != 0:
		return fmt.Errorf("rm2v-manga: %s --help failed; install it with %s: exit code %d: %s",
			command, install, res.exitCode, cmp.Or(tail(res.stderr), "no error output"))
	}
	return nil
}

func newComposer(cfg Config, r runner) (*Composer, error) {
	c := &Composer{
		command: []string{cfg.Bin}, layout: cmp.Or(cfg.Layout, LayoutGrid), style: cmp.Or(cfg.Style, StyleNone),
		runner: r, log: logkit.OrDiscard(cfg.Logger),
	}
	if !c.layout.Valid() {
		return nil, fmt.Errorf("rm2v-manga: unknown layout %q (want %s or %s)", c.layout, LayoutGrid, LayoutWebtoon)
	}
	if !c.style.Valid() {
		return nil, fmt.Errorf("rm2v-manga: unknown page style %q (want %s, %s or %s)", c.style, StyleNone, StyleBWScreentone, StyleColor)
	}
	if isPython(cfg.Bin) {
		c.command = append(c.command, "-m", module)
	}
	return c, nil
}

// isPython tells an interpreter from the tool itself by its file name.
func isPython(bin string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(bin)), ".exe")
	return name == "py" || strings.HasPrefix(name, "python")
}

// Name identifies the recipe: the tool, its settings and the page size.
func (c *Composer) Name() string {
	return fmt.Sprintf("%s/%s/%s/%dx%d", recipe, c.layout, c.style, pageWidth, pageHeight)
}

// EstimateCompose is exact: a local process sends no bill.
func (c *Composer) EstimateCompose(context.Context, ports.ComposeRequest) (float64, error) {
	return 0, nil
}

// The input of rm2v-manga, see manga_page.py. Lists are never null: it rejects
// that in narration and dialogue. An unknown field in a narration or sfx item
// is rejected too.
type (
	spec struct {
		Pages []pageSpec `json:"pages"`
	}
	pageSpec struct {
		ReadingDirection domain.ReadingDir `json:"reading_direction"`
		Layout           Layout            `json:"layout"`
		Style            ArtStyle          `json:"style"`
		Panels           []panelSpec       `json:"panels"`
	}
	panelSpec struct {
		Image     string          `json:"image"`
		Narration []narrationSpec `json:"narration"`
		Dialogue  []dialogueSpec  `json:"dialogue"`
		SFX       []sfxSpec       `json:"sfx"`
	}
	narrationSpec struct {
		Text string `json:"text"`
	}
	dialogueSpec struct {
		Speaker string           `json:"speaker"`
		Text    string           `json:"text"`
		Side    domain.PanelSlot `json:"side,omitempty"` // left or right; empty lets the tool choose
	}
	// sfxSpec has the fields of domain.SFX. Style has no effect in the tool yet.
	sfxSpec struct {
		Text   string `json:"text"`
		Style  string `json:"style"`
		Anchor string `json:"anchor"` // the name of a corner pins the sound; with any other text the tool picks the place
	}
)

// balloonsLayout is the document stored next to the page. rm2v-manga does not
// report where it put the text, so this says what it was given instead.
type balloonsLayout struct {
	Tool                 string   `json:"tool"`
	CoordinatesAvailable bool     `json:"coordinates_available"` // always false
	Note                 string   `json:"note"`
	PageNumber           int      `json:"page_number"`
	PanelIDs             []string `json:"panel_ids"` // in the order of page.panels
	Page                 pageSpec `json:"page"`      // exactly as given to the tool
}

const layoutNote = "rm2v-manga does not report coordinates; page is the specification it was given, in the order it was given"

// Compose typesets one page.
func (c *Composer) Compose(ctx context.Context, req ports.ComposeRequest) (ports.ComposedPage, error) {
	out, err := c.compose(ctx, req)
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("rm2v-manga: page %d: %w", req.Page.PageNumber, err)
	}
	return out, nil
}

func (c *Composer) compose(ctx context.Context, req ports.ComposeRequest) (ports.ComposedPage, error) {
	if err := ctx.Err(); err != nil {
		return ports.ComposedPage{}, err
	}
	page, err := c.pageSpec(req)
	if err != nil {
		return ports.ComposedPage{}, err
	}
	layout, err := describe(req.Page, page)
	if err != nil {
		return ports.ComposedPage{}, err
	}

	dir, err := os.MkdirTemp("", "rm2v-manga-")
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("temp dir: %w", err)
	}
	defer func() {
		// The page is already in memory, so a leftover does not fail it.
		if err := os.RemoveAll(dir); err != nil {
			c.log.LogAttrs(ctx, slog.LevelWarn, "temp dir not removed", slog.String("provider", c.Name()), slog.Any("error", err))
		}
	}()
	specPath, outDir := filepath.Join(dir, "page.json"), filepath.Join(dir, "out")
	raw, err := json.Marshal(spec{Pages: []pageSpec{page}})
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("encode spec: %w", err)
	}
	if err := os.WriteFile(specPath, raw, 0o600); err != nil {
		return ports.ComposedPage{}, fmt.Errorf("write spec: %w", err)
	}
	for i, p := range req.Panels {
		if err := os.WriteFile(filepath.Join(dir, page.Panels[i].Image), p.Data, 0o600); err != nil {
			return ports.ComposedPage{}, fmt.Errorf("write panel %s: %w", p.PanelID, err)
		}
	}

	if err := c.run(ctx, req.Page.PageNumber, page, specPath, outDir); err != nil {
		return ports.ComposedPage{}, err
	}
	data, err := os.ReadFile(filepath.Join(outDir, "page-01.png"))
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("read the finished page: %w", err)
	}
	// Decoded in full: a cut-off file has a good header.
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return ports.ComposedPage{}, fmt.Errorf("the finished page is not a readable PNG: %w", err)
	}
	return ports.ComposedPage{
		Generated:      ports.Generated{Data: data, ContentType: "image/png", Provider: c.Name()},
		BalloonsLayout: layout,
	}, nil
}

func (c *Composer) run(ctx context.Context, number int, page pageSpec, specPath, outDir string) error {
	args := append(slices.Clone(c.command[1:]),
		"--spec", specPath, "--out", outDir,
		"--width", strconv.Itoa(pageWidth), "--height", strconv.Itoa(pageHeight))
	start := time.Now()
	res, err := c.runner.run(ctx, c.command[0], args)
	c.log.LogAttrs(ctx, slog.LevelDebug, "rm2v-manga exited",
		slog.String("provider", c.Name()), slog.Duration("duration", time.Since(start)), slog.Int("exit_code", res.exitCode),
		slog.Int("page", number), slog.Int("panels", len(page.Panels)), slog.String("layout", string(page.Layout)))
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return fmt.Errorf("run %s: %w", c.command[0], err)
	case res.exitCode != 0:
		// The tool may quote a balloon it could not fit.
		code := fmt.Sprintf("exit code %d", res.exitCode)
		return ports.HideFromLog(errors.New(code+": "+cmp.Or(tail(res.stderr), "no error output")), code)
	}
	return c.checkWarnings(ctx, number, res.stderr)
}

// checkWarnings reads the error output of a successful run. A page set in the
// fallback font is an error, or the pipeline would cache it. Any other output
// is logged as a fact only: it may quote a balloon.
func (c *Composer) checkWarnings(ctx context.Context, number int, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return nil
	}
	for line := range strings.Lines(stderr) {
		if strings.HasPrefix(strings.TrimSpace(line), fontWarning) {
			return errors.New("no system font found, so Cyrillic may come out as boxes; " +
				"install a font such as DejaVu Sans, Liberation Sans or Noto Sans and run again")
		}
	}
	c.log.LogAttrs(ctx, slog.LevelWarn, "rm2v-manga succeeded with warnings, text not logged",
		slog.String("provider", c.Name()), slog.Int("page", number), slog.Int("stderr_bytes", len(stderr)))
	return nil
}

// pageSpec translates a page into the input of rm2v-manga.
//
// The grid of rm2v-manga holds up to 4 panels, while templates 5-dialogue and
// 6-dense hold 5 and 6. Such a page is laid out as a webtoon strip even if
// the grid was asked for: by now its panels are drawn, and failing would
// waste them. It depends on the page alone, so the name still tells the
// recipe.
func (c *Composer) pageSpec(req ports.ComposeRequest) (pageSpec, error) {
	n := len(req.Page.Panels)
	if len(req.Panels) != n {
		return pageSpec{}, fmt.Errorf("%d pictures for %d panels", len(req.Panels), n)
	}
	if n < 1 || n > maxWebtoonPanels {
		return pageSpec{}, fmt.Errorf("%d panels, a page holds 1 to %d", n, maxWebtoonPanels)
	}
	if !req.Page.ReadingDir.Valid() {
		return pageSpec{}, fmt.Errorf("unknown reading direction %q", req.Page.ReadingDir)
	}
	page := pageSpec{ReadingDirection: req.Page.ReadingDir, Layout: c.layout, Style: c.style}
	if n > maxGridPanels {
		page.Layout = LayoutWebtoon
	}
	for i, panel := range req.Page.Panels {
		if req.Panels[i].PanelID != panel.PanelID {
			return pageSpec{}, fmt.Errorf("picture %d is of panel %q, want %q", i+1, req.Panels[i].PanelID, panel.PanelID)
		}
		page.Panels = append(page.Panels, panelOf(panel, fmt.Sprintf("panel-%02d.png", i+1)))
	}
	return page, nil
}

// panelOf splits the balloons into what rm2v-manga knows: captions and
// speech bubbles. Thoughts, shouts and whispers become plain bubbles. Sound
// effects go as they are.
func panelOf(panel domain.MangaPanel, image string) panelSpec {
	out := panelSpec{Image: image, Narration: []narrationSpec{}, Dialogue: []dialogueSpec{}, SFX: []sfxSpec{}}
	balloons := slices.SortedStableFunc(slices.Values(panel.Balloons), func(a, b domain.Balloon) int { return cmp.Compare(a.Order, b.Order) })
	for _, b := range balloons {
		if b.Type == domain.BalloonNarration {
			out.Narration = append(out.Narration, narrationSpec{Text: b.Text})
			continue
		}
		out.Dialogue = append(out.Dialogue, dialogueSpec{Speaker: b.SpeakerID, Text: b.Text, Side: sideOf(panel, b.SpeakerID)})
	}
	for _, s := range panel.SFX {
		out.SFX = append(out.SFX, sfxSpec(s))
	}
	return out
}

// sideOf is the side of the panel the speaker stands on. It is empty for one
// in the center or out of the panel: the tool then picks the side.
func sideOf(panel domain.MangaPanel, speakerID string) domain.PanelSlot {
	for _, c := range panel.Characters {
		if c.ID == speakerID && (c.Slot == domain.PanelLeft || c.Slot == domain.PanelRight) {
			return c.Slot
		}
	}
	return ""
}

func describe(page domain.MangaPage, given pageSpec) (json.RawMessage, error) {
	doc := balloonsLayout{Tool: recipe, Note: layoutNote, PageNumber: page.PageNumber, Page: given}
	for _, panel := range page.Panels {
		doc.PanelIDs = append(doc.PanelIDs, panel.PanelID)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode balloons layout: %w", err)
	}
	return raw, nil
}

// tail is the end of the tool's error output: a Python traceback has the
// reason in its last line.
func tail(s string) string {
	const most = 1000
	s = strings.TrimSpace(s)
	if len(s) > most {
		s = s[len(s)-most:]
	}
	return strings.ToValidUTF8(s, "")
}
