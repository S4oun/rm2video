package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"rm2video/internal/ports"
)

// ErrNoAPIKey means the ElevenLabs adapter was built without a key.
var ErrNoAPIKey = errors.New("ElevenLabs API key is not set")

// ElevenLabs output: 16-bit little-endian mono PCM at 24 kHz, wrapped in a
// WAV header here so the length is exact.
const (
	elevenFormat     = "pcm_24000"
	elevenSampleRate = 24000
)

// Pay-as-you-go API prices per 1000 characters (elevenlabs.io/pricing/api,
// checked 2026-11). Estimates use them even on a subscription, so they are
// never below what a call can cost.
var elevenUSDPer1KChars = map[string]float64{
	"eleven_multilingual_v2": 0.10,
	"eleven_v3":              0.10,
	"eleven_flash_v2_5":      0.05,
	"eleven_turbo_v2_5":      0.05,
}

// DefaultElevenModel speaks Russian and English and detects the language
// itself; it does not accept language_code.
const DefaultElevenModel = "eleven_multilingual_v2"

// ElevenLabs is an optional cloud SpeechSynth. Its voice ids are account
// specific, so the voices must come from a voices file.
type ElevenLabs struct {
	APIKey        string
	BaseURL       string
	Model         string
	Voices        Voices
	USDPer1KChars float64
	Retry         Retry
	Client        *http.Client
}

// NewElevenLabs checks the key, the model and the voices up front, so a
// misconfigured run fails before it spends anything.
func NewElevenLabs(apiKey, model string, voices Voices) (*ElevenLabs, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, ErrNoAPIKey
	}
	if model == "" {
		model = DefaultElevenModel
	}
	price, ok := elevenUSDPer1KChars[model]
	if !ok {
		return nil, fmt.Errorf("elevenlabs: no price for model %q; known: multilingual_v2, v3, flash_v2_5, turbo_v2_5", model)
	}
	if err := voices.validate(); err != nil {
		return nil, fmt.Errorf("elevenlabs: %w", err)
	}
	return &ElevenLabs{
		APIKey: apiKey, BaseURL: "https://api.elevenlabs.io", Model: model, Voices: voices,
		USDPer1KChars: price, Retry: DefaultRetry, Client: &http.Client{Timeout: 2 * time.Minute},
	}, nil
}

// Name includes the model, the output format and the voice mapping.
func (e *ElevenLabs) Name() string {
	return "elevenlabs:" + e.Model + ":" + elevenFormat + ":" + e.Voices.fingerprint()
}

// EstimateSpeak bills every character of the line at the list price.
func (e *ElevenLabs) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return e.USDPer1KChars * float64(utf8.RuneCountInString(req.Text)) / 1000, nil
}

type elevenRequest struct {
	Text    string `json:"text"`
	ModelID string `json:"model_id"`
}

// Speak ignores req.Mood: multilingual_v2 has no style instruction. The
// mood still changes the cache key, which costs a call but stays correct.
func (e *ElevenLabs) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	body, err := json.Marshal(elevenRequest{Text: req.Text, ModelID: e.Model})
	if err != nil {
		return ports.Generated{}, fmt.Errorf("encode request: %w", err)
	}
	endpoint := strings.TrimSuffix(e.BaseURL, "/") + "/v1/text-to-speech/" +
		url.PathEscape(e.Voices.Pick(req.VoiceID)) + "?output_format=" + elevenFormat
	pcm, _, err := e.Retry.do(ctx, e.Client, "elevenlabs", func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("xi-api-key", e.APIKey)
		return r, nil
	})
	if err != nil {
		return ports.Generated{}, err
	}
	if len(pcm) == 0 || len(pcm)%2 != 0 {
		return ports.Generated{}, fmt.Errorf("elevenlabs: %d bytes is not 16-bit PCM", len(pcm))
	}
	cost, _ := e.EstimateSpeak(ctx, req)
	return ports.Generated{
		Data: EncodeWAV(pcm, elevenSampleRate, 1, 16), ContentType: "audio/wav",
		Provider: e.Name(), CostUSD: cost,
	}, nil
}

// Duration reads the length from the WAV header Speak wrote.
func (e *ElevenLabs) Duration(audio []byte) (float64, error) { return WAVDuration(audio) }
