package fake_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image/png"
	"math"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func TestSpeechDurationReadsBackWhatSpeakMade(t *testing.T) {
	tests := []struct {
		text string
		want float64
	}{
		{"Рен ждал у ворот, пока фонари не погасли один за другим.", 4},
		{"Да.", 0.3}, // floor: even a short word takes time
	}
	for _, tc := range tests {
		out, err := fake.Speech{}.Speak(context.Background(), ports.SpeechRequest{Voice: "v", Text: tc.text})
		if err != nil {
			t.Fatal(err)
		}
		got, err := fake.Speech{}.Duration(out.Data)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%q: duration %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestSpeechDurationRejectsForeignAudio(t *testing.T) {
	for _, audio := range []string{"", "RIFF....WAVE", "FAKE-SPEECH abc\nv: text", "FAKE-SPEECH 1.5"} {
		if _, err := (fake.Speech{}).Duration([]byte(audio)); err == nil {
			t.Errorf("%q: want an error", audio)
		}
	}
}

// TestFakeKeyframeIsPNG decodes the keyframe with the standard library.
// 1080x1920 is the helper's vertical Full HD frame (9:16).
func TestFakeKeyframeIsPNG(t *testing.T) {
	ctx := context.Background()
	gen := func(id string) ports.Generated {
		t.Helper()
		out, err := (fake.Images{}).Keyframe(ctx, ports.KeyframeRequest{Shot: domain.Shot{ID: id}})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := gen("sc1-sh1")
	if out.ContentType != "image/png" {
		t.Errorf("content type %q, want image/png", out.ContentType)
	}
	img, err := png.Decode(bytes.NewReader(out.Data))
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	if w, h := img.Bounds().Dx(), img.Bounds().Dy(); w != 1080 || h != 1920 {
		t.Errorf("frame is %dx%d, want 1080x1920", w, h)
	}
	if !bytes.Equal(out.Data, gen("sc1-sh1").Data) {
		t.Error("same shot id produced different PNG bytes")
	}
	if bytes.Equal(out.Data, gen("sc1-sh2").Data) {
		t.Error("different shot ids produced the same PNG")
	}
}

// TestFakeCharacterSheetIsPNG decodes the sheet with the same PNG helper
// keyframes use, so the dimensions are the helper's 1080x1920 frame. The
// bytes are a pure function of style and appearance: the same pair repeats,
// and changing either field changes the picture.
func TestFakeCharacterSheetIsPNG(t *testing.T) {
	ctx := context.Background()
	sheet := func(appearance, style string) []byte {
		t.Helper()
		out, err := (fake.Images{}).CharacterSheet(ctx, ports.CharacterSheetRequest{
			Appearance: appearance, Style: style,
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.ContentType != "image/png" {
			t.Errorf("content type %q, want image/png", out.ContentType)
		}
		img, err := png.Decode(bytes.NewReader(out.Data))
		if err != nil {
			t.Fatalf("decode png: %v", err)
		}
		if w, h := img.Bounds().Dx(), img.Bounds().Dy(); w != 1080 || h != 1920 {
			t.Errorf("frame is %dx%d, want 1080x1920", w, h)
		}
		return out.Data
	}

	base := sheet("short dark hair, grey coat", "anime")
	if !bytes.Equal(base, sheet("short dark hair, grey coat", "anime")) {
		t.Error("same appearance and style produced different PNG bytes")
	}
	if bytes.Equal(base, sheet("short dark hair, grey coat", "watercolor")) {
		t.Error("a different style produced the same PNG")
	}
	if bytes.Equal(base, sheet("long red hair, white coat", "anime")) {
		t.Error("a different appearance produced the same PNG")
	}

	// style+"\n"+appearance collides: "a\nb"+"\n"+"c" and "a"+"\n"+"b\nc"
	// are both "a\nb\nc". The seed must keep those pairs apart.
	if bytes.Equal(sheet("c", "a\nb"), sheet("b\nc", "a")) {
		t.Error(`style "a\nb" + appearance "c" collided with style "a" + appearance "b\nc"`)
	}
}

// TestFakeSpeechIsWAV parses the RIFF/WAVE header and checks that the PCM
// length matches what Speech.Duration and SpeechSec report, within a sample.
func TestFakeSpeechIsWAV(t *testing.T) {
	ctx := context.Background()
	for _, text := range []string{
		"Рен ждал у ворот, пока фонари не погасли один за другим.",
		"Да.",
	} {
		t.Run(text, func(t *testing.T) {
			req := ports.SpeechRequest{Voice: "v", Text: text}
			out, err := (fake.Speech{}).Speak(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if out.ContentType != "audio/wav" {
				t.Errorf("content type %q, want audio/wav", out.ContentType)
			}
			parsed, rate, err := pcmWAV(out.Data)
			if err != nil {
				t.Fatalf("parse wav: %v", err)
			}
			reported, err := (fake.Speech{}).Duration(out.Data)
			if err != nil {
				t.Fatal(err)
			}
			frame := 1 / float64(rate)
			if math.Abs(parsed-reported) > frame {
				t.Errorf("wav length %v, Duration %v, differ by more than one sample (%v)", parsed, reported, frame)
			}
			if want := fake.SpeechSec(text); math.Abs(parsed-want) > frame {
				t.Errorf("wav length %v, SpeechSec %v, differ by more than one sample (%v)", parsed, want, frame)
			}
			again, err := (fake.Speech{}).Speak(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Data, again.Data) {
				t.Error("same request produced different WAV bytes")
			}
		})
	}
}

// pcmWAV reads a PCM WAVE file and returns its length in seconds and sample rate.
func pcmWAV(b []byte) (sec float64, sampleRate int, err error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return 0, 0, fmt.Errorf("not a RIFF/WAVE file (%d bytes)", len(b))
	}
	var rate uint32
	var blockAlign, format, bits uint16
	var sawFmt bool
	for pos := 12; pos+8 <= len(b); {
		id := string(b[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		body := pos + 8
		if body+size > len(b) {
			return 0, 0, fmt.Errorf("%s chunk overruns the file", id)
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return 0, 0, fmt.Errorf("short fmt chunk")
			}
			format = binary.LittleEndian.Uint16(b[body:])
			rate = binary.LittleEndian.Uint32(b[body+4:])
			blockAlign = binary.LittleEndian.Uint16(b[body+12:])
			bits = binary.LittleEndian.Uint16(b[body+14:])
			sawFmt = true
		case "data":
			if !sawFmt || format != 1 || bits != 16 || rate == 0 || blockAlign == 0 {
				return 0, 0, fmt.Errorf("data chunk without 16-bit PCM fmt")
			}
			if size == 0 || size%int(blockAlign) != 0 {
				return 0, 0, fmt.Errorf("data size %d is not a whole number of frames", size)
			}
			return float64(size) / float64(uint32(blockAlign)*rate), int(rate), nil
		}
		pos = body + size + size%2
	}
	return 0, 0, fmt.Errorf("no data chunk")
}
