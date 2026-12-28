package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
)

// mangaChange is a command that changes one panel of a saved chapter.
type mangaChange struct {
	fs             *flag.FlagSet
	flags          mangaFlags
	project, panel string
}

func newMangaChange(name string) *mangaChange {
	c := &mangaChange{fs: flag.NewFlagSet("rm2v manga "+name, flag.ExitOnError)}
	c.fs.StringVar(&c.project, "project", "", "required: project id, the name of its directory in <out>/projects")
	c.fs.StringVar(&c.panel, "panel", "", "required: panel id, or its number in the chapter from 1; review.html shows the ids")
	c.flags.register(c.fs)
	c.fs.Usage = func() {
		_, _ = fmt.Fprintf(c.fs.Output(), "Usage:\n%s\nRepeat the image, style and composer flags of the run that drew the chapter: "+
			"everything else comes from the cache.\n-storyboarder, -llm-model, -claude-bin, -claude-timeout and -refcrop-bin are accepted for that, but none of these tools is called.\n"+
			"-reading and -manga-style default to those of the chapter.\n\nFlags of manga %s:\n", mangaUsage, name)
		c.fs.PrintDefaults()
	}
	return c
}

func (c *mangaChange) parse(args []string) error {
	if err := c.fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if c.fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", c.fs.Arg(0))
	}
	if c.project == "" {
		return errors.New("-project is required")
	}
	if c.panel == "" {
		return errors.New("-panel is required")
	}
	if name := c.flags.storyboarder; name != fakeBoard && name != "anthropic" && name != claudeCLI {
		return unknownStoryboarder(name)
	}
	return c.flags.checkDual()
}

// checkSaved compares the settings a chapter keeps with those given.
func (c *mangaChange) checkSaved(saved domain.MangaPage) error {
	dir, err := c.flags.dir.value(c.fs)
	if err != nil {
		return err
	}
	if (isSet(c.fs, "reading") || isSet(c.fs, "reading-dir")) && dir != saved.ReadingDir {
		return fmt.Errorf("the saved chapter reads %s, not %s: to turn it around, run the whole chapter again", saved.ReadingDir, dir)
	}
	if isSet(c.fs, "manga-style") && domain.MangaStyle(c.flags.kind) != saved.Style {
		return fmt.Errorf("the saved chapter is drawn as %s, not %s: to change that, run the whole chapter again", saved.Style, c.flags.kind)
	}
	return nil
}

// run makes the change and exports the chapter again.
func (c *mangaChange) run(
	ctx context.Context, stdout io.Writer,
	change func(p *app.Pipeline) (app.MangaResult, domain.MangaPanel, error),
) error {
	log, err := newLogger(*c.flags.logLevel, os.Stderr)
	if err != nil {
		return err
	}
	store, err := fsstore.New(c.flags.out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	saved, err := (&app.Pipeline{Manga: store}).LoadManga(ctx, c.project, c.flags.chapter)
	if err != nil {
		return fmt.Errorf("open the saved chapter in %s: %w", c.flags.out, err)
	}
	first := saved.Chapter.Pages[0] // there is one, and all pages agree
	if err := c.checkSaved(first); err != nil {
		return err
	}
	composer, err := c.flags.pages.build(ctx, c.fs, first.Style, log)
	if err != nil {
		return err
	}
	p, err := c.flags.pipeline(store, composer, log)
	if err != nil {
		return err
	}
	res, panel, err := change(p)
	if err != nil {
		explainStop(c.flags.out, c.project, app.Result{RunID: res.RunID, Ledger: res.Ledger}, c.flags.maxUSD, false, err)
		return fmt.Errorf("change chapter %d: %w", c.flags.chapter, err)
	}
	take := res.PanelTakes[panel.PanelID]
	files, err := writeManga(ctx, store, domain.Project{ID: c.project, Title: c.project}, res)
	if err != nil {
		return fmt.Errorf("%w; the change itself is saved, to export it for free run manga regen -panel %s -seed %d",
			err, panel.PanelID, take)
	}
	summary := mangaSummaryOf(c.project, res, c.flags.maxUSD, files)
	summary["panel"] = panel.PanelID
	summary["page"] = panel.PageNumber
	summary["take"] = take
	return writeJSON(stdout, summary)
}

// mangaRegen draws one panel of a saved chapter again.
func mangaRegen(ctx context.Context, args []string, stdout io.Writer) error {
	c := newMangaChange("regen")
	seed := c.fs.Int("seed", 0, "take of the panel to draw; the image seed follows from it. 0 is the picture of the first run, the current take only exports the chapter again (default: the first one never drawn)")
	if err := c.parse(args); err != nil {
		return err
	}
	req := app.MangaRegenRequest{Chapter: c.flags.chapter, Panel: c.panel}
	if isSet(c.fs, "seed") {
		if *seed < 0 {
			return fmt.Errorf("-seed %d: want 0 or more", *seed)
		}
		req.Take = seed
	}
	return c.run(ctx, stdout, func(p *app.Pipeline) (app.MangaResult, domain.MangaPanel, error) {
		return p.RegenMangaPanel(ctx, c.project, req)
	})
}

// mangaEditBalloon changes the text of one balloon or sound effect.
func mangaEditBalloon(ctx context.Context, args []string, stdout io.Writer) error {
	c := newMangaChange("edit-balloon")
	balloon := c.fs.Int("balloon", 0, "reading order of the balloon in the panel, from 1")
	sfx := c.fs.Int("sfx", 0, "number of the sound effect in the panel, from 1")
	text := c.fs.String("text", "", "required: the new text")
	if err := c.parse(args); err != nil {
		return err
	}
	if isSet(c.fs, "balloon") == isSet(c.fs, "sfx") {
		return errors.New("give exactly one of -balloon and -sfx")
	}
	if *balloon < 1 && *sfx < 1 {
		return errors.New("-balloon and -sfx are counted from 1")
	}
	if !isSet(c.fs, "text") {
		return errors.New("-text is required")
	}
	return c.run(ctx, stdout, func(p *app.Pipeline) (app.MangaResult, domain.MangaPanel, error) {
		return p.EditMangaText(ctx, c.project, app.MangaTextRequest{
			Chapter: c.flags.chapter, Panel: c.panel, Balloon: *balloon, SFX: *sfx, Text: *text,
		})
	})
}
