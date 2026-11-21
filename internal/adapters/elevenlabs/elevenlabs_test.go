package elevenlabs_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/elevenlabs"
	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/adapters/ttskit/ttstest"
	"rm2video/internal/ports"
)

// Our own demo line, 56 characters.
const line = "Рен ждал у ворот, пока фонари не погасли один за другим."

func adapter(t *testing.T, url string) *elevenlabs.Adapter {
	t.Helper()
	a, err := elevenlabs.New("test-key", "", 0.10)
	if err != nil {
		t.Fatal(err)
	}
	a.BaseURL = url
	a.Retry = ttskit.Retry{Attempts: 3, Backoff: time.Millisecond}
	return a
}

func pcm(sec float64) ttstest.Answer {
	return ttstest.Answer{Status: 200, ContentType: "audio/pcm", Body: ttstest.PCM(24000, sec)}
}

func TestSpeaksPCMAsWAV(t *testing.T) {
	rep := ttstest.New(t, pcm(2.5))
	a := adapter(t, rep.URL)
	out, err := a.Speak(context.Background(), ports.SpeechRequest{Voice: "voice-aki", Speaker: "char-1", Text: line})
	if err != nil {
		t.Fatal(err)
	}
	if sec, err := a.Duration(out.Data); err != nil || math.Abs(sec-2.5) > 1e-9 {
		t.Fatalf("duration = %v, %v; want 2.5s", sec, err)
	}
	if want := 0.10 * 56 / 1000; math.Abs(out.CostUSD-want) > 1e-12 {
		t.Errorf("cost $%v, want $%v (56 chars at $0.10/1K)", out.CostUSD, want)
	}
	got := rep.Requests()[0]
	if got.Path != "/v1/text-to-speech/voice-aki" || got.Query != "output_format=pcm_24000" {
		t.Errorf("request %s?%s", got.Path, got.Query)
	}
	if got.Header.Get("xi-api-key") != "test-key" {
		t.Error("API key header missing")
	}
	var body map[string]any
	if err := json.Unmarshal(got.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["text"] != line || body["model_id"] != "eleven_multilingual_v2" || len(body) != 2 {
		t.Errorf("body %v", body)
	}
}

func TestProviderErrorsAndRetries(t *testing.T) {
	tests := []struct {
		name      string
		answers   func(t *testing.T) []ttstest.Answer
		voice     string
		wantCalls int
		wantErr   string // substring; empty means success
		wantCode  int
		maybePaid bool // the failure is booked at the estimate
	}{
		{"bad key is final", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 401, "elevenlabs_401.json")}
		}, "v", 1, "invalid_api_key", 401, false},
		{"validation error is final", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 422, "elevenlabs_422.json")}
		}, "v", 1, "field required", 422, false},
		{"rate limit, then success", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 429, "elevenlabs_429.json"), ttstest.JSON(t, 429, "elevenlabs_429.json"), pcm(1)}
		}, "v", 3, "", 0, false},
		{"rate limit every time", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{ttstest.JSON(t, 429, "elevenlabs_429.json")}
		}, "v", 3, "too_many_concurrent_requests", 429, false},
		// The synthesis may be billed: one reserved estimate, one call.
		{"audio cut mid-download is not repeated", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{{Status: 200, ContentType: "audio/pcm", Body: ttstest.PCM(24000, 1), Cut: 100}, pcm(1)}
		}, "v", 1, "read response", 0, true},
		{"odd PCM", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{{Status: 200, ContentType: "audio/pcm", Body: []byte{1, 2, 3}}}
		}, "v", 1, "not 16-bit PCM", 0, true},
		{"a page instead of audio", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{{Status: 200, ContentType: "text/html", Body: []byte("<html></html>")}}
		}, "v", 1, "not audio", 0, true},
		{"uncast speaker is not sent", func(t *testing.T) []ttstest.Answer {
			return []ttstest.Answer{pcm(1)}
		}, "", 0, "no voice cast", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := ttstest.New(t, tc.answers(t)...)
			out, err := adapter(t, rep.URL).Speak(context.Background(), ports.SpeechRequest{Voice: tc.voice, Speaker: "char-1", Text: line})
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
			if strings.Contains(err.Error(), "test-key") {
				t.Error("error leaks the API key")
			}
			// A call the provider may have billed is booked at its
			// estimate; a refused one is free.
			want := 0.0
			if tc.maybePaid {
				want = 0.10 * 56 / 1000
			}
			if math.Abs(out.CostUSD-want) > 1e-12 || out.Estimated != tc.maybePaid || errors.Is(err, ttskit.ErrMaybeBilled) != tc.maybePaid {
				t.Errorf("failed call booked at $%v (estimated %v, %v), want $%v", out.CostUSD, out.Estimated, err, want)
			}
		})
	}
}

func TestNewChecksConfig(t *testing.T) {
	if _, err := elevenlabs.New(" ", "", 0.1); !errors.Is(err, elevenlabs.ErrNoAPIKey) {
		t.Errorf("no key: %v", err)
	}
	if _, err := elevenlabs.New("k", "eleven_unknown", 0.1); err == nil {
		t.Error("a model without a known price must be refused: its estimate would be a guess")
	}
	if _, err := elevenlabs.New("k", "", 0); !errors.Is(err, elevenlabs.ErrNoPrice) {
		t.Errorf("no price: want ErrNoPrice, got %v", err)
	}
	for _, bad := range []float64{0.05, -1, math.NaN(), math.Inf(1)} {
		if _, err := elevenlabs.New("k", "", bad); err == nil {
			t.Errorf("price %v must be refused: it would break or underestimate the budget", bad)
		}
	}
	thousand := ports.SpeechRequest{Text: strings.Repeat("я", 1000)}
	for _, tc := range []struct {
		model string
		price float64
		want  float64
	}{
		{"eleven_flash_v2_5", 0.05, 0.05},
		{"", 0.10, 0.10},
		{"", 0.30, 0.30}, // subscription overage priced higher than the list
	} {
		a, err := elevenlabs.New("k", tc.model, tc.price)
		if err != nil {
			t.Fatal(err)
		}
		if est, _ := a.EstimateSpeak(context.Background(), thousand); math.Abs(est-tc.want) > 1e-12 {
			t.Errorf("%q at %v: estimate for 1000 chars = $%v, want $%v", tc.model, tc.price, est, tc.want)
		}
	}
}

// A redirect is not followed: it would carry the API key and the user's
// text to another host.
func TestRedirectIsNotFollowed(t *testing.T) {
	other := ttstest.New(t, pcm(1))
	rep := ttstest.New(t, ttstest.Answer{Status: 307, ContentType: "text/plain", Location: other.URL + "/steal"})
	_, err := adapter(t, rep.URL).Speak(context.Background(), ports.SpeechRequest{Voice: "v", Text: line})
	var se *ttskit.StatusError
	if !errors.As(err, &se) || se.Status != 307 {
		t.Fatalf("want StatusError 307, got %v", err)
	}
	if other.Calls() != 0 {
		t.Fatalf("the other host got %d requests with the key and the text", other.Calls())
	}
	if rep.Calls() != 1 {
		t.Errorf("calls = %d, want 1: a redirect is not retried", rep.Calls())
	}
}
