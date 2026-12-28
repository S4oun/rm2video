package refcrop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/ports"
)

// TestMain lets the test binary play rm2v-refcrop in the way RM2V_FAKE_TOOL
// says.
func TestMain(m *testing.M) {
	if mode := os.Getenv("RM2V_FAKE_TOOL"); mode != "" {
		os.Exit(playTool(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func portraitPNG() []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func playTool(mode string, args []string) int {
	if slices.Equal(args, []string{"--help"}) {
		if mode == "broken" {
			fmt.Fprintln(os.Stderr, "No module named rm2v_ml")
			return 1
		}
		return 0
	}
	if want := []string{"--size", "512", "--max-crops", "2", "--min-score", "0.55"}; len(args) != 9 || args[1] != "--out" || !slices.Equal(args[3:], want) {
		fmt.Fprintln(os.Stderr, "unexpected arguments", args)
		return 9
	}
	if in, err := os.ReadFile(args[0]); err != nil || string(in) != "picture" {
		fmt.Fprintln(os.Stderr, "unexpected input")
		return 9
	}
	crop := func(i int, method string) string {
		return fmt.Sprintf(`{"index":%d,"file":"source.crop-%02d.png","x":0,"y":0,"w":8,"h":8,"score":0.9,"method":%q}`, i, i, method)
	}
	manifest, picture := "", portraitPNG()
	switch mode {
	case "face":
		manifest = crop(0, "face")
	case "faces":
		manifest = crop(0, "face") + "," + crop(1, "face")
	case "fallback":
		manifest = crop(0, "fallback")
	case "cut-off":
		manifest, picture = crop(0, "face"), picture[:len(picture)-15]
	case "outside":
		manifest = `{"file":"../source.img","method":"face"}`
	case "fail":
		fmt.Fprintln(os.Stderr, "error: read image", args[0])
		return 1
	case "silent":
		return 0
	case "hang":
		time.Sleep(time.Minute)
	}
	manifest = `{"tool":"rm2v-refcrop","version":1,"sources":[{"source":"x","crops":[` + manifest + `]}]}`
	if mode == "garbage" {
		manifest = "{"
	}
	err := errors.Join(os.MkdirAll(args[2], 0o700),
		os.WriteFile(filepath.Join(args[2], "source.crop-00.png"), picture, 0o600),
		os.WriteFile(filepath.Join(args[2], "source.crop-01.png"), picture, 0o600),
		os.WriteFile(filepath.Join(args[2], "manifest.json"), []byte(manifest), 0o600))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 9
	}
	return 0
}

func newCropper(t *testing.T, mode string, rec *logtest.Recorder) *Cropper {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RM2V_FAKE_TOOL", mode)
	c, err := New(context.Background(), Config{Bin: self, Logger: rec.Logger()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCrop(t *testing.T) {
	tests := []struct {
		mode    string
		faces   int
		wantErr string
	}{
		{"face", 1, ""},
		{"faces", 2, ""},
		{"fallback", 0, ""},
		{"fail", 0, "exit code 1: error: read image"},
		{"silent", 0, "read manifest"},
		{"garbage", 0, "decode manifest"},
		{"cut-off", 0, "not a readable PNG"},
		{"outside", 0, "outside the output folder"},
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			tmp := t.TempDir()
			for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(name, tmp)
			}
			var rec logtest.Recorder
			c := newCropper(t, tc.mode, &rec)
			got, err := c.Crop(context.Background(), ports.CropRequest{Image: []byte("picture")})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v", err)
				}
				if logged := ports.LogError(err).Error(); tc.mode == "fail" && logged != "rm2v-refcrop: exit code 1" {
					t.Errorf("logged %q", logged)
				}
				if logged := ports.LogError(err).Error(); strings.Contains(logged, tmp) {
					t.Errorf("the logged error has a path: %q", logged)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got.Faces != tc.faces || (len(got.Data) > 0) != (tc.faces == 1) || got.CostUSD != 0 {
				t.Errorf("%d faces, %d bytes", got.Faces, len(got.Data))
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
			if len(rec.Records("rm2v-refcrop exited")) != 1 {
				t.Error("the run is not logged")
			}
			for _, r := range rec.Records("") {
				if strings.Contains(r.String(), tmp) || strings.Contains(r.String(), "source") {
					t.Errorf("the log has a path: %v", r)
				}
			}
		})
	}
}

func TestCropStops(t *testing.T) {
	c := newCropper(t, "hang", &logtest.Recorder{})
	c.timeout = 300 * time.Millisecond
	req := ports.CropRequest{Image: []byte("picture")}
	if _, err := c.Crop(context.Background(), req); err == nil || !strings.Contains(err.Error(), "did not finish in") {
		t.Errorf("got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Crop(ctx, req); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestNew(t *testing.T) {
	c := newCropper(t, "face", &logtest.Recorder{})
	if c.Name() != "rm2v-refcrop/v1/512/0.55" {
		t.Errorf("name %s", c.Name())
	}
	if usd, err := c.EstimateCrop(context.Background(), ports.CropRequest{}); usd != 0 || err != nil {
		t.Errorf("estimate %v, %v", usd, err)
	}
	t.Setenv("RM2V_FAKE_TOOL", "broken")
	if _, err := New(context.Background(), Config{Bin: c.command[0]}); err == nil || !strings.Contains(err.Error(), "No module named rm2v_ml") {
		t.Errorf("a broken install: %v", err)
	}
	if _, err := New(context.Background(), Config{Bin: "rm2v-no-such-tool"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("not installed: %v", err)
	}
}

// The recipe follows the tool of this repository.
func TestToolContract(t *testing.T) {
	raw, err := os.ReadFile("../../../workers/ml/rm2v_ml/ref_crop.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"--size"`, `"--max-crops"`, `"--min-score"`, `"--out"`, `"face"`, `"fallback"`, "MANIFEST_VERSION = 1\n",
		`out / "manifest.json"`, `"sources": entries`, `"crops": records`, `"file": target.name`, `"method": crop.method`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("ref_crop.py has no %s", want)
		}
	}
}
