// Command rm2v runs the RM2Video pipeline on a ranobe text file.
// It is the composition root: the only place that picks concrete adapters.
//
//	rm2v -in chapter.txt -rights own -out ./out -chapter 1 -mode dramatization -max-usd 1
//
// -rights is required and has no default: the owner of the text states on
// what basis it may be adapted (docs/adr/0007-project-rights.md).
//
// -tts picks the speech provider: fake (default, offline), qwen (the local
// Qwen3-TTS worker, see workers/ml) or elevenlabs (needs ELEVENLABS_API_KEY
// and a voice for every speaker in -voices). -voices casts the project's
// voices: {"narrator": "<voice>", "characters": {"char-1": "<voice>"}}.
// See docs/adr/0009-local-tts.md.
//
// -target-sec is the length the chapter's video should have; a chapter that
// voices more than 10% longer is not drawn or animated
// (docs/adr/0008-voice-first.md).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"rm2video/internal/adapters/elevenlabs"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/qwentts"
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
	maxUSD := flag.Float64("max-usd", 1, "spending limit for this run in USD; cache hits are free")
	targetSec := flag.Float64("target-sec", 60, "target length of the chapter video in seconds; 0 disables the check")
	voices := flag.String("voices", "", `voice cast file: {"narrator": "<voice>", "characters": {"<character id>": "<voice>"}}`)
	var tf ttsFlags
	flag.StringVar(&tf.provider, "tts", "fake", "speech provider: fake | qwen | elevenlabs")
	flag.StringVar(&tf.url, "tts-url", "http://127.0.0.1:8090", "qwen: address of the local TTS worker")
	flag.StringVar(&tf.model, "tts-model", "", "model id; qwen: must be the model the worker loaded")
	flag.Float64Var(&tf.usdPer1K, "tts-usd-per-1k-chars", 0,
		"price per 1000 characters for the budget; qwen: your GPU cost (default 0); elevenlabs: at least the list price (default)")
	flag.Parse()

	speech, err := tf.build()
	if err != nil {
		return err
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
		Chapters: ingest.SplitChapters(id, string(text)),
		Voices:   cast,
		// The target is checked once the chapter is voiced; see Result.Runtime.
		TargetSec: *targetSec,
	}

	store, err := fsstore.New(*out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	// Phase 0 wiring: fake providers. Real adapters replace these one by one.
	p := &app.Pipeline{
		Analyzer: fake.Analyzer{},
		Writer:   fake.Screenwriter{},
		Images:   fake.Images{},
		Video:    app.NewVideoRouter(fake.Video{}),
		Speech:   speech,
		Store:    store,
		Repo:     store,
		Style:    *style,
		MaxUSD:   *maxUSD,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	res, err := p.RunChapter(ctx, proj, *chapter)
	if err != nil {
		if spent := res.Ledger.Total(); spent > 0 {
			fmt.Fprintf(os.Stderr, "rm2v: spent $%.4f of the $%.4f limit before stopping\n", spent, *maxUSD)
		}
		if errors.Is(err, app.ErrBudgetExceeded) {
			fmt.Fprintln(os.Stderr, "rm2v: paid assets are cached; rerun with a higher -max-usd to pay only for the rest")
		}
		if errors.Is(err, domain.ErrOverTarget) {
			fmt.Fprintln(os.Stderr, "rm2v: speech is cached; shorten the script or raise -target-sec, then rerun")
		}
		if errors.Is(err, domain.ErrRightsRequired) {
			fmt.Fprintln(os.Stderr, "rm2v: pass -rights own | licensed | public_domain; nothing was sent to providers")
		}
		return fmt.Errorf("run chapter %d: %w", *chapter, err)
	}

	summary := map[string]any{
		"project":    res.Project.ID,
		"chapter":    *chapter,
		"characters": len(res.Project.Bible.Characters),
		"scenes":     len(res.Scenes),
		"spent_usd":  res.Ledger.Total(),
		"total_sec":  res.Runtime.TotalSec,
		"target_sec": res.Runtime.TargetSec,
		"limit_usd":  *maxUSD,
		"cache_hits": res.Ledger.CacheHits(),
		"steps":      len(res.Ledger.Entries),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(summary); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}
	return nil
}

type ttsFlags struct {
	provider, url, model string
	usdPer1K             float64
}

// build picks the SpeechSynth. Misconfiguration fails here, before any
// provider is called.
func (f ttsFlags) build() (ports.SpeechSynth, error) {
	switch f.provider {
	case "fake":
		return fake.Speech{}, nil
	case "qwen":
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
