package elevenlabs_test

import (
	"context"
	"strings"
	"testing"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/adapters/ttskit/ttstest"
	"rm2video/internal/ports"
)

// Tries are logged without the API key and without the text of the line.
func TestSpeakLogsNeitherKeyNorText(t *testing.T) {
	var rec logtest.Recorder
	rep := ttstest.New(t, ttstest.JSON(t, 429, "elevenlabs_429.json"), pcm(1))
	a := adapter(t, rep.URL)
	a.Logger = rec.Logger()
	if _, err := a.Speak(context.Background(), ports.SpeechRequest{Voice: "voice-aki", Text: line}); err != nil {
		t.Fatal(err)
	}
	got := rec.Records("")
	if len(got) != 2 {
		t.Fatalf("want two tries, got %v", got)
	}
	for _, r := range got {
		if r.Str("provider") != "elevenlabs" || !r.Has("duration") ||
			strings.Contains(r.String(), "test-key") || strings.Contains(r.String(), line) {
			t.Errorf("record %v", r)
		}
	}
}
