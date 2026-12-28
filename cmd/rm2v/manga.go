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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/sysclock"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ingest"
)

const mangaUsage = `       rm2v manga -in <file.txt|file.docx> -rights <basis> [flags]
             turn a chapter into manga pages: PNG, CBZ and a review sheet
`

// manga turns one chapter of a text into manga pages
// (docs/adr/0020-story-to-manga.md). The storyboarder and the typesetter are
// fakes for now; the pictures come from -image.
func manga(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rm2v manga", flag.ExitOnError)
	in := fs.String("in", "", "path to a .txt or .docx file")
	out := fs.String("out", "out", "output directory for assets and project files")
	chapter := fs.Int("chapter", 1, "chapter index to draw")
	rights := fs.String("rights", "", "required: basis for adapting the source: own | licensed | public_domain")
	dir := fs.String("reading-dir", string(domain.ReadLTR), "reading direction of the pages: ltr | rtl")
	kind := fs.String("manga-style", string(domain.StyleBWManga), "bw_manga | color_webtoon")
	style := fs.String("style", "", "words added to the prompt of -manga-style")
	maxUSD := fs.Float64("max-usd", 1, "spending limit for this run in USD; cache hits are free")
	useIllustrations := fs.Bool("illustrations", true,
		"use pictures embedded in a .docx as references of the character named next to them")
	var images imageFlags
	images.register(fs)
	logLevel := registerLogLevel(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	log, err := newLogger(*logLevel, os.Stderr)
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *in == "" {
		return errors.New("-in is required")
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
	if !*useIllustrations {
		doc.Illustrations = nil
	}
	proj := domain.Project{
		ID: id, Title: id, Source: domain.SourceRanobe, Rights: domain.RightsBasis(*rights), Chapters: doc.Chapters,
	}

	store, err := fsstore.New(*out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	generator, err := images.build(log)
	if err != nil {
		return err
	}
	p := &app.Pipeline{
		Storyboarder: fake.Storyboarder{},
		Images:       generator,
		Composer:     fake.Composer{},
		Store:        store,
		Repo:         store,
		Manga:        store,
		Runs:         store,
		Clock:        sysclock.Clock{},
		Style:        *style,
		MaxUSD:       *maxUSD,
		Logger:       log,
	}
	res, err := p.RunManga(ctx, proj, app.MangaRequest{
		Chapter: *chapter, ReadingDir: domain.ReadingDir(*dir), Style: domain.MangaStyle(*kind),
		Illustrations: doc.Illustrations,
	})
	if err != nil {
		explainStop(*out, id, app.Result{RunID: res.RunID, Ledger: res.Ledger}, *maxUSD, false, err)
		if errors.Is(err, app.ErrMangaLint) {
			fmt.Fprintln(os.Stderr, "rm2v: rerun to ask for the last revision again; the earlier answers come from the cache")
		}
		return fmt.Errorf("draw chapter %d: %w", *chapter, err)
	}

	files, err := writeManga(ctx, store, proj, res, doc.Illustrations)
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"project":       id,
		"run":           res.RunID,
		"chapter":       *chapter,
		"spent_usd":     res.Ledger.Total(),
		"limit_usd":     *maxUSD,
		"cache_hits":    res.Ledger.CacheHits(),
		"steps":         len(res.Ledger.Entries),
		"characters":    len(res.Bible.Characters),
		"panels":        len(res.PanelAssets),
		"illustrations": len(doc.Illustrations),
		"pages":         files.pages,
		"cbz":           files.cbz,
		"sheet":         files.sheet,
	})
}

// readSource reads a .docx or, for any other extension, plain text.
func readSource(path, projectID string) (ingest.Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ingest.Document{}, fmt.Errorf("read input: %w", err)
	}
	if !strings.EqualFold(filepath.Ext(path), ".docx") {
		return ingest.Document{Chapters: ingest.SplitChapters(projectID, string(data))}, nil
	}
	doc, err := ingest.ParseDocx(projectID, data)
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
func writeManga(
	ctx context.Context, store *fsstore.Store, proj domain.Project, res app.MangaResult, ills []domain.Illustration,
) (mangaFiles, error) {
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
	html, err := mangaSheet(ctx, store, dir, proj, res, ills)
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
func mangaSheet(
	ctx context.Context, store *fsstore.Store, dir string, proj domain.Project, res app.MangaResult, ills []domain.Illustration,
) ([]byte, error) {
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
	shown := res.Bible.IllustrationsOf(ills, res.ChapterIndex)
	for _, ill := range ills {
		iv := illustrationView{Illustration: ill}
		for _, c := range res.Bible.Characters {
			if slices.ContainsFunc(shown[c.ID], func(o domain.Illustration) bool { return o.ID == ill.ID }) {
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
