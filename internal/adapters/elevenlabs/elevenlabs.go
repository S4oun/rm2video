// Package elevenlabs is an optional cloud SpeechSynth on the ElevenLabs
// text-to-speech API. See docs/adr/0009-local-tts.md.
package elevenlabs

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

	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/ports"
)

// ErrNoAPIKey means the adapter was built without a key.
var ErrNoAPIKey = errors.New("ElevenLabs API key is not set")

// Output: 16-bit little-endian mono PCM at 24 kHz, wrapped in a WAV header
// here so the length is exact.
const (
	format     = "pcm_24000"
	sampleRate = 24000
)

// MaxTextRunes is the request limit of multilingual_v2, the strictest of
// the supported models.
const MaxTextRunes = 10000

// listUSDPer1KChars are pay-as-you-go API prices per 1000 characters
// (elevenlabs.io/pricing/api, checked 2026-11). Overage on a subscription
// plan can cost more: raise the price with New's usdPer1KChars, which may
// not go below these.
var listUSDPer1KChars = map[string]float64{
	"eleven_multilingual_v2": 0.10,
	"eleven_v3":              0.10,
	"eleven_flash_v2_5":      0.05,
	"eleven_turbo_v2_5":      0.05,
}

// DefaultModel speaks Russian and English and detects the language itself;
// it does not accept language_code.
const DefaultModel = "eleven_multilingual_v2"

// Adapter calls the ElevenLabs API. Its voice ids belong to the account, so
// it has no defaults: every speaker must be cast in the project.
type Adapter struct {
	APIKey        string
	BaseURL       string
	Model         string
	USDPer1KChars float64
	Retry         ttskit.Retry
	Client        *http.Client
}

// New checks the key, model and price up front, so a misconfigured run
// fails before it spends anything. usdPer1KChars 0 means the list price; a
// lower price than the list is refused, since it would underestimate.
func New(apiKey, model string, usdPer1KChars float64) (*Adapter, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, ErrNoAPIKey
	}
	if model == "" {
		model = DefaultModel
	}
	list, ok := listUSDPer1KChars[model]
	if !ok {
		return nil, fmt.Errorf("elevenlabs: no price for model %q; known: multilingual_v2, v3, flash_v2_5, turbo_v2_5", model)
	}
	price := max(usdPer1KChars, list)
	if usdPer1KChars != 0 && usdPer1KChars < list {
		return nil, fmt.Errorf("elevenlabs: $%v per 1000 characters is below the list price $%v of %s", usdPer1KChars, list, model)
	}
	return &Adapter{
		APIKey: apiKey, BaseURL: "https://api.elevenlabs.io", Model: model, USDPer1KChars: price,
		Retry: ttskit.DefaultRetry, Client: &http.Client{Timeout: 2 * time.Minute},
	}, nil
}

// Name includes the model and the output format.
func (a *Adapter) Name() string { return "elevenlabs:" + a.Model + ":" + format }

// EstimateSpeak bills every character of the line at the configured price.
func (a *Adapter) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return a.USDPer1KChars * float64(utf8.RuneCountInString(req.Text)) / 1000, nil
}

type request struct {
	Text    string `json:"text"`
	ModelID string `json:"model_id"`
}

// Speak ignores req.Mood: multilingual_v2 has no style instruction. The
// mood still changes the cache key, which costs a call but stays correct.
func (a *Adapter) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	if err := ttskit.CheckLength(req.Text, MaxTextRunes); err != nil {
		return ports.Generated{}, fmt.Errorf("elevenlabs: %w", err)
	}
	voice, err := ttskit.Voices{}.Pick(req)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("elevenlabs: %w", err)
	}
	body, err := json.Marshal(request{Text: req.Text, ModelID: a.Model})
	if err != nil {
		return ports.Generated{}, fmt.Errorf("encode request: %w", err)
	}
	endpoint := strings.TrimSuffix(a.BaseURL, "/") + "/v1/text-to-speech/" +
		url.PathEscape(voice) + "?output_format=" + format
	resp, err := a.Retry.Do(ctx, a.Client, "elevenlabs", func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("xi-api-key", a.APIKey)
		return r, nil
	})
	if err != nil {
		return ports.Generated{}, err
	}
	// A proxy page or an error served with 200 must not be cached as audio.
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "audio/") && ct != "application/octet-stream" {
		return ports.Generated{}, fmt.Errorf("elevenlabs: answer is %q, not audio", ct)
	}
	if len(resp.Body) == 0 || len(resp.Body)%2 != 0 {
		return ports.Generated{}, fmt.Errorf("elevenlabs: %d bytes is not 16-bit PCM", len(resp.Body))
	}
	cost, _ := a.EstimateSpeak(ctx, req)
	return ports.Generated{
		Data: ttskit.EncodeWAV(resp.Body, sampleRate, 1, 16), ContentType: "audio/wav",
		Provider: a.Name(), CostUSD: cost,
	}, nil
}

// Duration reads the length from the WAV header Speak wrote.
func (a *Adapter) Duration(audio []byte) (float64, error) { return ttskit.WAVDuration(audio) }
