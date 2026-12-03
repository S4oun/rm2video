package ffmpeg

import (
	"context"
	"encoding/binary"
	"image/color"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// TestMusicDucksUnderVoice puts a 1 kHz bed under a 200 Hz voice line and
// measures the bed's band with and without the voice: it must drop.
func TestMusicDucksUnderVoice(t *testing.T) {
	requireFFmpeg(t)
	out, err := (Assembler{}).Assemble(context.Background(), ports.AssembleRequest{
		Aspect: domain.AspectSquare,
		Music:  sineWav(t, 1000, 4, 0.5),
		Shots: []ports.AssembleShot{{
			ID: "s", DurationSec: 4, Image: pngBytes(t, color.NRGBA{A: 255}),
			Lines: []ports.AssembleLine{{StartSec: 2, Audio: sineWav(t, 200, 1.5, 0.5)}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/duck.mp4"
	if err := os.WriteFile(path, out.Data, 0o644); err != nil {
		t.Fatal(err)
	}
	quiet := bandVolume(t, path, 0.5, 1.5)
	speaking := bandVolume(t, path, 2.6, 3.4)
	t.Logf("bed band: %.1f dB alone, %.1f dB under the voice", quiet, speaking)
	if quiet-speaking < 6 {
		t.Errorf("bed drops %.1f dB under the voice, want at least 6", quiet-speaking)
	}
}

var meanVolume = regexp.MustCompile(`mean_volume: (-?[0-9.]+) dB`)

// bandVolume is the mean level around 1 kHz between from and to seconds.
func bandVolume(t *testing.T, path string, from, to float64) float64 {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-ss", sec(from), "-to", sec(to), "-i", path,
		"-vn", "-af", "bandpass=f=1000:width_type=q:w=4,volumedetect", "-f", "null", "-")
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("volumedetect: %v: %s", err, raw)
	}
	m := meanVolume.FindSubmatch(raw)
	if m == nil {
		t.Fatalf("no mean_volume in %s", raw)
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// sineWav is a mono 16-bit 22.05 kHz tone at the given peak level (0..1).
func sineWav(t *testing.T, hz, sec, level float64) []byte {
	t.Helper()
	const rate = 22050
	wav := wavBytes(t, rate, sec)
	for i := 0; 44+2*i+1 < len(wav); i++ {
		v := int16(level * 32767 * math.Sin(2*math.Pi*hz*float64(i)/rate))
		binary.LittleEndian.PutUint16(wav[44+2*i:], uint16(v))
	}
	return wav
}
