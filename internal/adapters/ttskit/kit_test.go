package ttskit_test

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"testing"

	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/ports"
)

func TestWAVDuration(t *testing.T) {
	mono := ttskit.EncodeWAV(make([]byte, 24000*2*3), 24000, 1, 16)
	stereo := ttskit.EncodeWAV(make([]byte, 44100*4), 44100, 2, 16)
	// A LIST chunk before data, as many encoders write; odd size gets a pad byte.
	withList := append([]byte(nil), mono[:36]...)
	withList = append(withList, 'L', 'I', 'S', 'T', 3, 0, 0, 0, 'a', 'b', 'c', 0)
	withList = append(withList, mono[36:]...)
	binary.LittleEndian.PutUint32(withList[4:], uint32(len(withList)-8))

	tests := []struct {
		name  string
		audio []byte
		want  float64
	}{
		{"24 kHz mono", mono, 3},
		{"44.1 kHz stereo", stereo, 1},
		{"extra chunk before data", withList, 3},
	}
	for _, tc := range tests {
		got, err := ttskit.WAVDuration(tc.audio)
		if err != nil || math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestWAVDurationRejectsBrokenAudio(t *testing.T) {
	good := ttskit.EncodeWAV(make([]byte, 480), 24000, 1, 16)
	mutate := func(f func(b []byte) []byte) []byte { return f(append([]byte(nil), good...)) }
	tests := map[string][]byte{
		"empty":       nil,
		"mp3":         []byte("ID3\x04\x00\x00\x00\x00\x00\x00"),
		"fake speech": []byte("FAKE-SPEECH 1.000\nv: text"),
		"truncated":   good[:len(good)-10],
		"no samples":  ttskit.EncodeWAV(nil, 24000, 1, 16),
		"float format": mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint16(b[20:], 3)
			return b
		}),
		"half a frame": mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[40:], 479)
			return b[:len(b)-1]
		}),
		"zero rate": mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[24:], 0)
			return b
		}),
		"no data chunk": good[:36],
	}
	for name, audio := range tests {
		if _, err := ttskit.WAVDuration(audio); !errors.Is(err, ttskit.ErrNotWAV) {
			t.Errorf("%s: want ErrNotWAV, got %v", name, err)
		}
	}
}

func TestVoicesPick(t *testing.T) {
	v := ttskit.Voices{Narrator: "Ryan", Pool: []string{"A", "B", "C"}}
	tests := []struct {
		name string
		req  ports.SpeechRequest
		want string
	}{
		{"cast voice wins", ports.SpeechRequest{Voice: "Cast", Speaker: "char-1"}, "Cast"},
		{"cast narrator wins", ports.SpeechRequest{Voice: "Cast"}, "Cast"},
		{"default narrator", ports.SpeechRequest{}, "Ryan"},
	}
	for _, tc := range tests {
		if got, err := v.Pick(tc.req); err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	used := map[string]bool{}
	for _, id := range []string{"char-1", "char-2", "char-3", "char-4", "char-5"} {
		first, _ := v.Pick(ports.SpeechRequest{Speaker: id})
		if again, _ := v.Pick(ports.SpeechRequest{Speaker: id}); again != first {
			t.Fatalf("%s got %q, then %q", id, first, again)
		}
		used[first] = true
	}
	if len(used) < 2 {
		t.Errorf("five characters share one voice: %v", used)
	}
}

func TestVoicesWithoutDefaultsNeedACast(t *testing.T) {
	for _, req := range []ports.SpeechRequest{{}, {Speaker: "char-1"}} {
		if _, err := (ttskit.Voices{}).Pick(req); !errors.Is(err, ttskit.ErrNoVoice) {
			t.Errorf("%+v: want ErrNoVoice, got %v", req, err)
		}
	}
}

func TestVoicesFingerprint(t *testing.T) {
	a := ttskit.Voices{Narrator: "n", Pool: []string{"a", "b"}}
	for _, other := range []ttskit.Voices{
		{Narrator: "m", Pool: []string{"a", "b"}},
		{Narrator: "n", Pool: []string{"b", "a"}}, // order decides who gets what
		{Narrator: "n", Pool: []string{"a"}},
	} {
		if other.Fingerprint() == a.Fingerprint() {
			t.Errorf("%+v has the fingerprint of %+v", other, a)
		}
	}
	if a.Fingerprint() != (ttskit.Voices{Narrator: "n", Pool: []string{"a", "b"}}).Fingerprint() {
		t.Error("fingerprint is not stable")
	}
}

func TestCheckLengthHidesText(t *testing.T) {
	if err := ttskit.CheckLength("Рен", 3); err != nil {
		t.Fatal(err)
	}
	err := ttskit.CheckLength("Секретная глава", 5)
	if !errors.Is(err, ttskit.ErrTextTooLong) || strings.Contains(err.Error(), "Секрет") {
		t.Fatalf("want ErrTextTooLong without the text, got %v", err)
	}
}

func TestDetectLang(t *testing.T) {
	tests := map[string]string{
		"Ты опять опоздала, Аки.":       ttskit.LangRussian,
		"You are late again, Aki.":      ttskit.LangEnglish,
		"Он сказал: «OK».":              ttskit.LangRussian,
		"Рен":                           ttskit.LangRussian,
		"Тот самый Ren":                 ttskit.LangRussian,
		"The word «утро» means morning": ttskit.LangEnglish,
		"…":                             ttskit.LangRussian,
	}
	for text, want := range tests {
		if got := ttskit.DetectLang(text); got != want {
			t.Errorf("%q: got %s, want %s", text, got, want)
		}
	}
}
