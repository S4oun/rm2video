package fake_test

import (
	"context"
	"testing"

	"rm2video/internal/adapters/fake"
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
		out, err := fake.Speech{}.Speak(context.Background(), ports.SpeechRequest{VoiceID: "v", Text: tc.text})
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
