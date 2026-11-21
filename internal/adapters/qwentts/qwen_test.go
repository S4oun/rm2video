package qwentts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/qwentts"
	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/adapters/ttskit/ttstest"
	"rm2video/internal/ports"
)

// Our own demo line, 56 characters.
const line = "Рен ждал у ворот, пока фонари не погасли один за другим."

func adapter(url string) *qwentts.Adapter {
	a := qwentts.New(url)
	a.Retry = ttskit.Retry{Attempts: 3, Backoff: time.Millisecond}
	return a
}

func TestSpeaksThroughWorker(t *testing.T) {
	rep := ttstest.New(t, ttstest.WAV(4))
	a := adapter(rep.URL)
	a.USDPer1KChars = 0.01
	req := ports.SpeechRequest{Speaker: "char-1", Voice: "Serena", Text: line, Mood: "tense"}

	out, err := a.Speak(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if sec, err := a.Duration(out.Data); err != nil || math.Abs(sec-4) > 1e-9 {
		t.Fatalf("duration = %v, %v; want 4s", sec, err)
	}
	if out.ContentType != "audio/wav" || out.Provider != a.Name() {
		t.Errorf("generated %s from %q", out.ContentType, out.Provider)
	}
	est, _ := a.EstimateSpeak(context.Background(), req)
	if out.CostUSD != est || math.Abs(est-0.01*56/1000) > 1e-12 {
		t.Errorf("cost %v, estimate %v; want 56 chars at $0.01/1K", out.CostUSD, est)
	}

	got := rep.Requests()[0]
	if got.Method != http.MethodPost || got.Path != "/v1/speech" {
		t.Errorf("request %s %s", got.Method, got.Path)
	}
	// The worker validates the body against contracts/tts_request.schema.json;
	// the Go side must send exactly its fields.
	var body qwentts.Request
	dec := json.NewDecoder(bytes.NewReader(got.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		t.Fatalf("request body does not match the contract: %v", err)
	}
	want := qwentts.Request{Model: qwentts.DefaultModel, Text: line, Language: "ru", Speaker: "Serena", Instruct: "tense"}
	if body != want {
		t.Errorf("sent %+v, want %+v", body, want)
	}
}

// An uncast speaker gets a default voice: the narrator's or one from the pool.
func TestUncastSpeakersGetDefaults(t *testing.T) {
	rep := ttstest.New(t, ttstest.WAV(1))
	a := adapter(rep.URL)
	for _, req := range []ports.SpeechRequest{{Text: "Narration."}, {Speaker: "char-2", Text: "Hello."}} {
		if _, err := a.Speak(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	var narrator, character qwentts.Request
	_ = json.Unmarshal(rep.Requests()[0].Body, &narrator)
	_ = json.Unmarshal(rep.Requests()[1].Body, &character)
	if narrator.Speaker != qwentts.DefaultVoices.Narrator || character.Speaker == "" || character.Language != "en" {
		t.Errorf("narrator %+v, character %+v", narrator, character)
	}
}

func TestContractExampleDecodes(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/examples/tts_request.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req qwentts.Request
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("contracts/examples/tts_request.json does not match qwentts.Request: %v", err)
	}
}

func TestWorkerErrors(t *testing.T) {
	tests := []struct {
		name      string
		answers   func(t *testing.T) []ttstest.Answer
		wantCalls int
		wantErr   string // substring; empty means success
		wantCode  int
	}{
		{"bad request is final", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 400, "qwen_400.json"), ttstest.WAV(1)}
		}, 1, "is not one of", 400},
		// The worker loaded another model than the adapter names: nothing
		// may be cached under the wrong name.
		{"model mismatch is final", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 400, "qwen_400_model.json"), ttstest.WAV(1)}
		}, 1, "model mismatch", 400},
		{"model failure, then success", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 500, "qwen_500.json"), ttstest.WAV(1)}
		}, 2, "", 0},
		{"model failure every time", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 500, "qwen_500.json")}
		}, 3, "gave up after 3 attempts", 500},
		{"answer is not audio", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{{Status: 200, ContentType: "text/html", Body: []byte("<html>proxy</html>")}}
		}, 1, "not a PCM WAV file", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := ttstest.New(t, tc.answers(t)...)
			out, err := adapter(rep.URL).Speak(context.Background(), ports.SpeechRequest{Speaker: "char-1", Text: line})
			if rep.Calls() != tc.wantCalls {
				t.Errorf("calls = %d, want %d", rep.Calls(), tc.wantCalls)
			}
			if tc.wantErr == "" {
				if err != nil || len(out.Data) == 0 {
					t.Fatalf("want audio, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
			var se *ttskit.StatusError
			if tc.wantCode != 0 && (!errors.As(err, &se) || se.Status != tc.wantCode) {
				t.Errorf("want StatusError %d, got %v", tc.wantCode, err)
			}
		})
	}
}

// A line the worker would refuse is refused here, without sending it and
// without quoting it.
func TestTooLongLineIsNotSent(t *testing.T) {
	rep := ttstest.New(t, ttstest.WAV(1))
	long := strings.Repeat("я", qwentts.MaxTextRunes+1)
	_, err := adapter(rep.URL).Speak(context.Background(), ports.SpeechRequest{Text: long})
	if !errors.Is(err, ttskit.ErrTextTooLong) || strings.Contains(err.Error(), "яяя") {
		t.Fatalf("want ErrTextTooLong without the text, got %v", err)
	}
	if rep.Calls() != 0 {
		t.Errorf("calls = %d, want 0", rep.Calls())
	}
}

// Model and default voices change the audio, so they are part of Name and
// of the speech cache key; the worker address is not.
func TestNameFollowsModelAndVoices(t *testing.T) {
	a, b := qwentts.New("http://worker"), qwentts.New("http://other-host")
	if a.Name() != b.Name() {
		t.Errorf("worker address changed the name: %s vs %s", a.Name(), b.Name())
	}
	c := qwentts.New("http://worker")
	c.Voices = ttskit.Voices{Narrator: "Aiden", Pool: a.Voices.Pool}
	d := qwentts.New("http://worker")
	d.Model = "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice"
	if a.Name() == c.Name() || a.Name() == d.Name() {
		t.Errorf("voices or model did not change the name: %s, %s, %s", a.Name(), c.Name(), d.Name())
	}
}
