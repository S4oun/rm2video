package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"strconv"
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
