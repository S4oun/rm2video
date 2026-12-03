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
// the ffmpeg on PATH from those stills, clips and the voice-over
// (docs/adr/0015-ffmpeg-assembler.md), written to
// <out>/projects/<id>/chapter-NNN.mp4. -music lays your own track under it,
// ducked under the voice (docs/adr/0017-assembler-motion-clips-music.md).
// Subtitles for the same line timings are written next to it as
// chapter-NNN.srt (docs/adr/0016-chapter-srt.md).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "rm2v:", err)
		os.Exit(1)
	}
}

func run() error {
	in := flag.String("in", "", "path to a ranobe .txt file")
	out := flag.String("out", "out", "output directory for assets and project files")
	chapter := flag.Int("chapter", 1, "chapter index to render")
	mode := flag.String("mode", string(domain.ModeDramatization), "recap | dramatization")
	style := flag.String("style", "modern seinen anime, clean line art", "visual style prompt")
	rights := flag.String("rights", "", "required: basis for adapting the source: own | licensed | public_domain")
	aspect := flag.String("aspect", string(domain.AspectVertical), "frame format: 9:16 | 16:9 | 1:1")
	maxUSD := flag.Float64("max-usd", 1, "spending limit for this run in USD; cache hits are free")
	imageProvider := flag.String("image", "fake", "image generator: fake | comfyui")
	musicPath := flag.String("music", "", "optional audio file laid under the whole chapter and ducked under the voice; its rights are yours")
	var comfy comfyui.Config
	flag.StringVar(&comfy.URL, "comfyui-url", "http://127.0.0.1:8188", "ComfyUI server for -image comfyui")
	flag.StringVar(&comfy.Checkpoint, "comfyui-checkpoint", "", "checkpoint file in ComfyUI models/checkpoints; required for -image comfyui")
	flag.StringVar(&comfy.WorkflowDir, "comfyui-workflows", "", "directory with charsheet.json, keyframe.json, keyframe_ref.json replacing the built-in workflows")
	flag.DurationVar(&comfy.Timeout, "comfyui-timeout", 10*time.Minute, "longest wait for one picture, queue included")
	targetSec := flag.Float64("target-sec", 60,
		"intended video length of the chapter in seconds: given to the screenwriter, and a chapter that voices longer than it by over 10% is not drawn; 0 disables both")
	acceptLength := flag.Bool("accept-length", false,
		"render a chapter that voices more than 10% past -target-sec; the script and speech come from the cache")
	llmProvider := flag.String("llm", "fake", "LLM for the story bible and scenes: fake | anthropic (key from $ANTHROPIC_API_KEY)")
	llmModel := flag.String("llm-model", anthropic.DefaultModel, "Claude model for -llm anthropic")
	voices := flag.String("voices", "", `voice cast file: {"narrator": "<voice>", "characters": {"<character id>": "<voice>"}}`)
	var tf ttsFlags
	flag.StringVar(&tf.provider, "tts", "fake", "speech provider: fake | qwen | elevenlabs (key from $ELEVENLABS_API_KEY)")
	flag.StringVar(&tf.url, "tts-url", "http://127.0.0.1:8090", "qwen: address of the local TTS worker")
	flag.StringVar(&tf.model, "tts-model", "", "model id; qwen: must be the model the worker loaded")
	flag.Float64Var(&tf.usdPer1K, "tts-usd-per-1k-chars", 0,
		"price per 1000 characters for the budget; qwen: your GPU cost (default 0); elevenlabs: required, what your plan bills, at least the list price")
	flag.Parse()

	images, err := newImages(*imageProvider, comfy)
	if err != nil {
		return err
	}
	assembler, err := ffmpeg.New()
	if err != nil {
		return err
	}
	speech, err := tf.build()
	if err != nil {
		return err
	}
	cast, err := loadCast(*voices)
	if err != nil {
		return err
	}

	music, err := loadMusic(*musicPath)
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
	analyzer, writer, err := llmSteps(*llmProvider, *llmModel)
	if err != nil {
		return err
	}
	// Phase 0 wiring: fake providers unless a real one was chosen by flag.
	p := &app.Pipeline{
		Analyzer:  analyzer,
		Writer:    writer,
		Images:    images,
		Video:     app.NewVideoRouter(fake.Video{}),
		Speech:    speech,
		Assembler: assembler,
		Store:     store,
		Repo:      store,
		Style:     *style,
		MaxUSD:    *maxUSD,
		Runs:      store,
		Clock:     sysclock.Clock{},

		TargetSec:    *targetSec,
		AcceptLength: *acceptLength,
		Music:        music,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	res, err := p.RunChapter(ctx, proj, *chapter)
	if err != nil {
		if res.RunID != "" {
			fmt.Fprintf(os.Stderr, "rm2v: run recorded in %s\n",
				filepath.Join(*out, "projects", proj.ID, "runs", res.RunID+".json"))
		}
		if spent := res.Ledger.Total(); spent > 0 {
			fmt.Fprintf(os.Stderr, "rm2v: spent $%.4f of the $%.4f limit before stopping\n", spent, *maxUSD)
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
				"\nrm2v: to render it as it is, rerun with the same flags plus -accept-length: the script and speech come from the cache"+
				"\nrm2v: changing -target-sec asks the screenwriter for a new script, which is paid again\n",
				res.Runtime.TotalSec, res.Runtime.TargetSec)
		}
		if errors.Is(err, domain.ErrRightsRequired) {
			fmt.Fprintln(os.Stderr, "rm2v: pass -rights own | licensed | public_domain; nothing was sent to providers")
		}
		if errors.Is(err, ports.ErrContentPolicy) {
			fmt.Fprintln(os.Stderr, "rm2v: the provider declined the content; retrying the same input will not help")
		}
		return fmt.Errorf("run chapter %d: %w", *chapter, err)
	}

	base := chapterBase(*out, proj.ID, *chapter)
	videoPath, err := writeVideo(ctx, store, base, res.VideoKey)
	if err != nil {
		return err
	}
	srtPath, err := writeSubtitles(base, domain.ChapterSRT(res.Scenes))
	if err != nil {
		return err
	}
	llmFirstTry, llmCalls := res.Ledger.FirstTry(app.StepBible, app.StepScenes)
	summary := map[string]any{
		"project":    res.Project.ID,
		"run":        res.RunID,
		"chapter":    *chapter,
		"characters": len(res.Project.Bible.Characters),
		"scenes":     len(res.Scenes),
		"spent_usd":  res.Ledger.Total(),
		"total_sec":  res.Runtime.TotalSec,
		"target_sec": res.Runtime.TargetSec,
		"limit_usd":  *maxUSD,
		"cache_hits": res.Ledger.CacheHits(),
		"steps":      len(res.Ledger.Entries),
		"video":      videoPath,
		"subtitles":  srtPath,
		"llm":        *llmProvider,
		// LLM calls made in this run and how many were accepted on the
		// first attempt (phase 0 criterion; the ledger has every attempt).
		"llm_calls":     llmCalls,
		"llm_first_try": llmFirstTry,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(summary); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	return nil
}

// chapterBase is where a chapter's video and subtitles go, without the
// extension: <out>/projects/<id>/chapter-NNN, next to the chapter's
// scenes file, so a second chapter does not overwrite the first.
func chapterBase(out, projectID string, chapter int) string {
	return filepath.Join(out, "projects", projectID, fmt.Sprintf("chapter-%03d", chapter))
}

// loadMusic reads the -music track; no flag means no bed. The file is
// passed to the assembler as is: ffmpeg decides whether it can read it.
func loadMusic(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read -music: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("read -music: %s is empty", path)
	}
	return data, nil
}

// writeVideo copies the assembled mp4 out of the store to <base>.mp4, next
// to the run the user just asked for. The store copy stays the cache.
func writeVideo(ctx context.Context, store ports.AssetStore, base, key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("assemble: pipeline returned no video")
	}
	data, err := store.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read assembled video: %w", err)
	}
	path := base + ".mp4"
	if err := writeAtomic(path, data); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// writeSubtitles writes the chapter SRT next to the mp4. The string is
// domain.ChapterSRT of the scenes just assembled, so the cues use the line
// timings the voice and the video already use.
func writeSubtitles(base, srt string) (string, error) {
	path := base + ".srt"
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
func llmSteps(provider, model string) (ports.StoryAnalyzer, ports.Screenwriter, error) {
	switch provider {
	case "fake":
		return fake.Analyzer{}, fake.Screenwriter{}, nil
	case "anthropic":
		key := os.Getenv("ANTHROPIC_API_KEY")
		if key == "" {
			return nil, nil, errors.New("-llm anthropic needs the ANTHROPIC_API_KEY environment variable")
		}
		api, err := anthropic.New(anthropic.Config{APIKey: key, Model: model})
		if err != nil {
			return nil, nil, fmt.Errorf("configure Claude API: %w", err)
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

type ttsFlags struct {
	provider, url, model string
	usdPer1K             float64
}

// build picks the SpeechSynth. Misconfiguration fails here, before any
// provider is called. Like the LLM, real TTS is opt-in by flag: a key in
// the environment alone never switches it on.
func (f ttsFlags) build() (ports.SpeechSynth, error) {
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
		return q, nil
	case "elevenlabs":
		e, err := elevenlabs.New(os.Getenv("ELEVENLABS_API_KEY"), f.model, f.usdPer1K)
		if err != nil {
			return nil, fmt.Errorf("-tts elevenlabs: %w", err)
		}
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
