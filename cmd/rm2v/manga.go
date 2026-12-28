package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/mangapage"
	"rm2video/internal/adapters/sysclock"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ingest"
	"rm2video/internal/ports"
)

const mangaUsage = `       rm2v manga -in <file.txt|file.docx|file.epub> -rights <basis> [flags]
             turn a chapter into manga pages: PNG, CBZ and a review sheet
       rm2v manga regen -project <id> -panel <id or number> [-seed <n>] [flags]
             redraw one panel of a saved chapter
       rm2v manga edit-balloon -project <id> -panel <id or number> (-balloon <order> | -sfx <n>) -text <text> [flags]
             change the lettering of one panel of a saved chapter
`

// mangaFlags are the settings the chapter run shares with the commands that
// change a saved chapter: together they decide the cache keys.
type mangaFlags struct {
	out                    string
	chapter                int
	dir                    readingFlags
	kind, style            string
	maxUSD                 float64
	images                 imageFlags
	storyboarder, llmModel string
	pages                  composerFlags
	logLevel               *string
}

func (f *mangaFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.out, "out", "out", "output directory for assets and project files")
	fs.IntVar(&f.chapter, "chapter", 1, "chapter index to draw")
	f.dir.register(fs)
	fs.StringVar(&f.kind, "manga-style", string(domain.StyleBWManga), "bw_manga | color_webtoon")
	fs.StringVar(&f.style, "style", "", "words added to the prompt of -manga-style; for the filter of the finished page see -page-style")
	fs.Float64Var(&f.maxUSD, "max-usd", 1, "spending limit for this run in USD; cache hits are free")
	f.images.register(fs)
	// Only here: a video keyframe must not start to need another custom node.
	fs.BoolVar(&f.images.comfy.DualPanel, "comfyui-dual", false,
		"draw a panel of two characters with the panel_dual workflow; needs the ComfyUI-ppm custom node")
	fs.StringVar(&f.storyboarder, "storyboarder", "fake", "who writes the character bible and the pages: fake | anthropic (key from $ANTHROPIC_API_KEY)")
	fs.StringVar(&f.llmModel, "llm-model", anthropic.DefaultModel, "Claude model for -storyboarder anthropic")
	f.pages.register(fs)
	f.logLevel = registerLogLevel(fs)
}

// pipeline wires everything but the storyboarder to store.
func (f *mangaFlags) pipeline(store *fsstore.Store, composer ports.PageComposer, log *slog.Logger) (*app.Pipeline, error) {
	images, err := f.images.build(log)
	if err != nil {
		return nil, err
	}
	return &app.Pipeline{
		Images:   images,
		Composer: composer,
		Store:    store,
		Repo:     store,
		Manga:    store,
		Runs:     store,
		Clock:    sysclock.Clock{},
		Style:    f.style,
		MaxUSD:   f.maxUSD,
		Logger:   log,
	}, nil
}

func (f *mangaFlags) checkDual() error {
	if f.images.comfy.DualPanel && f.images.provider == "fake" {
		return errors.New("-comfyui-dual needs -image comfyui")
	}
	return nil
}

// manga turns one chapter of a text into manga pages
// (docs/adr/0020-story-to-manga.md). The storyboard comes from -storyboarder,
// the pictures from -image and the pages from -composer; all are fakes unless
// chosen by flag. manga regen and manga edit-balloon change a saved chapter.
func manga(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "regen":
			return mangaRegen(ctx, args[1:], stdout)
		case "edit-balloon":
			return mangaEditBalloon(ctx, args[1:], stdout)
		}
	}
	fs := flag.NewFlagSet("rm2v manga", flag.ExitOnError)
	in := fs.String("in", "", "path to a .txt, .docx or .epub file")
	rights := fs.String("rights", "", "required: basis for adapting the source: own | licensed | public_domain")
	biblePath := fs.String("bible", "",
		"character bible file shared by chapters: the chapter extends it, a missing file is created; it replaces what earlier chapters saved")
	useIllustrations := fs.Bool("illustrations", true,
		"use pictures embedded in a .docx or .epub as references of the character named next to them")
	discardEdits := fs.Bool("discard-edits", false,
		"replace a saved chapter that was changed with manga regen or manga edit-balloon; without it such a chapter is refused")
	var mf mangaFlags
	mf.register(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	log, err := newLogger(*mf.logLevel, os.Stderr)
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *in == "" {
		return errors.New("-in is required")
	}
	readingDir, err := mf.dir.value(fs)
	if err != nil {
		return err
	}
	board, err := newStoryboarder(mf.storyboarder, mf.llmModel, log)
	if err != nil {
		return err
	}
	if err := mf.checkDual(); err != nil {
		return err
	}
	composer, err := mf.pages.build(ctx, fs, domain.MangaStyle(mf.kind), log)
	if err != nil {
		return err
	}
	bible, err := openBible(*biblePath, mf.out)
	if err != nil {
		return err
	}

	id := strings.TrimSuffix(filepath.Base(*in), filepath.Ext(*in))
	doc, err := readSource(*in, id)
	if err != nil {
		return err
	}
	if doc.SkippedImages > 0 {
		fmt.Fprintf(os.Stderr, "rm2v: %d embedded pictures skipped: not a readable PNG or JPEG, or too large\n", doc.SkippedImages)
	}
	if doc.DroppedAnchors > 0 {
		fmt.Fprintf(os.Stderr, "rm2v: %d more insertions of the same pictures ignored\n", doc.DroppedAnchors)
	}
	if err := checkDamage(doc, mf.chapter); err != nil {
		return fmt.Errorf("read %s: %w", *in, err)
	}
	if !*useIllustrations {
		doc.Illustrations = nil
	}
	proj := domain.Project{
		ID: id, Title: id, Source: domain.SourceRanobe, Rights: domain.RightsBasis(*rights), Chapters: doc.Chapters,
	}

	req := app.MangaRequest{
		Chapter: mf.chapter, ReadingDir: readingDir, Style: domain.MangaStyle(mf.kind),
		Illustrations: doc.Illustrations, DiscardEdits: *discardEdits,
	}
	if bible != nil {
		ch, err := proj.Chapter(mf.chapter)
		if err != nil {
			return fmt.Errorf("draw chapter %d: %w", mf.chapter, err)
		}
		if err := bible.begin(ch, id, board.Name()); err != nil {
			return err
		}
		bible.request(&req)
	}

	store, err := fsstore.New(mf.out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	p, err := mf.pipeline(store, composer, log)
	if err != nil {
		return err
	}
	p.Storyboarder = board
	if mf.storyboarder == "anthropic" && !isSet(fs, "max-usd") {
		fmt.Fprint(os.Stderr, defaultLimitWarning(mf.maxUSD))
	}
	res, err := p.RunManga(ctx, proj, req)
	if err != nil {
		explainStop(mf.out, id, app.Result{RunID: res.RunID, Ledger: res.Ledger}, mf.maxUSD, false, err)
		if errors.Is(err, app.ErrMangaLint) {
			fmt.Fprintln(os.Stderr, "rm2v: rerun to ask for the last revision again; the earlier answers come from the cache")
		}
		if errors.Is(err, app.ErrMangaEdited) {
			return fmt.Errorf("draw chapter %d: %w; pass -discard-edits to replace it anyway", mf.chapter, err)
		}
		if bible != nil {
			err = bible.explain(ctx, err)
		}
		return fmt.Errorf("draw chapter %d: %w", mf.chapter, err)
	}

	// The chapter is saved and paid for, so the bible must not depend on the
	// export, nor the export on the bible.
	var bibleErr error
	if bible != nil {
		bibleErr = bible.save(ctx, res.Bible)
	}
	files, err := writeManga(ctx, store, proj, res)
	if err := errors.Join(bibleErr, err); err != nil {
		return err
	}
	summary := mangaSummaryOf(id, res, mf.maxUSD, files)
	summary["illustrations"] = len(doc.Illustrations)
	if bible != nil {
		summary["bible"] = *biblePath
	}
	return writeJSON(stdout, summary)
}

// mangaSummaryOf is what every manga command reports.
func mangaSummaryOf(projectID string, res app.MangaResult, maxUSD float64, files mangaFiles) map[string]any {
	return map[string]any{
		"project":    projectID,
		"run":        res.RunID,
		"chapter":    res.ChapterIndex,
		"spent_usd":  res.Ledger.Total(),
		"limit_usd":  maxUSD,
		"cache_hits": res.Ledger.CacheHits(),
		"steps":      len(res.Ledger.Entries),
		"characters": len(res.Bible.Characters),
		"panels":     len(res.PanelAssets),
		"pages":      files.pages,
		"cbz":        files.cbz,
		"sheet":      files.sheet,
	}
}

// readingFlags are -reading-dir and its short name -reading.
type readingFlags struct{ dir, short string }

func (f *readingFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.dir, "reading-dir", string(domain.ReadLTR), "reading direction of the pages: ltr | rtl")
	fs.StringVar(&f.short, "reading", string(domain.ReadLTR), "short name of -reading-dir")
}

// value is the direction chosen by either name. An unknown one is refused by
// the pipeline.
func (f readingFlags) value(fs *flag.FlagSet) (domain.ReadingDir, error) {
	if !isSet(fs, "reading") {
		return domain.ReadingDir(f.dir), nil
	}
	if isSet(fs, "reading-dir") && f.dir != f.short {
		return "", fmt.Errorf("-reading %s contradicts -reading-dir %s: they are the same setting, give one", f.short, f.dir)
	}
	return domain.ReadingDir(f.short), nil
}

// isSet reports whether the flag was given on the command line.
func isSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// defaultLimitWarning is for a paid storyboard under the default limit: the
// character bible may be paid for before the pages turn out not to fit.
func defaultLimitWarning(maxUSD float64) string {
	return fmt.Sprintf("rm2v: -max-usd is not set, the limit is $%.2f: the run may pay for the character bible and stop before the pages; "+
		"-max-usd 5 is usually enough, the bill is usually far lower\n", maxUSD)
}

// newStoryboarder picks the MangaStoryboarder. As with -llm, a key in the
// environment alone never switches the paid one on.
func newStoryboarder(name, model string, log *slog.Logger) (ports.MangaStoryboarder, error) {
	switch name {
	case "fake":
		return fake.Storyboarder{}, nil
	case "anthropic":
		api, err := claudeAPI("-storyboarder", model, log)
		if err != nil {
			return nil, err
		}
		s, err := anthropic.NewStoryboarder(api)
		if err != nil {
			return nil, fmt.Errorf("configure storyboarder: %w", err)
		}
		return s, nil
	}
	return nil, fmt.Errorf("unknown -storyboarder %q: want fake or anthropic", name)
}

// composerFlags choose the PageComposer and set it up.
type composerFlags struct {
	provider, bin, layout, pageStyle string
}

func (f *composerFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.provider, "composer", "fake", "who typesets the pages: fake (empty boxes for balloons) | rm2v-manga (the tool of workers/ml)")
	fs.StringVar(&f.bin, "manga-bin", mangapage.DefaultBin,
		"rm2v-manga executable; python or py runs it as python -m rm2v_ml.manga_page")
	fs.StringVar(&f.layout, "layout", string(mangapage.LayoutGrid),
		"rm2v-manga: grid | webtoon (one vertical strip); a page of 5 or 6 panels is always a strip")
	fs.StringVar(&f.pageStyle, "page-style", "",
		"rm2v-manga: filter of the art on the page: none | bw_screentone | color (default bw_screentone for bw_manga, color for color_webtoon)")
}

// build checks the settings whoever typesets, so a typo is never ignored. The
// fake can do none of them and says so rather than draw something else.
func (f composerFlags) build(ctx context.Context, fs *flag.FlagSet, kind domain.MangaStyle, log *slog.Logger) (ports.PageComposer, error) {
	layout, style := mangapage.Layout(f.layout), mangapage.ArtStyle(f.pageStyle)
	if !layout.Valid() {
		return nil, fmt.Errorf("unknown -layout %q: want grid or webtoon", f.layout)
	}
	if !isSet(fs, "page-style") {
		style = mangapage.StyleBWScreentone
		if kind == domain.StyleColorWebtoon {
			style = mangapage.StyleColor
		}
	}
	if !style.Valid() {
		return nil, fmt.Errorf("unknown -page-style %q: want none, bw_screentone or color", f.pageStyle)
	}
	switch f.provider {
	case "fake":
		if layout != mangapage.LayoutGrid {
			return nil, fmt.Errorf("-layout %s needs -composer rm2v-manga", layout)
		}
		if isSet(fs, "page-style") {
			return nil, errors.New("-page-style needs -composer rm2v-manga")
		}
		if isSet(fs, "manga-bin") {
			return nil, errors.New("-manga-bin needs -composer rm2v-manga")
		}
		return fake.Composer{}, nil
	case "rm2v-manga":
		c, err := mangapage.New(ctx, mangapage.Config{Bin: f.bin, Layout: layout, Style: style, Logger: log})
		if err != nil {
			return nil, fmt.Errorf("-composer rm2v-manga (see -manga-bin): %w", err)
		}
		return c, nil
	}
	return nil, fmt.Errorf("unknown -composer %q: want fake or rm2v-manga", f.provider)
}

// checkDamage refuses a chapter whose text could not be read to the end.
// Damage elsewhere in the book is only reported.
func checkDamage(doc ingest.Document, chapter int) error {
	if err := doc.Damaged[chapter]; err != nil {
		return fmt.Errorf("chapter %d is damaged: %w", chapter, err)
	}
	if n := len(doc.Damaged); n > 0 {
		fmt.Fprintf(os.Stderr, "rm2v: %d other chapters are damaged and were read only in part\n", n)
	}
	return nil
}

// readSource reads a .docx, an .epub or, for any other extension, plain text.
func readSource(path, projectID string) (ingest.Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ingest.Document{}, fmt.Errorf("read input: %w", err)
	}
	doc, err := ingest.ParseFile(projectID, path, data)
	if err != nil {
		return ingest.Document{}, fmt.Errorf("read %s: %w", path, err)
	}
	return doc, nil
}

type mangaFiles struct {
	pages      []string
	cbz, sheet string
}

// writeManga exports a finished chapter to
// <out>/projects/<id>/manga/chapter-NNN: pages, archive and review sheet.
func writeManga(ctx context.Context, store *fsstore.Store, proj domain.Project, res app.MangaResult) (mangaFiles, error) {
	var files mangaFiles
	project, err := store.ProjectDir(proj.ID)
	if err != nil {
		return files, fmt.Errorf("export manga: %w", err)
	}
	dir := filepath.Join(project, "manga", fmt.Sprintf("chapter-%03d", res.ChapterIndex))
	var pages [][]byte
	for _, page := range res.Pages {
		name := filepath.Join(dir, "pages", app.PageFile(page.PageNumber))
		for _, f := range []struct{ key, path string }{
			{page.Image, name + ".png"},
			{page.Balloons, name + ".balloons_layout.json"},
		} {
			data, err := store.Get(ctx, f.key)
			if err != nil {
				return files, fmt.Errorf("export page %d: %w", page.PageNumber, err)
			}
			if err := writeAtomic(f.path, data); err != nil {
				return files, fmt.Errorf("export page %d: %w", page.PageNumber, err)
			}
			if f.key == page.Image {
				pages = append(pages, data)
				files.pages = append(files.pages, f.path)
			}
		}
	}
	if err := dropStalePages(filepath.Join(dir, "pages"), len(res.Pages)); err != nil {
		return files, err
	}
	cbz, err := app.BuildCBZ(pages)
	if err != nil {
		return files, fmt.Errorf("export cbz: %w", err)
	}
	files.cbz = filepath.Join(dir, "chapter.cbz")
	if err := writeAtomic(files.cbz, cbz); err != nil {
		return files, fmt.Errorf("export cbz: %w", err)
	}
	files.sheet = filepath.Join(dir, "review.html")
	html, err := mangaSheet(ctx, store, dir, proj, res)
	if err != nil {
		return files, fmt.Errorf("review sheet: %w", err)
	}
	if err := writeAtomic(files.sheet, html); err != nil {
		return files, fmt.Errorf("review sheet: %w", err)
	}
	return files, nil
}

var pageFile = regexp.MustCompile(`^page-(\d{3,})\.(png|balloons_layout\.json)$`)

// dropStalePages removes exported pages past the last one: an earlier run
// may have made a longer chapter. The pages themselves stay in the store.
func dropStalePages(dir string, last int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("export pages: %w", err)
	}
	for _, e := range entries {
		m := pageFile.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err != nil || n <= last {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("remove a page of an earlier run: %w", err)
		}
	}
	return nil
}

type mangaSheetView struct {
	Title         string
	Chapter       int
	Dir           domain.ReadingDir
	Characters    []mangaCharacterView
	Illustrations []illustrationView
	Pages         []mangaPageView
}

type mangaCharacterView struct {
	domain.MangaCharacter
	Images []string
}

type illustrationView struct {
	domain.Illustration
	Characters []string // names of those it became a reference of
}

type mangaPageView struct {
	domain.MangaPage
	Image  string
	Panels []mangaPanelView
}

type mangaPanelView struct {
	domain.MangaPanel
	Image string
	Cast  []string
	Lines []mangaLineView
}

type mangaLineView struct {
	domain.Balloon
	Speaker string
}

//go:embed manga.html.tmpl
var mangaHTML string

var mangaTemplate = template.Must(template.New("manga").Parse(mangaHTML))

// mangaSheet renders the review sheet that will stand in dir. Like the sheet
// of a video chapter it links the pictures instead of copying them.
func mangaSheet(ctx context.Context, store *fsstore.Store, dir string, proj domain.Project, res app.MangaResult) ([]byte, error) {
	link := assetLinker(ctx, store, dir)
	name := func(id string) string {
		if c, ok := res.Bible.Character(id); ok {
			return c.Name
		}
		return "рассказчик"
	}
	view := mangaSheetView{Title: proj.Title, Chapter: res.ChapterIndex}
	for _, c := range res.Bible.Characters {
		cv := mangaCharacterView{MangaCharacter: c}
		for _, ref := range c.ReferenceImages {
			src, err := link(ref.Key)
			if err != nil {
				return nil, err
			}
			cv.Images = append(cv.Images, src)
		}
		view.Characters = append(view.Characters, cv)
	}
	shown := res.Bible.IllustrationsOf(res.Illustrations, res.ChapterIndex)
	for _, ill := range res.Illustrations {
		iv := illustrationView{Illustration: ill}
		for _, c := range res.Bible.Characters {
			// References of a -bible win over new pictures, so being shown
			// is not enough.
			used := slices.ContainsFunc(c.ReferenceImages, func(r domain.AssetRef) bool { return strings.HasSuffix(r.Key, "/"+ill.SHA256) })
			if used && slices.ContainsFunc(shown[c.ID], func(o domain.Illustration) bool { return o.ID == ill.ID }) {
				iv.Characters = append(iv.Characters, c.Name)
			}
		}
		view.Illustrations = append(view.Illustrations, iv)
	}
	for i, page := range res.Chapter.Pages {
		view.Dir = page.ReadingDir
		pv := mangaPageView{MangaPage: page}
		var err error
		if pv.Image, err = link(res.Pages[i].Image); err != nil {
			return nil, err
		}
		for _, panel := range page.Panels {
			v := mangaPanelView{MangaPanel: panel}
			if v.Image, err = link(res.PanelAssets[panel.PanelID]); err != nil {
				return nil, err
			}
			for _, c := range panel.Characters {
				v.Cast = append(v.Cast, name(c.ID))
			}
			for _, b := range panel.Balloons {
				v.Lines = append(v.Lines, mangaLineView{Balloon: b, Speaker: name(b.SpeakerID)})
			}
			pv.Panels = append(pv.Panels, v)
		}
		view.Pages = append(view.Pages, pv)
	}
	var buf bytes.Buffer
	if err := mangaTemplate.Execute(&buf, view); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	return buf.Bytes(), nil
}
