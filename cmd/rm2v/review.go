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
	"strings"
	"unicode"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
)

const reviewUsage = `       rm2v review sheet  -project <id> [-out dir] [-chapter n]
             write the HTML review sheet of a rendered chapter
       rm2v review reject -project <id> [-out dir] [-chapter n] <shot id>...
             mark shots as rejected; nothing is generated yet
       rm2v review regen  -project <id> [-out dir] [-chapter n] [flags]
             make a new take of every rejected shot and cut the chapter again;
             pass the flags of the chapter run: they are not saved
The project id is the input file name without its extension.
`

// review runs one of the review commands (docs/adr/0012-review-loop.md).
func review(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("review needs a command\nUsage:\n%s", reviewUsage)
	}
	name := args[0]
	fs := flag.NewFlagSet("rm2v review "+name, flag.ExitOnError)
	c := chapterRef{}
	fs.StringVar(&c.out, "out", "out", "output directory of the chapter run")
	fs.StringVar(&c.project, "project", "", "required: project id, the input file name without its extension")
	fs.IntVar(&c.chapter, "chapter", 1, "chapter index")
	logLevel := registerLogLevel(fs)
	var rf renderFlags
	switch name {
	case "sheet", "reject":
	case "regen":
		rf.register(fs)
	default:
		return fmt.Errorf("unknown review command %q\nUsage:\n%s", name, reviewUsage)
	}
	if err := fs.Parse(args[1:]); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	log, err := newLogger(*logLevel, os.Stderr)
	if err != nil {
		return err
	}
	if c.project == "" {
		return errors.New("-project is required")
	}
	if name != "reject" && fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	// fsstore.New creates its root; a mistyped -out must not.
	if _, err := os.Stat(c.out); err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	store, err := fsstore.New(c.out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}

	switch name {
	case "reject":
		if fs.NArg() == 0 {
			return errors.New("name the shots to reject, by the ids on the review sheet")
		}
		return reject(ctx, store, log, c, fs.Args(), stdout)
	case "regen":
		p, err := rf.pipeline(store, log)
		if err != nil {
			return err
		}
		return regen(ctx, p, store, c, stdout)
	}
	path, err := writeSheet(ctx, store, c)
	if err != nil {
		return err
	}
	return printLine(stdout, path)
}

// chapterRef names a saved chapter.
type chapterRef struct {
	out     string
	project string
	chapter int
}

// command is a review command for the chapter, ready to paste into a shell.
func (c chapterRef) command(name string) string {
	return fmt.Sprintf("rm2v review %s -out %s -project %s -chapter %d", name, shellQuote(c.out), shellQuote(c.project), c.chapter)
}

func reject(ctx context.Context, store *fsstore.Store, log *slog.Logger, c chapterRef, shots []string, stdout io.Writer) error {
	p := &app.Pipeline{Repo: store, Logger: log} // marking a shot needs no provider
	if err := p.RejectShots(ctx, c.project, c.chapter, shots...); err != nil {
		return fmt.Errorf("reject: %w", err)
	}
	if _, err := writeSheet(ctx, store, c); err != nil {
		return err
	}
	return printLine(stdout, fmt.Sprintf("rejected: %s\nto make the new takes, run with the flags of the chapter run:\n  %s",
		strings.Join(shots, ", "), c.command("regen")))
}

// recutHint is how to get the files of a chapter whose takes are saved: regen
// finds nothing rejected any more, but a chapter run cuts it from the cache.
const recutHint = "to write the mp4 and srt from the saved takes, run the chapter again (rm2v -in ...) with the same flags: everything comes from the cache"

func regen(ctx context.Context, p *app.Pipeline, store *fsstore.Store, c chapterRef, stdout io.Writer) error {
	res, retaken, err := p.RegenerateRejected(ctx, c.project, c.chapter)
	if err != nil {
		explainStop(c.out, c.project, res, p.MaxUSD, true, err)
		return fmt.Errorf("regenerate chapter %d: %w", c.chapter, err)
	}
	if len(retaken) == 0 {
		return printLine(stdout, fmt.Sprintf("no rejected shots in chapter %d; nothing was generated\n%s", c.chapter, recutHint))
	}
	video, subtitles, err := writeChapter(ctx, store, c.out, res)
	if err != nil {
		return fmt.Errorf("%w\nthe new takes are saved, but the files in %s are not up to date; close them if a player has them open\n%s", err, c.out, recutHint)
	}
	sheet, err := writeSheet(ctx, store, c)
	if err != nil {
		return err
	}
	summary := runSummary(res, c.chapter, p.MaxUSD, video, subtitles)
	summary["retaken"] = retaken
	summary["sheet"] = sheet
	return writeJSON(stdout, summary)
}

func printLine(w io.Writer, s string) error {
	if _, err := fmt.Fprintln(w, s); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	return nil
}

func countRejected(scenes []domain.Scene) int {
	n := 0
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			if s.Status == domain.ShotRejected {
				n++
			}
		}
	}
	return n
}

// sheetView is what the review sheet shows. It has no chapter text: the page
// carries only what the screenwriter wrote about the shots.
type sheetView struct {
	Title    string
	Chapter  int
	Aspect   template.CSS
	Shots    []shotView
	Rejected int
	Regen    string
	Refresh  string
}

type shotView struct {
	domain.Shot
	Rejected   bool
	Image      string // link to the picture; empty if there is none
	Clip       string
	Lines      []lineView
	RejectWith string // command; empty if the shot cannot be rejected now
}

type lineView struct {
	Speaker, Text, Audio string
}

//go:embed sheet.html.tmpl
var sheetHTML string

var sheetTemplate = template.Must(template.New("sheet").Parse(sheetHTML))

// writeSheet writes the review sheet next to the saved scenes and returns its
// path. Pictures and audio are linked, not copied, so the page works as long
// as it stays in the output directory.
func writeSheet(ctx context.Context, store *fsstore.Store, c chapterRef) (string, error) {
	proj, scenes, err := (&app.Pipeline{Repo: store}).LoadChapter(ctx, c.project, c.chapter)
	if err != nil {
		return "", fmt.Errorf("review sheet: %w", err)
	}
	dir, err := store.ProjectDir(c.project)
	if err != nil {
		return "", fmt.Errorf("review sheet: %w", err)
	}
	link := assetLinker(ctx, store, dir)

	view := sheetView{
		Title: proj.Title, Chapter: c.chapter, Rejected: countRejected(scenes),
		Aspect: "auto",
		Regen:  c.command("regen"), Refresh: c.command("sheet"),
	}
	if proj.Aspect.Valid() { // only a known format goes into the CSS unescaped
		view.Aspect = template.CSS(strings.Replace(string(proj.Aspect), ":", " / ", 1))
	}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			v, err := viewShot(proj.Bible, s, link)
			if err != nil {
				return "", fmt.Errorf("review sheet: shot %s: %w", s.ID, err)
			}
			// Tried on a copy: which shots can be rejected is a domain rule.
			if probe := s; probe.Transition(domain.ShotRejected) == nil {
				v.RejectWith = c.command("reject") + " " + shellQuote(s.ID)
			}
			view.Shots = append(view.Shots, v)
		}
	}

	var buf bytes.Buffer
	if err := sheetTemplate.Execute(&buf, view); err != nil {
		return "", fmt.Errorf("review sheet: %w", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("chapter-%03d.review.html", c.chapter))
	if err := writeAtomic(path, buf.Bytes()); err != nil {
		return "", fmt.Errorf("review sheet: %w", err)
	}
	return path, nil
}

// assetLinker returns a function that links an asset from a page in dir: the
// path of its file relative to the page, empty if the asset is missing.
func assetLinker(ctx context.Context, store *fsstore.Store, dir string) func(key string) (string, error) {
	return func(key string) (string, error) {
		if key == "" {
			return "", nil
		}
		ok, err := store.Exists(ctx, key)
		if err != nil || !ok {
			return "", err
		}
		path, err := store.AssetPath(key)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return "", fmt.Errorf("link asset %s: %w", key, err)
		}
		return filepath.ToSlash(rel), nil
	}
}

func viewShot(bible domain.StoryBible, s domain.Shot, link func(key string) (string, error)) (shotView, error) {
	v := shotView{Shot: s, Rejected: s.Status == domain.ShotRejected}
	var err error
	for _, a := range s.Assets {
		switch a.Kind {
		case domain.AssetKeyframe, domain.AssetPanel: // the picture in the video
			v.Image, err = link(a.Key)
		case domain.AssetClip:
			v.Clip, err = link(a.Key)
		}
		if err != nil {
			return shotView{}, err
		}
	}
	for _, l := range s.Dialogue {
		lv := lineView{Speaker: "рассказчик", Text: l.Text}
		if c, ok := bible.Character(l.CharacterID); ok {
			lv.Speaker = c.Name
		}
		if lv.Audio, err = link(l.AudioKey); err != nil {
			return shotView{}, err
		}
		v.Lines = append(v.Lines, lv)
	}
	return v, nil
}

// shellQuote leaves plain words alone and single-quotes the rest, which sh
// and PowerShell read the same way unless s itself has a single quote.
func shellQuote(s string) string {
	special := strings.ContainsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./:", r)
	})
	if s != "" && !special {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
