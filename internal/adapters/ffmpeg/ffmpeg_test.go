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
			if s.CodecName != "aac" {
				t.Errorf("audio codec %q, want aac", s.CodecName)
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

	_, lines, _, err := writeInputs(t.TempDir(), req)
	if err != nil {
		t.Fatal(err)
	}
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
