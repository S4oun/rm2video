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
// and -tts-voices). See docs/adr/0009-local-tts.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/tts"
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
	var tf ttsFlags
	flag.StringVar(&tf.provider, "tts", "fake", "speech provider: fake | qwen | elevenlabs")
	flag.StringVar(&tf.url, "tts-url", "http://127.0.0.1:8090", "qwen: address of the local TTS worker")
	flag.StringVar(&tf.model, "tts-model", "", "model id; default: the provider's default")
	flag.StringVar(&tf.voices, "tts-voices", "", `voices file {"named": {...}, "pool": [...]}; required for elevenlabs`)
	flag.Float64Var(&tf.usdPerChar, "tts-usd-per-char", 0, "qwen: what a character costs on your GPU, for the budget")
	flag.Parse()

	speech, err := tf.build()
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
	provider, url, model, voices string
	usdPerChar                   float64
}

// build picks the SpeechSynth. Misconfiguration fails here, before any
// provider is called.
func (f ttsFlags) build() (ports.SpeechSynth, error) {
	var voices *tts.Voices
	if f.voices != "" {
		v, err := tts.LoadVoices(f.voices)
		if err != nil {
			return nil, err
		}
		voices = &v
	}
	switch f.provider {
	case "fake":
		return fake.Speech{}, nil
	case "qwen":
		q := tts.NewQwen(f.url)
		if f.model != "" {
			q.Model = f.model
		}
		if voices != nil {
			q.Voices = *voices
		}
		q.USDPerChar = f.usdPerChar
		return q, nil
	case "elevenlabs":
		if voices == nil {
			return nil, fmt.Errorf("-tts elevenlabs needs -tts-voices: ElevenLabs voice ids belong to your account")
		}
		e, err := tts.NewElevenLabs(os.Getenv("ELEVENLABS_API_KEY"), f.model, *voices)
		if err != nil {
			return nil, fmt.Errorf("-tts elevenlabs: %w", err)
		}
		return e, nil
	}
	return nil, fmt.Errorf("-tts %q: want fake, qwen or elevenlabs", f.provider)
}
