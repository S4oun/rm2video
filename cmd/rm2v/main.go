// Command rm2v runs the RM2Video pipeline on a ranobe text file.
// It is the composition root: the only place that picks concrete adapters.
//
//	rm2v -in chapter.txt -rights own -out ./out -chapter 1 -mode dramatization -max-usd 1
//
// -rights is required and has no default: the owner of the text states on
// what basis it may be adapted (docs/adr/0007-project-rights.md).
//
// Providers are fakes unless chosen explicitly, so the command runs offline
// by default. -image comfyui draws keyframes and character sheets on a local
// ComfyUI server (docs/comfyui.md).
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
	"time"

	"rm2video/internal/adapters/comfyui"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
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
	var comfy comfyui.Config
	flag.StringVar(&comfy.URL, "comfyui-url", "http://127.0.0.1:8188", "ComfyUI server for -image comfyui")
	flag.StringVar(&comfy.Checkpoint, "comfyui-checkpoint", "", "checkpoint file in ComfyUI models/checkpoints; required for -image comfyui")
	flag.StringVar(&comfy.WorkflowDir, "comfyui-workflows", "", "directory with charsheet.json, keyframe.json, keyframe_ref.json replacing the built-in workflows")
	flag.DurationVar(&comfy.Timeout, "comfyui-timeout", 10*time.Minute, "longest wait for one picture, queue included")
	flag.Parse()

	images, err := newImages(*imageProvider, comfy)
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
	}

	store, err := fsstore.New(*out)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	// Phase 0 wiring: fake providers unless a real one was chosen by flag.
	p := &app.Pipeline{
		Analyzer: fake.Analyzer{},
		Writer:   fake.Screenwriter{},
		Images:   images,
		Video:    app.NewVideoRouter(fake.Video{}),
		Speech:   fake.Speech{},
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
