package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// The real encode needs both binaries. CI without them skips; the missing
// binary and the rejected request are checked without either.
func requireFFmpeg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not on PATH")
	}
}

func TestAssembleVerticalMaster(t *testing.T) {
	requireFFmpeg(t)

	// Two stills, one of them voiced. The picture is not 1080x1920: the
	// assembler has to scale and pad to the vertical master.
	req := ports.AssembleRequest{
		Aspect: domain.AspectVertical,
		Shots: []ports.AssembleShot{
			{
				ID: "sh1", DurationSec: 1,
				Image: pngBytes(t, color.NRGBA{R: 200, A: 255}),
				Lines: []ports.AssembleLine{{
					StartSec: 0.25,
					Audio:    wavBytes(t, 24000, 0.4),
				}},
			},
			{
				ID: "sh2", DurationSec: 1.5,
				Image: pngBytes(t, color.NRGBA{B: 180, A: 255}),
				Lines: []ports.AssembleLine{{
					StartSec: 0.2,
					Audio:    wavBytes(t, 22050, 0.3),
				}},
			},
		},
	}
	out, err := (Assembler{}).Assemble(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if out.ContentType != "video/mp4" || len(out.Data) < 32 {
		t.Fatalf("got %s, %d bytes", out.ContentType, len(out.Data))
	}
	if got := (Assembler{}).Name(); out.Provider != got {
		t.Errorf("provider %q, want %q", out.Provider, got)
	}
	if est, err := (Assembler{}).EstimateAssemble(context.Background(), req); err != nil || est != 0 {
		t.Fatalf("estimate %v, %v; a local ffmpeg bills nothing", est, err)
	}

	path := t.TempDir() + "/chapter.mp4"
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	probe := ffprobe(t, path)
	var video, audio bool
	for _, s := range probe.Streams {
		switch s.CodecType {
		case "video":
			video = true
			if s.CodecName != "h264" || s.Width != 1080 || s.Height != 1920 || s.PixFmt != "yuv420p" {
				t.Errorf("video stream %+v, want h264 1080x1920 yuv420p", s)
			}
		case "audio":
			audio = true
			if s.CodecName != "aac" || s.Channels != 2 {
				t.Errorf("audio stream %+v, want stereo aac", s)
			}
		}
	}
	if !video || !audio {
		t.Fatalf("streams %+v, want one h264 video and one aac audio", probe.Streams)
	}
	dur, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil {
		t.Fatal(err)
	}
	const want = 2.5
	if math.Abs(dur-want) > 0.05 {
		t.Errorf("duration %v, want %.1f (the sum of the shot timings)", dur, want)
	}
}

func TestAssembleSilentChapterHasAudio(t *testing.T) {
	requireFFmpeg(t)
	out, err := (Assembler{}).Assemble(context.Background(), ports.AssembleRequest{
		Aspect: domain.AspectVertical,
		Shots: []ports.AssembleShot{{
			ID: "quiet", DurationSec: 1, Image: pngBytes(t, color.NRGBA{G: 40, A: 255}),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/quiet.mp4"
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	probe := ffprobe(t, path)
	var audio bool
	for _, s := range probe.Streams {
		if s.CodecType == "audio" && s.CodecName == "aac" {
			audio = true
		}
	}
	if !audio {
		t.Fatalf("a shot with no lines still needs an audio track, got %+v", probe.Streams)
	}
	dur, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(dur-1) > 0.05 {
		t.Errorf("duration %v, want 1s", dur)
	}
}

// TestSRTCueStartsMatchAudioDelays checks the file a player reads against
// the delays writeInputs hands to adelay. Same chapter: several shots, a
// pause between two lines, and a mute shot. writeInputs only stores the
// inputs, so the test does not run ffmpeg.
func TestSRTCueStartsMatchAudioDelays(t *testing.T) {
	first := domain.Shot{
		ID: "a", Tier: domain.TierStillMotion, DurationSec: 4, Status: domain.ShotPlanned,
		Dialogue: []domain.Line{
			{CharacterID: "c1", Text: "Первая."},
			{Text: "Вторая, после паузы."},
		},
	}
	// 1.0006s is not a whole millisecond, so both sides have to round the same way.
	if err := first.MarkVoiced([]domain.LineAudio{
		{Key: "speech/0", DurationSec: 1.0006},
		{Key: "speech/1", DurationSec: 0.8},
	}); err != nil {
		t.Fatal(err)
	}
	pause := first.Dialogue[1].StartSec - (first.Dialogue[0].StartSec + first.Dialogue[0].DurationSec)
	if pause <= 0 {
		t.Fatalf("fixture has no pause between lines: %v", pause)
	}
	mute := domain.Shot{
		ID: "b", Tier: domain.TierStillMotion, DurationSec: 2.5, Status: domain.ShotPlanned,
	}
	if err := mute.MarkVoiced(nil); err != nil {
		t.Fatal(err)
	}
	if len(mute.Dialogue) != 0 {
		t.Fatal("mute shot should have no lines")
	}
	last := domain.Shot{
		ID: "c", Tier: domain.TierStillMotion, DurationSec: 4, Status: domain.ShotPlanned,
		Dialogue: []domain.Line{{Text: "После немого кадра."}},
	}
	if err := last.MarkVoiced([]domain.LineAudio{{Key: "speech/2", DurationSec: 0.4}}); err != nil {
		t.Fatal(err)
	}
	scenes := []domain.Scene{
		{ID: "sc1", Shots: []domain.Shot{first, mute}},
		{ID: "sc2", Shots: []domain.Shot{last}},
	}

	req := ports.AssembleRequest{Aspect: domain.AspectVertical}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			shot := ports.AssembleShot{ID: s.ID, DurationSec: s.DurationSec, Image: []byte("png")}
			for _, l := range s.Dialogue {
				shot.Lines = append(shot.Lines, ports.AssembleLine{StartSec: l.StartSec, Audio: []byte("wav")})
			}
			req.Shots = append(req.Shots, shot)
		}
	}

	in, err := writeInputs(t.TempDir(), req)
	if err != nil {
		t.Fatal(err)
	}
	lines := in.lines
	starts, err := srtCueStartMS(domain.ChapterSRT(scenes))
	if err != nil {
		t.Fatalf("parse srt: %v", err)
	}
	if len(starts) != len(lines) || len(lines) < 3 {
		t.Fatalf("srt cues = %d, audio delays = %d, want one cue per line and at least 3", len(starts), len(lines))
	}
	for i, l := range lines {
		want := int64(delayMS(l.delay))
		if starts[i] != want {
			t.Errorf("cue %d starts at %d ms, ffmpeg adelay is %d ms (%.6fs)", i+1, starts[i], want, l.delay)
		}
	}
	if lines[len(lines)-1].delay <= mute.DurationSec {
		t.Fatalf("last delay %.6fs does not include the mute shot of %.3fs", lines[len(lines)-1].delay, mute.DurationSec)
	}
}

// srtCueStartMS reads each block's start the way a player does, in milliseconds.
func srtCueStartMS(srt string) ([]int64, error) {
	if srt == "" || !strings.HasSuffix(srt, "\n") || strings.HasSuffix(srt, "\n\n") {
		return nil, fmt.Errorf("srt block framing is wrong")
	}
	var starts []int64
	for i, block := range strings.Split(strings.TrimSuffix(srt, "\n"), "\n\n") {
		blockLines := strings.Split(block, "\n")
		if len(blockLines) < 2 {
			return nil, fmt.Errorf("block %d: %q", i+1, block)
		}
		span := strings.Split(blockLines[1], " --> ")
		if len(span) != 2 {
			return nil, fmt.Errorf("block %d time %q", i+1, blockLines[1])
		}
		ms, err := srtClockMS(span[0])
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", i+1, err)
		}
		starts = append(starts, ms)
	}
	return starts, nil
}

func srtClockMS(s string) (int64, error) {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == ':' || r == ',' })
	if len(parts) != 4 {
		return 0, fmt.Errorf("clock %q", s)
	}
	var ms int64
	scale := []int64{3_600_000, 60_000, 1000, 1}
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("clock %q: %w", s, err)
		}
		ms += n * scale[i]
	}
	return ms, nil
}

func TestAssembleReportsMissingFFmpeg(t *testing.T) {
	_, err := (Assembler{Bin: "ffmpeg-not-installed"}).Assemble(context.Background(), sampleRequest(t))
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("not found")) {
		t.Fatalf("want a not-found error, got %v", err)
	}
}

func TestAssembleRejectsEmptyChapter(t *testing.T) {
	_, err := (Assembler{Bin: "ffmpeg-not-installed"}).Assemble(context.Background(), ports.AssembleRequest{
		Aspect: domain.AspectVertical,
	})
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("no shots")) {
		t.Fatalf("want an error for a chapter with no shots, got %v", err)
	}
}

func sampleRequest(t *testing.T) ports.AssembleRequest {
	t.Helper()
	return ports.AssembleRequest{
		Aspect: domain.AspectVertical,
		Shots: []ports.AssembleShot{{
			ID: "sh", DurationSec: 1, Image: pngBytes(t, color.NRGBA{A: 255}),
		}},
	}
}

func pngBytes(t *testing.T, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		switch i % 4 {
		case 0:
			img.Pix[i] = c.R
		case 1:
			img.Pix[i] = c.G
		case 2:
			img.Pix[i] = c.B
		default:
			img.Pix[i] = c.A
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func wavBytes(t *testing.T, rate int, sec float64) []byte {
	t.Helper()
	frames := int(math.Round(sec * float64(rate)))
	pcm := make([]byte, frames*2)
	out := make([]byte, 44+len(pcm))
	copy(out, "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1)
	binary.LittleEndian.PutUint16(out[22:], 1)
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(out[32:], 2)
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	copy(out[44:], pcm)
	return out
}

type probeDoc struct {
	Streams []probeStream `json:"streams"`
	Format  struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

type probeStream struct {
	CodecName string `json:"codec_name"`
	CodecType string `json:"codec_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	PixFmt    string `json:"pix_fmt"`
	Channels  int    `json:"channels"`
}

func ffprobe(t *testing.T, path string) probeDoc {
	t.Helper()
	cmd := exec.Command("ffprobe", "-v", "error", "-print_format", "json", "-show_streams", "-show_format", path)
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var doc probeDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// TestFilterGraphRecipe checks which chain each kind of shot gets and how
// the bed is wired, without running ffmpeg.
func TestFilterGraphRecipe(t *testing.T) {
	still := func(path string) shotIn { return shotIn{path: path, dur: 2} }
	tests := []struct {
		name    string
		in      inputs
		want    []string
		notWant []string
	}{
		{
			name: "first still zooms in, second zooms out",
			in:   inputs{shots: []shotIn{still("a.png"), still("b.png")}, total: 4},
			want: []string{
				"[0:v]scale=3840:2160", "zoompan=z=1+0.08*on/59:", "s=1920x1080",
				"[1:v]scale=3840:2160", "zoompan=z=1.08-0.08*on/59:",
				"concat=n=2:v=1:a=0[v]", "[2:a]apad,atrim=0:4.000,asetpts=PTS-STARTPTS[a]",
			},
			notWant: []string{"tpad", "sidechaincompress", "[voice]"},
		},
		{
			name: "clip is fitted, held on its last frame and cut to the shot",
			in:   inputs{shots: []shotIn{{path: "c.mp4", dur: 3, clip: true}}, total: 3},
			want: []string{
				"[0:v]scale=1920:1080:force_original_aspect_ratio=decrease",
				"tpad=stop_mode=clone:stop_duration=3.000,trim=duration=3.000",
			},
			notWant: []string{"zoompan"},
		},
		{
			name: "music is ducked under the voice",
			in: inputs{
				shots: []shotIn{still("a.png")},
				lines: []lineIn{{path: "l.wav", delay: 0.5}},
				music: "music", total: 2,
			},
			want: []string{
				"[1:a]aresample=48000", "adelay=500:all=1", "[voice];",
				"[2:a]aresample=48000", "volume=0.316", "afade=t=out:st=1.000:d=1.000[bed]",
				"[bed][vkey]sidechaincompress", "[vmain][ducked]amix=inputs=2", "alimiter=limit=0.95:level=0", "[a]",
			},
		},
		{
			name: "music under a silent chapter takes the input after the silence",
			in:   inputs{shots: []shotIn{still("a.png")}, music: "music", total: 4},
			want: []string{"[1:a]apad,atrim=0:4.000,asetpts=PTS-STARTPTS[voice]", "[2:a]aresample", "st=2.500:d=1.500[bed]"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := filterGraph(1920, 1080, tc.in)
			for _, w := range tc.want {
				if !strings.Contains(g, w) {
					t.Errorf("graph lacks %q:\n%s", w, g)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(g, w) {
					t.Errorf("graph has %q:\n%s", w, g)
				}
			}
		})
	}
}

func TestCommandArgsLoopsMusicAfterVoice(t *testing.T) {
	in := inputs{
		shots: []shotIn{{path: "a.png", dur: 1}, {path: "c.mp4", dur: 1, clip: true}},
		lines: []lineIn{{path: "l.wav"}},
		music: "music", total: 2,
	}
	args := strings.Join(commandArgs(1080, 1920, in, "out.mp4"), " ")
	for _, w := range []string{
		"-loop 1 -framerate 30 -t 1.000 -i a.png -i c.mp4 -i l.wav -stream_loop -1 -i music",
		"-ac 2", "-t 2.000",
	} {
		if !strings.Contains(args, w) {
			t.Errorf("args lack %q: %s", w, args)
		}
	}
	if strings.Contains(args, "anullsrc") {
		t.Errorf("a voiced chapter needs no silence source: %s", args)
	}
}

// TestAssembleClipsAndMusic cuts a 16:9 chapter: a still, a clip shorter
// than its shot and one longer, with music under the voice.
func TestAssembleClipsAndMusic(t *testing.T) {
	requireFFmpeg(t)
	short := clipBytes(t, 1)
	long := clipBytes(t, 3)
	req := ports.AssembleRequest{
		Aspect: domain.AspectHorizontal,
		Music:  sineWav(t, 440, 1.3, 0.25),
		Shots: []ports.AssembleShot{
			{ID: "still", DurationSec: 1, Image: pngBytes(t, color.NRGBA{R: 200, A: 255})},
			{
				ID: "short-clip", DurationSec: 2, Image: pngBytes(t, color.NRGBA{G: 200, A: 255}), Clip: short,
				Lines: []ports.AssembleLine{{StartSec: 0.3, Audio: wavBytes(t, 24000, 0.5)}},
			},
			{ID: "long-clip", DurationSec: 1.5, Image: pngBytes(t, color.NRGBA{B: 200, A: 255}), Clip: long},
		},
	}
	out, err := (Assembler{}).Assemble(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/chapter.mp4"
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	probe := ffprobe(t, path)
	var video, audio bool
	for _, s := range probe.Streams {
		switch s.CodecType {
		case "video":
			video = s.CodecName == "h264" && s.Width == 1920 && s.Height == 1080 && s.PixFmt == "yuv420p"
		case "audio":
			audio = s.CodecName == "aac" && s.Channels == 2
		}
	}
	if !video || !audio {
		t.Fatalf("streams %+v, want h264 1920x1080 yuv420p and stereo aac", probe.Streams)
	}
	dur, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(dur-4.5) > 0.05 {
		t.Errorf("duration %v, want 4.5 (clips cut or held to their shots)", dur)
	}
}

// TestAssembleStillMoves checks the zoom is real: the first and the last
// frame of a still differ.
func TestAssembleStillMoves(t *testing.T) {
	requireFFmpeg(t)
	out, err := (Assembler{}).Assemble(context.Background(), ports.AssembleRequest{
		Aspect: domain.AspectSquare,
		Shots:  []ports.AssembleShot{{ID: "s", DurationSec: 2, Image: gradientPNG(t)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/still.mp4"
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	first := frameAt(t, path, 0)
	last := frameAt(t, path, 1.9)
	if bytes.Equal(first, last) {
		t.Fatal("first and last frame are identical: the still did not move")
	}
}

func gradientPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			img.Set(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: uint8((x * y) >> 8), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// frameAt decodes one frame as raw grey bytes, small enough to compare.
func frameAt(t *testing.T, path string, at float64) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-v", "error", "-ss", sec(at), "-i", path,
		"-frames:v", "1", "-vf", "scale=64:64", "-pix_fmt", "gray", "-f", "rawvideo", "-")
	raw, err := cmd.Output()
	if err != nil || len(raw) != 64*64 {
		t.Fatalf("frame at %v: %d bytes, %v", at, len(raw), err)
	}
	return raw
}

// clipBytes makes a test-pattern H.264 clip of the given length.
func clipBytes(t *testing.T, sec float64) []byte {
	t.Helper()
	path := t.TempDir() + "/clip.mp4"
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		fmt.Sprintf("testsrc2=s=320x240:r=24:d=%g", sec), "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make clip: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestWriteInputsPlaysClipOverImage: a shot with a Clip is cut from the
// clip, one without from its picture. A regression here would turn T2/T3
// into stills with every other test still green.
func TestWriteInputsPlaysClipOverImage(t *testing.T) {
	tests := []struct {
		name     string
		shot     ports.AssembleShot
		wantClip bool
		wantData string
	}{
		{name: "still", shot: ports.AssembleShot{ID: "a", DurationSec: 1, Image: []byte("png")}, wantData: "png"},
		{name: "clip", shot: ports.AssembleShot{ID: "b", DurationSec: 1, Image: []byte("png"), Clip: []byte("mp4")},
			wantClip: true, wantData: "mp4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in, err := writeInputs(t.TempDir(), ports.AssembleRequest{Shots: []ports.AssembleShot{tc.shot}})
			if err != nil {
				t.Fatal(err)
			}
			if len(in.shots) != 1 || in.shots[0].clip != tc.wantClip {
				t.Fatalf("shots %+v, want clip=%v", in.shots, tc.wantClip)
			}
			data, err := os.ReadFile(in.shots[0].path)
			if err != nil || string(data) != tc.wantData {
				t.Errorf("input file holds %q, %v; want %q", data, err, tc.wantData)
			}
		})
	}
}
