// Package refcrop implements ports.RefCropper by running rm2v-refcrop, the
// portrait finder of workers/ml (rm2v_ml/ref_crop.py), as a local process: one
// run per picture. See docs/adr/0020-story-to-manga.md.
package refcrop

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
	"strings"
	"time"

	"rm2video/internal/adapters/logkit"
	"rm2video/internal/adapters/prockit"
	"rm2video/internal/ports"
)

const (
	// DefaultBin is the console script the workers/ml package installs.
	DefaultBin = "rm2v-refcrop"

	// module is what a Python interpreter runs.
	module = "rm2v_ml.ref_crop"

	// Settings of the tool, passed explicitly because they are in the name.
	size     = "512"
	minScore = "0.55"
	// Two crops are enough to tell one head from several.
	maxCrops = "2"

	// name is part of the cache key. Bump the version when the crop changes
	// for the same picture: here or in ref_crop.py.
	name = "rm2v-refcrop/v1/" + size + "/" + minScore

	probeTimeout = 30 * time.Second
	cropTimeout  = 2 * time.Minute // seconds for a usual picture
)

// Config configures a Cropper.
type Config struct {
	// Bin is the rm2v-refcrop executable, a name on PATH or a path; default
	// DefaultBin. A Python interpreter runs it as python -m rm2v_ml.ref_crop.
	Bin    string
	Logger *slog.Logger // nil means no logging
}

// Cropper is an rm2v-refcrop-backed RefCropper.
type Cropper struct {
	command []string // executable and the arguments before our own
	run     prockit.Runner
	timeout time.Duration
	log     *slog.Logger
}

var _ ports.RefCropper = (*Cropper)(nil)

// New finds the executable and tries it with --help. If there is none, the
// error matches exec.ErrNotFound or, for a path, os.ErrNotExist.
func New(ctx context.Context, cfg Config) (*Cropper, error) {
	bin := cmp.Or(cfg.Bin, DefaultBin)
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("rm2v-refcrop: %q not found; install it with pip install -e workers/ml: %w", bin, err)
	}
	c := &Cropper{command: []string{path}, run: prockit.Run, timeout: cropTimeout, log: logkit.OrDiscard(cfg.Logger)}
	if prockit.IsPython(path) {
		c.command = append(c.command, "-m", module)
	}
	if _, err := c.start(ctx, probeTimeout, "--help"); err != nil {
		return nil, fmt.Errorf("rm2v-refcrop: %s --help failed; install it with pip install -e workers/ml: %w", strings.Join(c.command, " "), err)
	}
	return c, nil
}

// Name identifies the tool and its settings.
func (c *Cropper) Name() string { return name }

// EstimateCrop is exact: a local process sends no bill.
func (c *Cropper) EstimateCrop(context.Context, ports.CropRequest) (float64, error) { return 0, nil }

// start runs the tool and returns an error unless it succeeded.
func (c *Cropper) start(parent context.Context, timeout time.Duration, args ...string) (prockit.Result, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	res, err := c.run(ctx, prockit.Cmd{
		Bin: c.command[0], Args: append(slices.Clone(c.command[1:]), args...),
		Env: append(os.Environ(), "PYTHONIOENCODING=utf-8"),
	})
	switch {
	case parent.Err() != nil:
		return res, parent.Err()
	case ctx.Err() != nil:
		return res, fmt.Errorf("did not finish in %s: %w", timeout, ctx.Err())
	case err != nil:
		return res, ports.HideFromLog(fmt.Errorf("run %s: %w", c.command[0], err), "the program did not run")
	case res.ExitCode != 0:
		code := fmt.Sprintf("exit code %d", res.ExitCode)
		return res, ports.HideFromLog(errors.New(code+": "+cmp.Or(prockit.Tail(res.Stderr), "no error output")), code)
	}
	return res, nil
}

// fileError keeps the path, which has the name of the user in it, out of the
// log.
func fileError(what string, err error) error {
	return ports.HideFromLog(fmt.Errorf("%s: %w", what, err), what+": "+prockit.WithoutPath(err).Error())
}

// manifest is what of manifest.json is read, see ref_crop.py.
type manifest struct {
	Sources []struct {
		Crops []struct {
			File   string `json:"file"`
			Method string `json:"method"` // "face", or "fallback" if no head was found
		} `json:"crops"`
	} `json:"sources"`
}

// Crop looks for heads in one picture.
func (c *Cropper) Crop(ctx context.Context, req ports.CropRequest) (ports.Portrait, error) {
	out, err := c.crop(ctx, req)
	if err != nil {
		return ports.Portrait{}, fmt.Errorf("rm2v-refcrop: %w", err)
	}
	return out, nil
}

func (c *Cropper) crop(ctx context.Context, req ports.CropRequest) (ports.Portrait, error) {
	if err := ctx.Err(); err != nil {
		return ports.Portrait{}, err
	}
	dir, err := os.MkdirTemp("", "rm2v-refcrop-")
	if err != nil {
		return ports.Portrait{}, fileError("temp dir", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			c.log.LogAttrs(ctx, slog.LevelWarn, "temp dir not removed", slog.String("provider", name), slog.Any("error", prockit.WithoutPath(err)))
		}
	}()
	// The tool tells the format by the content of the file.
	source, outDir := filepath.Join(dir, "source.img"), filepath.Join(dir, "out")
	if err := os.WriteFile(source, req.Image, 0o600); err != nil {
		return ports.Portrait{}, fileError("write picture", err)
	}
	start := time.Now()
	res, err := c.start(ctx, c.timeout, source, "--out", outDir, "--size", size, "--max-crops", maxCrops, "--min-score", minScore)
	c.log.LogAttrs(ctx, slog.LevelDebug, "rm2v-refcrop exited", slog.String("provider", name),
		slog.Duration("duration", time.Since(start)), slog.Int("exit_code", res.ExitCode))
	if err != nil {
		return ports.Portrait{}, err
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "manifest.json"))
	if err != nil {
		return ports.Portrait{}, fileError("read manifest", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ports.Portrait{}, fmt.Errorf("decode manifest: %w", err)
	}
	if len(m.Sources) != 1 {
		return ports.Portrait{}, fmt.Errorf("the manifest has %d pictures, want 1", len(m.Sources))
	}
	portrait := ports.Portrait{Generated: ports.Generated{Provider: name}}
	file := ""
	for _, crop := range m.Sources[0].Crops {
		if crop.Method == "face" {
			portrait.Faces++
			file = crop.File
		}
	}
	if portrait.Faces != 1 {
		return portrait, nil
	}
	if !filepath.IsLocal(file) {
		return ports.Portrait{}, errors.New("the manifest names a file outside the output folder")
	}
	data, err := os.ReadFile(filepath.Join(outDir, file))
	if err != nil {
		return ports.Portrait{}, fileError("read crop", err)
	}
	// Decoded in full: a cut-off file has a good header.
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return ports.Portrait{}, fmt.Errorf("the crop is not a readable PNG: %w", err)
	}
	portrait.Data, portrait.ContentType = data, "image/png"
	return portrait, nil
}
