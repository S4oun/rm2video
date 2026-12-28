// Package ffmpeg assembles a chapter's stills and voice into one mp4 by
// running the system ffmpeg binary. It links nothing: no cgo, no libav.
package ffmpeg

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"rm2video/internal/adapters/logkit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// provider is the recipe: each still held for its shot length, scaled to
// the project's frame, H.264 yuv420p, AAC. Bump it when the file changes
// for the same inputs, so an old cache entry is not served.
const provider = "ffmpeg/still-aac-v1"

// Assembler is the local ffmpeg. Bin is the executable; empty means
// "ffmpeg" on PATH. Logger gets one record per encode; nil means no logging.
type Assembler struct {
	Bin    string
	Logger *slog.Logger
}

// New resolves ffmpeg on PATH. A missing binary is an error here, before
// a run spends anything on pictures: install ffmpeg and retry.
func New() (Assembler, error) {
	a := Assembler{}
	path, err := a.lookPath()
	if err != nil {
		return Assembler{}, err
	}
	return Assembler{Bin: path}, nil
}

func (Assembler) Name() string { return provider }

// EstimateAssemble is exact: a local encode sends no bill.
func (Assembler) EstimateAssemble(context.Context, ports.AssembleRequest) (float64, error) {
	return 0, nil
}

// Assemble writes one vertical (or otherwise aspect-correct) mp4. Each
// shot's picture is held for DurationSec; each line's WAV starts at
// StartSec within its shot. The file lasts as long as the shots do.
func (a Assembler) Assemble(ctx context.Context, req ports.AssembleRequest) (ports.Generated, error) {
	if err := ctx.Err(); err != nil {
		return ports.Generated{}, fmt.Errorf("ffmpeg: %w", err)
	}
	w, h, err := frameSize(req.Aspect)
	if err != nil {
		return ports.Generated{}, err
	}
	if err := validate(req); err != nil {
		return ports.Generated{}, err
	}
	bin, err := a.lookPath()
	if err != nil {
		return ports.Generated{}, err
	}

	dir, err := os.MkdirTemp("", "rm2v-ffmpeg-")
	if err != nil {
		return ports.Generated{}, fmt.Errorf("ffmpeg: temp dir: %w", err)
	}
	// The mp4 is read back before return; a leftover temp dir is not the result.
	defer func() { _ = os.RemoveAll(dir) }()

	shots, lines, total, err := writeInputs(dir, req)
	if err != nil {
		return ports.Generated{}, err
	}
	outPath := filepath.Join(dir, "chapter.mp4")
	cmd := exec.CommandContext(ctx, bin, commandArgs(w, h, total, shots, lines, outPath)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	start := time.Now()
	err = cmd.Run()
	logkit.OrDiscard(a.Logger).LogAttrs(ctx, slog.LevelDebug, "ffmpeg exited",
		slog.String("provider", provider), slog.Duration("duration", time.Since(start)),
		slog.Int("exit_code", cmd.ProcessState.ExitCode()),
		slog.Int("shots", len(shots)), slog.Int("lines", len(lines)), slog.Float64("video_sec", total))
	if err != nil {
		if ctx.Err() != nil {
			return ports.Generated{}, fmt.Errorf("ffmpeg: %w", ctx.Err())
		}
		return ports.Generated{}, fmt.Errorf("ffmpeg: encode: %w: %s", err, tail(stderr.String()))
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("ffmpeg: read output: %w", err)
	}
	return ports.Generated{
		Data: data, ContentType: "video/mp4", Provider: provider, CostUSD: 0,
	}, nil
}

func (a Assembler) lookPath() (string, error) {
	name := a.Bin
	if name == "" {
		name = "ffmpeg"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("ffmpeg: %q not found on PATH; install ffmpeg to assemble the chapter video", name)
	}
	return path, nil
}

// frameSize is the master the file is scaled to. 1080x1920 is the vertical
// 9:16 frame the fake keyframes already have; other formats get their own
// even size so yuv420p can encode them.
func frameSize(aspect domain.AspectRatio) (int, int, error) {
	switch aspect {
	case domain.AspectVertical:
		return 1080, 1920, nil
	case domain.AspectHorizontal:
		return 1920, 1080, nil
	case domain.AspectSquare:
		return 1080, 1080, nil
	default:
		return 0, 0, fmt.Errorf("ffmpeg: unknown frame format %q", aspect)
	}
}

func validate(req ports.AssembleRequest) error {
	if len(req.Shots) == 0 {
		return fmt.Errorf("ffmpeg: no shots to assemble")
	}
	for _, s := range req.Shots {
		if !(s.DurationSec > 0) || math.IsInf(s.DurationSec, 0) {
			return fmt.Errorf("ffmpeg: shot %s: duration must be a positive number of seconds", s.ID)
		}
		if len(s.Image) == 0 {
			return fmt.Errorf("ffmpeg: shot %s: no picture", s.ID)
		}
		for i, l := range s.Lines {
			if len(l.Audio) == 0 {
				return fmt.Errorf("ffmpeg: shot %s: line %d: no audio", s.ID, i+1)
			}
			if l.StartSec < 0 || math.IsNaN(l.StartSec) || math.IsInf(l.StartSec, 0) {
				return fmt.Errorf("ffmpeg: shot %s: line %d: start must be zero or positive", s.ID, i+1)
			}
		}
	}
	return nil
}

type shotIn struct {
	path string
	dur  float64
}

type lineIn struct {
	path  string
	delay float64 // seconds from the start of the chapter
}

func writeInputs(dir string, req ports.AssembleRequest) ([]shotIn, []lineIn, float64, error) {
	var shots []shotIn
	var lines []lineIn
	var at float64
	for i, s := range req.Shots {
		img := filepath.Join(dir, fmt.Sprintf("shot-%02d.png", i))
		if err := os.WriteFile(img, s.Image, 0o600); err != nil {
			return nil, nil, 0, fmt.Errorf("ffmpeg: write picture: %w", err)
		}
		shots = append(shots, shotIn{path: img, dur: s.DurationSec})
		for j, l := range s.Lines {
			p := filepath.Join(dir, fmt.Sprintf("line-%02d-%02d.wav", i, j))
			if err := os.WriteFile(p, l.Audio, 0o600); err != nil {
				return nil, nil, 0, fmt.Errorf("ffmpeg: write audio: %w", err)
			}
			lines = append(lines, lineIn{path: p, delay: at + l.StartSec})
		}
		at += s.DurationSec
	}
	return shots, lines, at, nil
}

func commandArgs(w, h int, total float64, shots []shotIn, lines []lineIn, outPath string) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	for _, s := range shots {
		args = append(args, "-loop", "1", "-framerate", "30", "-t", sec(s.dur), "-i", s.path)
	}
	for _, l := range lines {
		args = append(args, "-i", l.path)
	}
	if len(lines) == 0 {
		args = append(args, "-f", "lavfi", "-t", sec(total), "-i", "anullsrc=r=48000:cl=mono")
	}
	delays := make([]float64, len(lines))
	for i, l := range lines {
		delays[i] = l.delay
	}
	args = append(args,
		"-filter_complex", filterGraph(w, h, len(shots), len(lines), total, delays),
		"-map", "[v]", "-map", "[a]",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "stillimage", "-pix_fmt", "yuv420p", "-r", "30",
		"-c:a", "aac", "-ar", "48000", "-ac", "1", "-b:a", "128k",
		"-t", sec(total),
		"-movflags", "+faststart",
		outPath,
	)
	return args
}

// filterGraph holds each still for the length already limited on its input,
// concatenates them, and lays every voice line at its chapter offset. With
// no lines it still emits an AAC track of silence, so the file always has
// audio. amix normalize is off: the default would fade the voices out.
func filterGraph(w, h, nShots, nLines int, total float64, delays []float64) string {
	var b strings.Builder
	for i := range nShots {
		fmt.Fprintf(&b, "[%d:v]scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,setsar=1,fps=30,format=yuv420p,setpts=PTS-STARTPTS[v%d];",
			i, w, h, w, h, i)
	}
	for i := range nShots {
		fmt.Fprintf(&b, "[v%d]", i)
	}
	fmt.Fprintf(&b, "concat=n=%d:v=1:a=0[v];", nShots)

	totalS := sec(total)
	audio := func(index int, delayMs int) {
		fmt.Fprintf(&b, "[%d:a]aformat=sample_fmts=fltp:channel_layouts=mono,aresample=48000,adelay=%d:all=1",
			nShots+index, delayMs)
	}
	switch nLines {
	case 0:
		fmt.Fprintf(&b, "[%d:a]apad,atrim=0:%s,asetpts=PTS-STARTPTS[a]", nShots, totalS)
	case 1:
		audio(0, delayMS(delays[0]))
		fmt.Fprintf(&b, ",apad,atrim=0:%s,asetpts=PTS-STARTPTS[a]", totalS)
	default:
		for i, d := range delays {
			audio(i, delayMS(d))
			fmt.Fprintf(&b, "[a%d];", i)
		}
		for i := range nLines {
			fmt.Fprintf(&b, "[a%d]", i)
		}
		fmt.Fprintf(&b, "amix=inputs=%d:duration=longest:dropout_transition=0:normalize=0,apad,atrim=0:%s,asetpts=PTS-STARTPTS[a]",
			nLines, totalS)
	}
	return b.String()
}

func sec(d float64) string { return strconv.FormatFloat(d, 'f', 3, 64) }

func delayMS(seconds float64) int { return int(math.Round(seconds * 1000)) }

func tail(s string) string {
	s = strings.TrimSpace(s)
	const max = 500
	if s == "" {
		return "no ffmpeg output"
	}
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}
