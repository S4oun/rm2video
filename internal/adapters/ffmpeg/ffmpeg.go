// Package ffmpeg assembles a chapter's stills, clips, voice and music into
// one mp4 by running the system ffmpeg binary. It links nothing: no cgo,
// no libav. See docs/adr/0015-ffmpeg-assembler.md and
// docs/adr/0017-assembler-motion-clips-music.md.
package ffmpeg

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// provider is the recipe: a slow zoom over each still, each clip cut or
// held to its shot length, all fitted to the project's frame; voice at its
// timings over an optional music bed ducked under it; H.264 yuv420p, AAC
// stereo. Bump it when the file changes for the same inputs, so an old
// cache entry is not served. v1 ("ffmpeg/still-aac-v1") held stills still.
const provider = "ffmpeg/motion-duck-v2"

// Recipe constants. They are part of the recipe name, not of the request:
// changing one changes the file, so it bumps provider.
const (
	fps = 30
	// zoomSpan is how far a still zooms over its shot: 8% of the frame.
	zoomSpan = 0.08
	// superSample is how much a still is enlarged before zoompan, whose
	// crop moves in whole source pixels: at 2x a step is half an output
	// pixel, so the zoom does not visibly jitter.
	superSample = 2
	// musicGain is the bed's level before ducking, about -10 dB.
	musicGain = 0.316
	// musicFadeSec fades the bed out at the end of the chapter.
	musicFadeSec = 1.5
)

// Assembler is the local ffmpeg. Bin is the executable; empty means
// "ffmpeg" on PATH.
type Assembler struct {
	Bin string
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

// Assemble writes one mp4 in the project's frame format. A shot with a Clip
// plays it, cut or held on its last frame to DurationSec; a shot without
// one zooms slowly over its Image for DurationSec. Each line's WAV starts
// at StartSec within its shot; Music, if any, loops under the whole
// chapter and is ducked under the voice. The file lasts as long as the
// shots do.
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

	in, err := writeInputs(dir, req)
	if err != nil {
		return ports.Generated{}, err
	}
	outPath := filepath.Join(dir, "chapter.mp4")
	cmd := exec.CommandContext(ctx, bin, commandArgs(w, h, in, outPath)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
	clip bool // path is a video, not a still
}

type lineIn struct {
	path  string
	delay float64 // seconds from the start of the chapter
}

// inputs is a chapter written to disk: the files ffmpeg reads, in order.
type inputs struct {
	shots []shotIn
	lines []lineIn
	music string // empty: no bed
	total float64
}

func writeInputs(dir string, req ports.AssembleRequest) (inputs, error) {
	var in inputs
	for i, s := range req.Shots {
		shot := shotIn{path: filepath.Join(dir, fmt.Sprintf("shot-%02d.png", i)), dur: s.DurationSec}
		data := s.Image
		if len(s.Clip) > 0 {
			shot = shotIn{path: filepath.Join(dir, fmt.Sprintf("clip-%02d.mp4", i)), dur: s.DurationSec, clip: true}
			data = s.Clip
		}
		if err := os.WriteFile(shot.path, data, 0o600); err != nil {
			return inputs{}, fmt.Errorf("ffmpeg: write shot %s: %w", s.ID, err)
		}
		in.shots = append(in.shots, shot)
		for j, l := range s.Lines {
			p := filepath.Join(dir, fmt.Sprintf("line-%02d-%02d.wav", i, j))
			if err := os.WriteFile(p, l.Audio, 0o600); err != nil {
				return inputs{}, fmt.Errorf("ffmpeg: write audio: %w", err)
			}
			in.lines = append(in.lines, lineIn{path: p, delay: in.total + l.StartSec})
		}
		in.total += s.DurationSec
	}
	if len(req.Music) > 0 {
		in.music = filepath.Join(dir, "music")
		if err := os.WriteFile(in.music, req.Music, 0o600); err != nil {
			return inputs{}, fmt.Errorf("ffmpeg: write music: %w", err)
		}
	}
	return in, nil
}

// commandArgs lists the inputs in the order filterGraph indexes them:
// shots, then voice lines (or one silence source if there are none), then
// the music bed.
func commandArgs(w, h int, in inputs, outPath string) []string {
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	for _, s := range in.shots {
		if s.clip {
			args = append(args, "-i", s.path)
			continue
		}
		args = append(args, "-loop", "1", "-framerate", strconv.Itoa(fps), "-t", sec(s.dur), "-i", s.path)
	}
	for _, l := range in.lines {
		args = append(args, "-i", l.path)
	}
	if len(in.lines) == 0 {
		args = append(args, "-f", "lavfi", "-t", sec(in.total), "-i", "anullsrc=r=48000:cl=stereo")
	}
	if in.music != "" {
		args = append(args, "-stream_loop", "-1", "-i", in.music)
	}
	args = append(args,
		"-filter_complex", filterGraph(w, h, in),
		"-map", "[v]", "-map", "[a]",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p", "-r", strconv.Itoa(fps),
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "160k",
		"-t", sec(in.total),
		"-movflags", "+faststart",
		outPath,
	)
	return args
}

// filterGraph builds one video chain per shot and concatenates them, then
// lays every voice line at its chapter offset and, with music, mixes in the
// bed ducked under that voice. With no lines it still emits an AAC track,
// so the file always has audio. amix normalize is off: the default would
// fade the voices out.
func filterGraph(w, h int, in inputs) string {
	var b strings.Builder
	for i, s := range in.shots {
		if s.clip {
			clipChain(&b, i, w, h, s.dur)
		} else {
			stillChain(&b, i, w, h, s.dur)
		}
	}
	for i := range in.shots {
		fmt.Fprintf(&b, "[v%d]", i)
	}
	fmt.Fprintf(&b, "concat=n=%d:v=1:a=0[v];", len(in.shots))

	voice := "[a]"
	if in.music != "" {
		voice = "[voice]"
	}
	voiceChain(&b, len(in.shots), in.lines, in.total, voice)
	if in.music != "" {
		musicIndex := len(in.shots) + max(len(in.lines), 1)
		duckChain(&b, musicIndex, in.total)
	}
	return b.String()
}

// stillChain fits the picture to the frame at superSample size and zooms
// over it for the whole shot: even shots in, odd shots out, so two
// neighbours do not repeat one move.
func stillChain(b *strings.Builder, i, w, h int, dur float64) {
	frames := max(int(math.Round(dur*fps)), 1)
	steps := max(frames-1, 1)
	zoom := fmt.Sprintf("1+%g*on/%d", zoomSpan, steps)
	if i%2 == 1 {
		zoom = fmt.Sprintf("%g-%g*on/%d", 1+zoomSpan, zoomSpan, steps)
	}
	sw, sh := w*superSample, h*superSample
	fmt.Fprintf(b, "[%d:v]scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,setsar=1,"+
		"zoompan=z=%s:x=iw/2-(iw/zoom/2):y=ih/2-(ih/zoom/2):d=1:s=%dx%d:fps=%d,"+
		"setsar=1,format=yuv420p,trim=duration=%s,setpts=PTS-STARTPTS[v%d];",
		i, sw, sh, sw, sh, zoom, w, h, fps, sec(dur), i)
}

// clipChain fits the clip to the frame and makes it last exactly the shot:
// a longer clip is cut, a shorter one holds its last frame. The clip's own
// audio is dropped; the shot's voice comes from the lines.
func clipChain(b *strings.Builder, i, w, h int, dur float64) {
	fmt.Fprintf(b, "[%d:v]scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,setsar=1,"+
		"fps=%d,format=yuv420p,setpts=PTS-STARTPTS,tpad=stop_mode=clone:stop_duration=%s,trim=duration=%s,setpts=PTS-STARTPTS[v%d];",
		i, w, h, w, h, fps, sec(dur), sec(dur), i)
}

// voiceChain mixes the lines at their delays into one stereo track exactly
// total long, labelled out.
func voiceChain(b *strings.Builder, first int, lines []lineIn, total float64, out string) {
	totalS := sec(total)
	line := func(index int, delay float64) {
		fmt.Fprintf(b, "[%d:a]aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo,adelay=%d:all=1",
			first+index, delayMS(delay))
	}
	switch len(lines) {
	case 0:
		fmt.Fprintf(b, "[%d:a]apad,atrim=0:%s,asetpts=PTS-STARTPTS%s", first, totalS, out)
	case 1:
		line(0, lines[0].delay)
		fmt.Fprintf(b, ",apad,atrim=0:%s,asetpts=PTS-STARTPTS%s", totalS, out)
	default:
		for i, l := range lines {
			line(i, l.delay)
			fmt.Fprintf(b, "[a%d];", i)
		}
		for i := range lines {
			fmt.Fprintf(b, "[a%d]", i)
		}
		fmt.Fprintf(b, "amix=inputs=%d:duration=longest:dropout_transition=0:normalize=0,apad,atrim=0:%s,asetpts=PTS-STARTPTS%s",
			len(lines), totalS, out)
	}
}

// duckChain loops the bed to the chapter, lowers it, fades it out at the
// end, compresses it whenever [voice] speaks and mixes the two into [a].
// The limiter catches the first milliseconds of a phrase, before the
// compressor has pulled the bed down, so a loud line does not clip.
func duckChain(b *strings.Builder, music int, total float64) {
	fade := math.Min(musicFadeSec, total/2)
	fmt.Fprintf(b, ";[%d:a]aresample=48000,aformat=sample_fmts=fltp:channel_layouts=stereo,atrim=0:%s,asetpts=PTS-STARTPTS,"+
		"volume=%g,afade=t=out:st=%s:d=%s[bed];",
		music, sec(total), musicGain, sec(total-fade), sec(fade))
	b.WriteString("[voice]asplit=2[vmain][vkey];")
	b.WriteString("[bed][vkey]sidechaincompress=threshold=0.02:ratio=8:attack=20:release=400[ducked];")
	fmt.Fprintf(b, "[vmain][ducked]amix=inputs=2:duration=first:dropout_transition=0:normalize=0,alimiter=limit=0.95:level=0,atrim=0:%s,asetpts=PTS-STARTPTS[a]",
		sec(total))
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
