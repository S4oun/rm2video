package tts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rm2video/internal/adapters/tts"
	"rm2video/internal/ports"
)

// The tests replay recorded answers: error bodies from testdata/ in the
// shapes the worker and ElevenLabs return, and WAV/PCM audio built here,
// since binary fixtures would be noise in the repo. No test uses the
// network beyond the local httptest server.

const line = "Рен ждал у ворот, пока фонари не погасли один за другим."

// answer is one recorded response.
type answer struct {
	status      int
	contentType string
	body        []byte
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func jsonAnswer(t *testing.T, status int, name string) answer {
	return answer{status: status, contentType: "application/json", body: fixture(t, name)}
}

// silence is sec seconds of 16-bit mono PCM at rate Hz.
func silence(rate int, sec float64) []byte {
	return make([]byte, int(float64(rate)*sec)*2)
}

func wavAnswer(sec float64) answer {
	return answer{status: 200, contentType: "audio/wav", body: tts.EncodeWAV(silence(24000, sec), 24000, 1, 16)}
}

// replay serves the answers in order, repeating the last one, and records
// every request it got.
type replay struct {
	mu       sync.Mutex
	answers  []answer
	requests []recorded
}

type recorded struct {
	method, path, query string
	header              http.Header
	body                []byte
}

func newReplay(t *testing.T, answers ...answer) (*replay, *httptest.Server) {
	t.Helper()
	r := &replay{answers: answers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		n := len(r.requests)
		r.requests = append(r.requests, recorded{req.Method, req.URL.Path, req.URL.RawQuery, req.Header.Clone(), body})
		a := r.answers[min(n, len(r.answers)-1)]
		r.mu.Unlock()
		w.Header().Set("Content-Type", a.contentType)
		w.WriteHeader(a.status)
		_, _ = w.Write(a.body)
	}))
	t.Cleanup(srv.Close)
	return r, srv
}

func (r *replay) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

var fastRetry = tts.Retry{Attempts: 3, Backoff: time.Millisecond}

func newQwen(url string) *tts.Qwen {
	q := tts.NewQwen(url)
	q.Retry = fastRetry
	return q
}

func newEleven(t *testing.T, url string) *tts.ElevenLabs {
	t.Helper()
	e, err := tts.NewElevenLabs("test-key", "", tts.Voices{Named: map[string]string{"narrator": "voice-n"}, Pool: []string{"voice-a", "voice-b"}})
	if err != nil {
		t.Fatal(err)
	}
	e.BaseURL = url
	e.Retry = fastRetry
	return e
}

func TestQwenSpeaksThroughWorker(t *testing.T) {
	rep, srv := newReplay(t, wavAnswer(4))
	q := newQwen(srv.URL)
	q.USDPerChar = 0.00001
	req := ports.SpeechRequest{VoiceID: "narrator", Text: line, Mood: "tense"}

	out, err := q.Speak(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := q.Duration(out.Data)
	if err != nil || math.Abs(sec-4) > 1e-9 {
		t.Fatalf("duration = %v, %v; want 4s", sec, err)
	}
	if out.ContentType != "audio/wav" || out.Provider != q.Name() {
		t.Errorf("generated %s from %q", out.ContentType, out.Provider)
	}
	est, _ := q.EstimateSpeak(context.Background(), req)
	if out.CostUSD != est || math.Abs(est-0.00001*56) > 1e-12 {
		t.Errorf("cost %v, estimate %v; want 56 chars × $0.00001", out.CostUSD, est)
	}

	got := rep.requests[0]
	if got.method != http.MethodPost || got.path != "/v1/speech" {
		t.Errorf("request %s %s", got.method, got.path)
	}
	// The worker validates the body against contracts/tts_request.schema.json;
	// the Go side must send exactly its fields.
	var body tts.QwenRequest
	dec := json.NewDecoder(bytes.NewReader(got.body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		t.Fatalf("request body does not match the contract: %v", err)
	}
	want := tts.QwenRequest{Text: line, Language: "ru", Speaker: "Ryan", Instruct: "tense"}
	if body != want {
		t.Errorf("sent %+v, want %+v", body, want)
	}
}

func TestQwenContractExampleDecodes(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/examples/tts_request.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req tts.QwenRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("contracts/examples/tts_request.json does not match tts.QwenRequest: %v", err)
	}
}

func TestElevenLabsSpeaksPCMAsWAV(t *testing.T) {
	rep, srv := newReplay(t, answer{status: 200, contentType: "audio/pcm", body: silence(24000, 2.5)})
	e := newEleven(t, srv.URL)
	req := ports.SpeechRequest{VoiceID: "narrator", Text: line}

	out, err := e.Speak(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if sec, err := e.Duration(out.Data); err != nil || math.Abs(sec-2.5) > 1e-9 {
		t.Fatalf("duration = %v, %v; want 2.5s", sec, err)
	}
	if want := 0.10 * 56 / 1000; math.Abs(out.CostUSD-want) > 1e-12 {
		t.Errorf("cost $%v, want $%v (56 chars at $0.10/1K)", out.CostUSD, want)
	}

	got := rep.requests[0]
	if got.path != "/v1/text-to-speech/voice-n" || got.query != "output_format=pcm_24000" {
		t.Errorf("request %s?%s", got.path, got.query)
	}
	if got.header.Get("xi-api-key") != "test-key" {
		t.Error("API key header missing")
	}
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["text"] != line || body["model_id"] != "eleven_multilingual_v2" || len(body) != 2 {
		t.Errorf("body %v", body)
	}
}

// A caller error is not retried; a transient one is, up to the limit.
func TestProviderErrorsAndRetries(t *testing.T) {
	type speaker interface {
		Speak(context.Context, ports.SpeechRequest) (ports.Generated, error)
	}
	tests := []struct {
		name      string
		provider  string
		answers   func(t *testing.T) []answer
		wantCalls int
		wantErr   string // substring; empty means success
		wantCode  int
	}{
		{"qwen: bad request is final", "qwen", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 400, "qwen_400.json"), wavAnswer(1)}
		}, 1, "is not one of", 400},
		{"qwen: server error then success", "qwen", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 500, "qwen_500.json"), wavAnswer(1)}
		}, 2, "", 0},
		{"qwen: server error every time", "qwen", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 500, "qwen_500.json")}
		}, 3, "gave up after 3 attempts", 500},
		{"qwen: answer is not audio", "qwen", func(t *testing.T) []answer {
			return []answer{{status: 200, contentType: "text/html", body: []byte("<html>proxy</html>")}}
		}, 1, "not a PCM WAV file", 0},
		{"elevenlabs: bad key is final", "eleven", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 401, "elevenlabs_401.json")}
		}, 1, "invalid_api_key", 401},
		{"elevenlabs: validation error is final", "eleven", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 422, "elevenlabs_422.json")}
		}, 1, "field required", 422},
		{"elevenlabs: rate limit then success", "eleven", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 429, "elevenlabs_429.json"), jsonAnswer(t, 429, "elevenlabs_429.json"),
				{status: 200, contentType: "audio/pcm", body: silence(24000, 1)}}
		}, 3, "", 0},
		{"elevenlabs: rate limit every time", "eleven", func(t *testing.T) []answer {
			return []answer{jsonAnswer(t, 429, "elevenlabs_429.json")}
		}, 3, "too_many_concurrent_requests", 429},
		{"elevenlabs: odd PCM", "eleven", func(t *testing.T) []answer {
			return []answer{{status: 200, contentType: "audio/pcm", body: []byte{1, 2, 3}}}
		}, 1, "not 16-bit PCM", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep, srv := newReplay(t, tc.answers(t)...)
			var s speaker = newQwen(srv.URL)
			if tc.provider == "eleven" {
				s = newEleven(t, srv.URL)
			}
			out, err := s.Speak(context.Background(), ports.SpeechRequest{VoiceID: "char-1", Text: line})
			if rep.calls() != tc.wantCalls {
				t.Errorf("calls = %d, want %d", rep.calls(), tc.wantCalls)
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
			var se *tts.StatusError
			if tc.wantCode != 0 && (!errors.As(err, &se) || se.Status != tc.wantCode) {
				t.Errorf("want StatusError %d, got %v", tc.wantCode, err)
			}
			if strings.Contains(err.Error(), "test-key") {
				t.Error("error leaks the API key")
			}
		})
	}
}

// A cancelled run stops retrying instead of sleeping through the backoff.
func TestRetryStopsOnCancel(t *testing.T) {
	rep, srv := newReplay(t, jsonAnswer(t, 500, "qwen_500.json"))
	q := newQwen(srv.URL)
	q.Retry = tts.Retry{Attempts: 5, Backoff: time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := q.Speak(ctx, ports.SpeechRequest{VoiceID: "narrator", Text: line})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the context error, got %v", err)
	}
	if rep.calls() != 1 {
		t.Errorf("calls = %d, want 1", rep.calls())
	}
}

func TestNewElevenLabsChecksConfig(t *testing.T) {
	voices := tts.Voices{Pool: []string{"v"}}
	if _, err := tts.NewElevenLabs(" ", "", voices); !errors.Is(err, tts.ErrNoAPIKey) {
		t.Errorf("no key: %v", err)
	}
	if _, err := tts.NewElevenLabs("k", "", tts.Voices{}); !errors.Is(err, tts.ErrNoVoices) {
		t.Errorf("no voices: %v", err)
	}
	if _, err := tts.NewElevenLabs("k", "eleven_unknown", voices); err == nil {
		t.Error("a model without a known price must be refused: its estimate would be a guess")
	}
	e, err := tts.NewElevenLabs("k", "eleven_flash_v2_5", voices)
	if err != nil {
		t.Fatal(err)
	}
	if est, _ := e.EstimateSpeak(context.Background(), ports.SpeechRequest{Text: strings.Repeat("я", 1000)}); math.Abs(est-0.05) > 1e-12 {
		t.Errorf("flash estimate for 1000 chars = $%v, want $0.05", est)
	}
}
