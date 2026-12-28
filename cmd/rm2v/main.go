// Command rm2v runs the RM2Video pipeline on a ranobe text file.
// It is the composition root: the only place that picks concrete adapters.
//
//	rm2v -in chapter.txt -rights own -out ./out -chapter 1 -mode dramatization -max-usd 1
//
// -rights is required and has no default: the owner of the text states on
// what basis it may be adapted (docs/adr/0007-project-rights.md).
//
// The LLM steps use fakes unless -llm anthropic is given; then the Claude
// API key is read from the ANTHROPIC_API_KEY environment variable and
// nowhere else (docs/adr/0008-llm-adapters.md).
//
// -tts picks the speech provider: fake (default, offline), qwen (the local
// Qwen3-TTS worker, see workers/ml) or elevenlabs (key from the
// ELEVENLABS_API_KEY environment variable, and a voice for every speaker in
// -voices). -voices casts the project's voices:
// {"narrator": "<voice>", "characters": {"char-1": "<voice>"}}.
// See docs/adr/0010-local-tts.md.
//
// -target-sec is given to the screenwriter, and a chapter that voices more
// than 10% longer is not drawn or animated (docs/adr/0009-voice-first.md).
//
// Providers are fakes unless chosen explicitly, so the command runs offline
// by default. -image comfyui draws keyframes and character sheets on a local
// ComfyUI server (docs/comfyui.md). The finished chapter is an mp4 cut by
// the ffmpeg on PATH from those stills and the voice-over
// (docs/adr/0015-ffmpeg-assembler.md). Subtitles for the same line timings
// are written next to it as <out>/<id>.srt (docs/adr/0016-chapter-srt.md).
//
// Running a saved chapter again continues its scenes. rm2v review shows the
// shots, marks bad ones as rejected and makes new takes of them
// (docs/adr/0012-review-loop.md).
//
// rm2v manga turns a chapter of a .txt, .docx or .epub into manga pages instead of
// a video: PNG, CBZ and a review sheet (docs/adr/0020-story-to-manga.md). Its
// storyboard comes from Claude with -storyboarder anthropic (the API) or
// claude-cli (the claude program and its subscription), its pages from the
// typesetter of workers/ml with -composer rm2v-manga; both are fakes by
// default. If rm2v-refcrop of workers/ml is installed, it cuts portraits out of
// the illustrations of the document. rm2v manga regen redraws
// one panel of a saved chapter, rm2v manga edit-balloon changes its lettering.
//
// rm2v serve offers the same manga steps to a web client over HTTP: upload a
// chapter, generate it as a job, fetch the pages (docs/adr/0021-http-api-serve.md).
//
// -log-level debug|info|warn|error writes structured logs to stderr; they are
// off by default. stdout carries only the result
// (docs/adr/0019-structured-logging.md).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/comfyui"
	"rm2video/internal/adapters/elevenlabs"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/ffmpeg"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/qwentts"
	"rm2video/internal/adapters/sysclock"
	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ingest"
	"rm2video/internal/ports"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := dispatch(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "rm2v:", err)
		os.Exit(1)
	}
}

// dispatch runs a review command, the manga run or the web service, or the chapter run for
// anything else.
func dispatch(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "review":
			return review(ctx, args[1:], stdout)
		case "manga":
			return manga(ctx, args[1:], stdout)
		case "serve":
			return serve(ctx, args[1:], stdout)
		}
	}
	return run(ctx, args, stdout)
}

// renderFlags are the settings of everything that renders shots: the chapter
// run and review regen. They are not saved with the project.
type renderFlags struct {
	style        string
	maxUSD       float64
	images       imageFlags
	targetSec    float64
	acceptLength bool
	tts          ttsFlags
}

func (f *renderFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.style, "style", "modern seinen anime, clean line art", "visual style prompt")
	fs.Float64Var(&f.maxUSD, "max-usd", 1, "spending limit for this run in USD; cache hits are free")
	f.images.register(fs)
	fs.Float64Var(&f.targetSec, "target-sec", 60,
		"intended video length of the chapter in seconds: given to the screenwriter, and a chapter that voices longer than it by over 10% is not drawn; 0 disables both")
	fs.BoolVar(&f.acceptLength, "accept-length", false,
		"render a chapter that voices more than 10% past -target-sec; the script and speech come from the cache")
	fs.StringVar(&f.tts.provider, "tts", "fake", "speech provider: fake | qwen | elevenlabs (key from $ELEVENLABS_API_KEY)")
	fs.StringVar(&f.tts.url, "tts-url", "http://127.0.0.1:8090", "qwen: address of the local TTS worker")
	fs.StringVar(&f.tts.model, "tts-model", "", "model id; qwen: must be the model the worker loaded")
	fs.Float64Var(&f.tts.usdPer1K, "tts-usd-per-1k-chars", 0,
		"price per 1000 characters for the budget; qwen: your GPU cost (default 0); elevenlabs: required, what your plan bills, at least the list price")
}

// pipeline wires the chosen providers to store. The LLM steps are left
// unset: only the chapter run has them. Phase 0 wiring: fake providers unless
// a real one was chosen by flag.
func (f *renderFlags) pipeline(store *fsstore.Store, log *slog.Logger) (*app.Pipeline, error) {
	images, err := f.images.build(log)
	if err != nil {
		return nil, err
	}
	assembler, err := ffmpeg.New()
	if err != nil {
		return nil, fmt.Errorf("video assembler: %w", err)
	}
	assembler.Logger = log
	speech, err := f.tts.build(log)
	if err != nil {
		return nil, err
	}
	return &app.Pipeline{
		Images:    images,
		Video:     app.NewVideoRouter(fake.Video{}),
		Speech:    speech,
		Assembler: assembler,
		Store:     store,
		Repo:      store,
		Style:     f.style,
		MaxUSD:    f.maxUSD,
		Runs:      store,
		Clock:     sysclock.Clock{},
		Logger:    log,

		TargetSec:    f.targetSec,
		AcceptLength: f.acceptLength,
	}, nil
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rm2v", flag.ExitOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "Usage: rm2v -in <file.txt> -rights <basis> [flags]\n%s%s%s\nFlags of the chapter run:\n", mangaUsage, serveUsage, reviewUsage)
		fs.PrintDefaults()
	}
	in := fs.String("in", "", "path to a ranobe .txt file")
	out := fs.String("out", "out", "output directory for assets and project files")
	chapter := fs.Int("chapter", 1, "chapter index to render")
	mode := fs.String("mode", string(domain.ModeDramatization), "recap | dramatization")
	rights := fs.String("rights", "", "required: basis for adapting the source: own | licensed | public_domain")
	aspect := fs.String("aspect", string(domain.AspectVertical), "frame format: 9:16 | 16:9 | 1:1")
	llmProvider := fs.String("llm", "fake", "LLM for the story bible and scenes: fake | anthropic (key from $ANTHROPIC_API_KEY)")
	llmModel := fs.String("llm-model", anthropic.DefaultModel, "Claude model for -llm anthropic")
	voices := fs.String("voices", "", `voice cast file: {"narrator": "<voice>", "characters": {"<character id>": "<voice>"}}`)
	var rf renderFlags
	rf.register(fs)
	logLevel := registerLogLevel(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	log, err := newLogger(*logLevel, os.Stderr)
	if err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; the commands are review, manga and serve", fs.Arg(0))
	}

	cast, err := loadCast(*voices)
	if err != nil {
		return err
	}
	if *in == "" {
		return fmt.Errorf("-in is required")
	}
	text, err := os.ReadFile(*in)
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}

	id := strings.TrimSuffix(filepath.Base(*in), filepath.Ext(*in))
	proj := domain.Project{
		ID:       id,
		Title:    id,
		Source:   domain.SourceRanobe,
		Mode:     domain.AdaptationMode(*mode),
		Rights:   domain.RightsBasis(*rights),
		Aspect:   domain.AspectRatio(*aspect),
		Chapters: ingest.SplitChapters(id, string(text)),
		Voices:   cast,
	}

	store, err := fsstore.New(*out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	p, err := rf.pipeline(store, log)
	if err != nil {
		return err
	}
	p.Analyzer, p.Writer, err = llmSteps(*llmProvider, *llmModel, log)
	if err != nil {
		return err
	}

	continued := noteSavedScenes(ctx, store, proj.ID, *chapter)
	res, err := p.RunChapter(ctx, proj, *chapter)
	if err != nil {
		explainStop(*out, proj.ID, res, rf.maxUSD, continued, err)
		return fmt.Errorf("run chapter %d: %w", *chapter, err)
	}

	videoPath, srtPath, err := writeChapter(ctx, store, *out, res)
	if err != nil {
		return err
	}
	return writeJSON(stdout, chapterSummary(res, *chapter, rf.maxUSD, videoPath, srtPath, *llmProvider, continued))
}

// noteSavedScenes tells the user that the chapter is continued rather than
// planned, since -llm and the text no longer matter then, and reports whether
// it is. Unreadable scenes are left for the run itself to refuse.
func noteSavedScenes(ctx context.Context, store *fsstore.Store, projectID string, chapter int) bool {
	scenes, err := store.LoadScenes(ctx, projectID, chapter)
	if err != nil {
		return false
	}
	path, err := store.ScenesPath(projectID, chapter)
	if err != nil {
		return false
	}
	fmt.Fprintf(os.Stderr, "rm2v: continuing the saved scenes of chapter %d; no LLM step runs. To plan it anew, delete %s"+
		"\nrm2v: if no other chapter is saved, delete project.json next to it too: it holds the Story Bible, which a new plan can extend but not drop characters from."+
		" If others are saved, keep it: they cannot be continued without it\n", chapter, path)
	if n := countRejected(scenes); n > 0 {
		fmt.Fprintf(os.Stderr, "rm2v: %d rejected shots keep their old take; rm2v review regen makes the new ones\n", n)
	}
	return true
}

// explainStop prints what a stopped run spent and how to go on.
func explainStop(out, projectID string, res app.Result, maxUSD float64, continued bool, err error) {
	if res.RunID != "" {
		fmt.Fprintf(os.Stderr, "rm2v: run recorded in %s\n",
			filepath.Join(out, "projects", projectID, "runs", res.RunID+".json"))
	}
	if spent := res.Ledger.Total(); spent > 0 {
		fmt.Fprintf(os.Stderr, "rm2v: spent $%.4f of the $%.4f limit before stopping\n", spent, maxUSD)
	}
	if errors.Is(err, app.ErrBudgetExceeded) {
		fmt.Fprintln(os.Stderr, "rm2v: paid assets are cached; rerun with a higher -max-usd to pay only for the rest")
		var be *app.BudgetError
		if errors.As(err, &be) {
			// Estimates are worst cases: for an LLM step every retry at
			// full max_tokens, about $1-2 per step on claude-opus-5-5.
			fmt.Fprintf(os.Stderr, "rm2v: step %s alone may cost up to $%.2f (worst case, the bill is usually far lower); -max-usd %.2f or more lets it run\n",
				be.Step, be.EstimateUSD, math.Ceil((be.SpentUSD+be.EstimateUSD)*100)/100)
		}
	}
	if errors.Is(err, domain.ErrOverTarget) {
		fmt.Fprintf(os.Stderr, "rm2v: the voiced chapter runs %.1fs against a target of %.0fs; nothing was drawn"+
			"\nrm2v: to render it as it is, rerun with the same flags plus -accept-length: the script and speech come from the cache\n",
			res.Runtime.TotalSec, res.Runtime.TargetSec)
		if !continued {
			fmt.Fprintln(os.Stderr, "rm2v: changing -target-sec asks the screenwriter for a new script, which is paid again")
		}
	}
	if errors.Is(err, domain.ErrRightsRequired) {
		fmt.Fprintln(os.Stderr, "rm2v: give the chapter run -rights own | licensed | public_domain; nothing was sent to providers")
	}
	if errors.Is(err, ports.ErrContentPolicy) {
		fmt.Fprintln(os.Stderr, "rm2v: the provider declined the content; retrying the same input will not help")
	}
}

// runSummary is what the chapter run and review regen both report.
func runSummary(res app.Result, chapter int, maxUSD float64, video, subtitles string) map[string]any {
	return map[string]any{
		"project":    res.Project.ID,
		"run":        res.RunID,
		"chapter":    chapter,
		"spent_usd":  res.Ledger.Total(),
		"total_sec":  res.Runtime.TotalSec,
		"target_sec": res.Runtime.TargetSec,
		"limit_usd":  maxUSD,
		"cache_hits": res.Ledger.CacheHits(),
		"steps":      len(res.Ledger.Entries),
		"video":      video,
		"subtitles":  subtitles,
	}
}

// chapterSummary is what the chapter run reports. continued means the scenes
// were saved by an earlier run, so llm, the provider chosen by flag, was not
// called and did not write them.
func chapterSummary(res app.Result, chapter int, maxUSD float64, video, subtitles, llm string, continued bool) map[string]any {
	llmFirstTry, llmCalls := res.Ledger.FirstTry(app.StepBible, app.StepScenes)
	summary := runSummary(res, chapter, maxUSD, video, subtitles)
	summary["characters"] = len(res.Project.Bible.Characters)
	summary["scenes"] = len(res.Scenes)
	summary["llm"] = llm
	summary["continued"] = continued
	// LLM calls made in this run and how many were accepted on the
	// first attempt (phase 0 criterion; the ledger has every attempt).
	summary["llm_calls"] = llmCalls
	summary["llm_first_try"] = llmFirstTry
	return summary
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	return nil
}

// writeChapter puts the finished chapter, mp4 and srt, into dir.
func writeChapter(ctx context.Context, store ports.AssetStore, dir string, res app.Result) (video, subtitles string, err error) {
	video, err = writeVideo(ctx, store, dir, res.Project.ID, res.VideoKey)
	if err != nil {
		return "", "", err
	}
	subtitles, err = writeSubtitles(dir, res.Project.ID, domain.ChapterSRT(res.Scenes))
	if err != nil {
		return "", "", err
	}
	return video, subtitles, nil
}

// writeVideo copies the assembled mp4 out of the store to <dir>/<project>.mp4,
// next to the run the user just asked for. The store copy stays the cache.
func writeVideo(ctx context.Context, store ports.AssetStore, dir, projectID, key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("assemble: pipeline returned no video")
	}
	data, err := store.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read assembled video: %w", err)
	}
	path := filepath.Join(dir, projectID+".mp4")
	if err := writeAtomic(path, data); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// writeSubtitles writes the chapter SRT next to the mp4. The string is
// domain.ChapterSRT of the scenes just assembled, so the cues use the line
// timings the voice and the video already use.
func writeSubtitles(dir, projectID, srt string) (string, error) {
	path := filepath.Join(dir, projectID+".srt")
	if err := writeAtomic(path, []byte(srt)); err != nil {
		return "", fmt.Errorf("write subtitles: %w", err)
	}
	return path, nil
}

// writeAtomic writes via a temp file and rename, so a crash never leaves a
// half-written mp4 or srt in the output directory.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write: %w", errors.Join(err, tmp.Close()))
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// imageFlags choose the image generator, for video and manga alike.
type imageFlags struct {
	provider string
	comfy    comfyui.Config
}

func (f *imageFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.provider, "image", "fake", "image generator: fake | comfyui")
	fs.StringVar(&f.comfy.URL, "comfyui-url", "http://127.0.0.1:8188", "ComfyUI server for -image comfyui")
	fs.StringVar(&f.comfy.Checkpoint, "comfyui-checkpoint", "", "checkpoint file in ComfyUI models/checkpoints; required for -image comfyui")
	fs.StringVar(&f.comfy.WorkflowDir, "comfyui-workflows", "", "directory with charsheet.json, keyframe.json, keyframe_ref.json (and panel_dual.json for rm2v manga -comfyui-dual) replacing the built-in workflows")
	fs.DurationVar(&f.comfy.Timeout, "comfyui-timeout", 10*time.Minute, "longest wait for one picture, queue included")
}

func (f *imageFlags) build(log *slog.Logger) (ports.ImageGenerator, error) {
	f.comfy.Logger = log
	return newImages(f.provider, f.comfy)
}

// newImages picks the image generator. The fake is the default so that
// make demo and CI need no GPU and no server.
func newImages(name string, comfy comfyui.Config) (ports.ImageGenerator, error) {
	switch name {
	case "fake":
		return fake.Images{}, nil
	case "comfyui":
		c, err := comfyui.New(comfy)
		if err != nil {
			return nil, fmt.Errorf("-image comfyui: %w", err)
		}
		return c, nil
	default:
		return nil, fmt.Errorf("-image: unknown generator %q (want fake or comfyui)", name)
	}
}

// llmSteps picks the StoryAnalyzer and Screenwriter. Real LLM calls cost
// money, so they are opt-in by flag: a key in the environment alone never
// switches them on.
func llmSteps(provider, model string, log *slog.Logger) (ports.StoryAnalyzer, ports.Screenwriter, error) {
	switch provider {
	case "fake":
		return fake.Analyzer{}, fake.Screenwriter{}, nil
	case "anthropic":
		api, err := claudeAPI("-llm", model, log)
		if err != nil {
			return nil, nil, err
		}
		analyzer, err := anthropic.NewAnalyzer(api)
		if err != nil {
			return nil, nil, fmt.Errorf("configure story analyzer: %w", err)
		}
		writer, err := anthropic.NewScreenwriter(api)
		if err != nil {
			return nil, nil, fmt.Errorf("configure screenwriter: %w", err)
		}
		return analyzer, writer, nil
	}
	return nil, nil, fmt.Errorf("unknown -llm %q: want fake or anthropic", provider)
}

// claudeAPI is the Claude client for the flag that asked for it.
func claudeAPI(flagName, model string, log *slog.Logger) (*anthropic.Client, error) {
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("%s anthropic needs the ANTHROPIC_API_KEY environment variable", flagName)
	}
	api, err := anthropic.New(anthropic.Config{APIKey: key, Model: model, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("configure Claude API: %w", err)
	}
	return api, nil
}

type ttsFlags struct {
	provider, url, model string
	usdPer1K             float64
}

// build picks the SpeechSynth. Misconfiguration fails here, before any
// provider is called. Like the LLM, real TTS is opt-in by flag: a key in
// the environment alone never switches it on.
func (f ttsFlags) build(log *slog.Logger) (ports.SpeechSynth, error) {
	switch f.provider {
	case "fake":
		return fake.Speech{}, nil
	case "qwen":
		if err := ttskit.CheckPrice(f.usdPer1K); err != nil {
			return nil, fmt.Errorf("-tts-usd-per-1k-chars: %w", err)
		}
		q := qwentts.New(f.url)
		if f.model != "" {
			q.Model = f.model
		}
		q.USDPer1KChars = f.usdPer1K
		q.Logger = log
		return q, nil
	case "elevenlabs":
		e, err := elevenlabs.New(os.Getenv("ELEVENLABS_API_KEY"), f.model, f.usdPer1K)
		if err != nil {
			return nil, fmt.Errorf("-tts elevenlabs: %w", err)
		}
		e.Logger = log
		return e, nil
	}
	return nil, fmt.Errorf("-tts %q: want fake, qwen or elevenlabs", f.provider)
}

// loadCast reads the project's voice cast; no file means nobody is cast.
func loadCast(path string) (domain.VoiceCast, error) {
	var cast domain.VoiceCast
	if path == "" {
		return cast, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cast, fmt.Errorf("read voices: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cast); err != nil {
		return cast, fmt.Errorf("parse voices %s: %w", path, err)
	}
	return cast, nil
}
