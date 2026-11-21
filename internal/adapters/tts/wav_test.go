package tts_test

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"testing"

	"rm2video/internal/adapters/tts"
)

func TestWAVDuration(t *testing.T) {
	mono := tts.EncodeWAV(make([]byte, 24000*2*3), 24000, 1, 16)
	stereo := tts.EncodeWAV(make([]byte, 44100*4), 44100, 2, 16)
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
		got, err := tts.WAVDuration(tc.audio)
		if err != nil || math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestWAVDurationRejectsBrokenAudio(t *testing.T) {
	good := tts.EncodeWAV(make([]byte, 480), 24000, 1, 16)
	mutate := func(f func(b []byte) []byte) []byte { return f(append([]byte(nil), good...)) }
	tests := map[string][]byte{
		"empty":       nil,
		"mp3":         []byte("ID3\x04\x00\x00\x00\x00\x00\x00"),
		"fake speech": []byte("FAKE-SPEECH 1.000\nv: text"),
		"truncated":   good[:len(good)-10],
		"no samples":  tts.EncodeWAV(nil, 24000, 1, 16),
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
		if _, err := tts.WAVDuration(audio); !errors.Is(err, tts.ErrNotWAV) {
			t.Errorf("%s: want ErrNotWAV, got %v", name, err)
		}
	}
}

func TestVoicesPickIsStable(t *testing.T) {
	v := tts.Voices{Named: map[string]string{"narrator": "Ryan"}, Pool: []string{"A", "B", "C"}}
	if got := v.Pick("narrator"); got != "Ryan" {
		t.Errorf("narrator got %q", got)
	}
	used := map[string]bool{}
	for _, id := range []string{"voice-char-1", "voice-char-2", "voice-char-3", "voice-char-4", "voice-char-5"} {
		first := v.Pick(id)
		if again := v.Pick(id); again != first {
			t.Fatalf("%s got %q, then %q", id, first, again)
		}
		used[first] = true
	}
	if len(used) < 2 {
		t.Errorf("five characters share one voice: %v", used)
	}
}

// The voice mapping is part of Name, and so of the speech cache key: a new
// mapping must not serve audio in the old voices.
func TestNameFollowsModelAndVoices(t *testing.T) {
	a := tts.NewQwen("http://worker")
	b := tts.NewQwen("http://other-host") // same model and voices: same audio
	if a.Name() != b.Name() {
		t.Errorf("worker address changed the name: %s vs %s", a.Name(), b.Name())
	}
	c := tts.NewQwen("http://worker")
	c.Voices = tts.Voices{Named: map[string]string{"narrator": "Aiden"}, Pool: a.Voices.Pool}
	d := tts.NewQwen("http://worker")
	d.Model = "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice"
	if a.Name() == c.Name() || a.Name() == d.Name() {
		t.Errorf("voices or model did not change the name: %s, %s, %s", a.Name(), c.Name(), d.Name())
	}
}

func TestLoadVoices(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	v, err := tts.LoadVoices(write("ok.json", `{"named": {"narrator": "n"}, "pool": ["a", "b"]}`))
	if err != nil || v.Pick("narrator") != "n" || len(v.Pool) != 2 {
		t.Fatalf("got %+v, %v", v, err)
	}
	for name, body := range map[string]string{
		"empty-pool.json": `{"named": {"narrator": "n"}, "pool": []}`,
		"blank.json":      `{"pool": ["a", " "]}`,
	} {
		if _, err := tts.LoadVoices(write(name, body)); !errors.Is(err, tts.ErrNoVoices) {
			t.Errorf("%s: want ErrNoVoices, got %v", name, err)
		}
	}
	if _, err := tts.LoadVoices(write("bad.json", `{"pool": "a"}`)); err == nil {
		t.Error("malformed file must fail")
	}
}

func TestDetectLang(t *testing.T) {
	tests := map[string]string{
		"Ты опять опоздала, Аки.":       tts.LangRussian,
		"You are late again, Aki.":      tts.LangEnglish,
		"Он сказал: «OK».":              tts.LangRussian,
		"Рен":                           tts.LangRussian,
		"Тот самый Ren":                 tts.LangRussian,
		"The word «утро» means morning": tts.LangEnglish,
		"…":                             tts.LangRussian,
	}
	for text, want := range tests {
		if got := tts.DetectLang(text); got != want {
			t.Errorf("%q: got %s, want %s", text, got, want)
		}
	}
}
