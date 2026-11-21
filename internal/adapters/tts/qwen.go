package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"rm2video/internal/ports"
)

// QwenRequest is the body of POST /v1/speech on the local TTS worker
// (workers/ml/rm2v_ml/tts_server.py). It mirrors
// contracts/tts_request.schema.json.
type QwenRequest struct {
	Text     string `json:"text"`
	Language string `json:"language"`
	Speaker  string `json:"speaker"`
	Instruct string `json:"instruct"`
}

// DefaultQwenModel is the model the worker loads unless told otherwise.
const DefaultQwenModel = "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"

// DefaultQwenVoices uses the model's preset speakers. None is a native
// Russian speaker; the model speaks Russian with each of them. The pool
// skips the dialect speakers. Override with a voices file.
var DefaultQwenVoices = Voices{
	Named: map[string]string{"narrator": "Ryan"},
	Pool:  []string{"Aiden", "Vivian", "Serena", "Uncle_Fu", "Ono_Anna", "Sohee"},
}

// Qwen is a SpeechSynth backed by the local Qwen3-TTS worker. The worker
// runs on our own GPU, so a call costs what USDPerChar says: zero by
// default, or an amortised GPU price per character.
type Qwen struct {
	URL        string // worker base URL, e.g. http://127.0.0.1:8090
	Model      string // the model the worker serves; part of Name
	Voices     Voices
	USDPerChar float64
	Retry      Retry
	Client     *http.Client
}

// NewQwen returns an adapter for the worker at url with default voices,
// retries and a generous timeout: synthesis of a long line on a busy GPU
// takes seconds.
func NewQwen(url string) *Qwen {
	return &Qwen{
		URL: strings.TrimSuffix(url, "/"), Model: DefaultQwenModel, Voices: DefaultQwenVoices,
		Retry: DefaultRetry, Client: &http.Client{Timeout: 2 * time.Minute},
	}
}

// Name includes the model and the voice mapping: changing either changes
// the audio, so it must change the speech cache key.
func (q *Qwen) Name() string {
	return "qwen3-tts:" + q.Model + ":" + q.Voices.fingerprint()
}

// EstimateSpeak is exact: the local worker is billed per character at the
// configured rate.
func (q *Qwen) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return q.USDPerChar * float64(utf8.RuneCountInString(req.Text)), nil
}

func (q *Qwen) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	if err := q.Voices.validate(); err != nil {
		return ports.Generated{}, fmt.Errorf("%s: %w", q.Name(), err)
	}
	body, err := json.Marshal(QwenRequest{
		Text:     req.Text,
		Language: DetectLang(req.Text),
		Speaker:  q.Voices.Pick(req.VoiceID),
		Instruct: req.Mood,
	})
	if err != nil {
		return ports.Generated{}, fmt.Errorf("encode request: %w", err)
	}
	audio, _, err := q.Retry.do(ctx, q.Client, q.Name(), func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, q.URL+"/v1/speech", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "audio/wav")
		return r, nil
	})
	if err != nil {
		return ports.Generated{}, err
	}
	// Checked before the audio reaches the cache: a blob that cannot be
	// measured would fail every later run.
	if _, err := WAVDuration(audio); err != nil {
		return ports.Generated{}, fmt.Errorf("%s: worker answer: %w", q.Name(), err)
	}
	cost, _ := q.EstimateSpeak(ctx, req)
	return ports.Generated{Data: audio, ContentType: "audio/wav", Provider: q.Name(), CostUSD: cost}, nil
}

// Duration reads the length from the WAV header.
func (q *Qwen) Duration(audio []byte) (float64, error) { return WAVDuration(audio) }
