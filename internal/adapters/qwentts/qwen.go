// Package qwentts is a SpeechSynth backed by the local Qwen3-TTS worker
// (workers/ml/rm2v_ml/tts_server.py) running on our own GPU.
// See docs/adr/0010-local-tts.md.
package qwentts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/ports"
)

// Request is the body of POST /v1/speech on the worker. It mirrors
// contracts/tts_request.schema.json.
type Request struct {
	// Model is the model the adapter believes the worker serves. The
	// worker refuses a mismatch, so audio never lands in the cache under
	// another model's name.
	Model    string `json:"model"`
	Text     string `json:"text"`
	Language string `json:"language"`
	Speaker  string `json:"speaker"`
	Instruct string `json:"instruct"`
}

// MaxTextRunes is the longest line the worker accepts (the schema's
// maxLength).
const MaxTextRunes = 2000

// DefaultModel is the model the worker loads unless told otherwise: the same
// as DEFAULT_MODEL in workers/ml/rm2v_ml/tts_server.py. The 0.6B model fits an
// 8 GB card.
const DefaultModel = "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice"

// DefaultVoices are preset speakers of the CustomVoice model, for speakers
// the project did not cast. None is a native Russian speaker; the model
// speaks Russian with each of them. The pool skips the dialect speakers.
var DefaultVoices = ttskit.Voices{
	Narrator: "Ryan",
	Pool:     []string{"Aiden", "Vivian", "Serena", "Uncle_Fu", "Ono_Anna", "Sohee"},
}

// Adapter calls the worker. Our GPU bills nothing per call, so a call costs
// what USDPer1KChars says: zero by default, or an amortised GPU price.
type Adapter struct {
	URL           string // worker base URL, e.g. http://127.0.0.1:8090
	Model         string
	Voices        ttskit.Voices
	USDPer1KChars float64
	Retry         ttskit.Retry
	Client        *http.Client
	Logger        *slog.Logger // gets one record per HTTP try; nil means no logging
}

// New returns an adapter for the worker at url with the default model,
// voices and retries. A timeout is not retried (ttskit.Retry), so it is
// generous: a long line on a busy GPU takes a while.
func New(url string) *Adapter {
	return &Adapter{
		URL: strings.TrimSuffix(url, "/"), Model: DefaultModel, Voices: DefaultVoices,
		Retry: ttskit.DefaultRetry, Client: ttskit.NewClient(5 * time.Minute),
	}
}

// Name includes the model and the default voices: changing either changes
// the audio, so it must change the speech cache key.
func (a *Adapter) Name() string {
	return "qwen3-tts:" + a.Model + ":" + a.Voices.Fingerprint()
}

// EstimateSpeak is exact: the worker is billed per character at the
// configured rate.
func (a *Adapter) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	if err := ttskit.CheckPrice(a.USDPer1KChars); err != nil {
		return 0, fmt.Errorf("qwen3-tts: %w", err)
	}
	return a.USDPer1KChars * float64(utf8.RuneCountInString(req.Text)) / 1000, nil
}

// maybeBilled returns a failure after which our GPU may have done the
// work, booked at the estimate, so the ledger shows it.
func (a *Adapter) maybeBilled(ctx context.Context, req ports.SpeechRequest, err error) (ports.Generated, error) {
	cost, _ := a.EstimateSpeak(ctx, req)
	return ports.Generated{Provider: a.Name(), CostUSD: cost, Estimated: true}, err
}

func (a *Adapter) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	if err := ttskit.CheckLength(req.Text, MaxTextRunes); err != nil {
		return ports.Generated{}, fmt.Errorf("qwen3-tts: %w", err)
	}
	speaker, err := a.Voices.Pick(req)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("qwen3-tts: %w", err)
	}
	body, err := json.Marshal(Request{
		Model: a.Model, Text: req.Text, Language: ttskit.DetectLang(req.Text),
		Speaker: speaker, Instruct: req.Mood,
	})
	if err != nil {
		return ports.Generated{}, fmt.Errorf("encode request: %w", err)
	}
	resp, err := a.Retry.WithLogger(a.Logger).Do(ctx, a.Client, "qwen3-tts", func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL+"/v1/speech", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "audio/wav")
		return r, nil
	})
	if errors.Is(err, ttskit.ErrMaybeBilled) {
		return a.maybeBilled(ctx, req, err)
	}
	if err != nil {
		return ports.Generated{}, err
	}
	// Checked before the audio reaches the cache: a blob that cannot be
	// measured would fail every later run.
	if _, err := ttskit.WAVDuration(resp.Body); err != nil {
		return a.maybeBilled(ctx, req, fmt.Errorf("qwen3-tts: worker answer: %w: %w", ttskit.ErrMaybeBilled, err))
	}
	cost, _ := a.EstimateSpeak(ctx, req)
	return ports.Generated{Data: resp.Body, ContentType: "audio/wav", Provider: a.Name(), CostUSD: cost}, nil
}

// Duration reads the length from the WAV header.
func (a *Adapter) Duration(audio []byte) (float64, error) { return ttskit.WAVDuration(audio) }
