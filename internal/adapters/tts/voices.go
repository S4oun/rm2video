package tts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sort"
	"strings"
	"unicode"
)

// ErrNoVoices means a provider was configured without any voice to use.
var ErrNoVoices = errors.New("no voices configured")

// Voices maps the logical voice ids of the Story Bible (and the pipeline's
// "narrator") to the provider's own voices. An id listed in Named gets that
// voice; any other id gets one from Pool, picked by a hash of the id, so a
// character keeps the same voice across chapters and runs.
type Voices struct {
	Named map[string]string `json:"named,omitempty"`
	Pool  []string          `json:"pool"`
}

// LoadVoices reads a Voices JSON file, e.g. {"named": {"narrator": "Ryan"},
// "pool": ["Aiden", "Serena"]}.
func LoadVoices(path string) (Voices, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Voices{}, fmt.Errorf("read voices: %w", err)
	}
	var v Voices
	if err := json.Unmarshal(raw, &v); err != nil {
		return Voices{}, fmt.Errorf("parse voices %s: %w", path, err)
	}
	return v, v.validate()
}

func (v Voices) validate() error {
	if len(v.Pool) == 0 {
		return fmt.Errorf("%w: the pool is empty", ErrNoVoices)
	}
	for _, name := range append(append([]string(nil), v.Pool...), v.namedValues()...) {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%w: empty voice name", ErrNoVoices)
		}
	}
	return nil
}

func (v Voices) namedValues() []string {
	out := make([]string, 0, len(v.Named))
	for _, name := range v.Named {
		out = append(out, name)
	}
	return out
}

// Pick returns the provider voice for a logical voice id.
func (v Voices) Pick(voiceID string) string {
	if name, ok := v.Named[voiceID]; ok {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(voiceID)) // hash.Hash never returns an error
	return v.Pool[h.Sum32()%uint32(len(v.Pool))]
}

// fingerprint changes whenever any id could get another voice. It goes
// into the adapter's Name and so into the speech cache key.
func (v Voices) fingerprint() string {
	keys := make([]string, 0, len(v.Named))
	for k := range v.Named {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%q=%q;", k, v.Named[k])
	}
	b.WriteString("|")
	for _, p := range v.Pool {
		fmt.Fprintf(&b, "%q;", p)
	}
	h := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(h[:6])
}

// Language codes the adapters send. The first version speaks Russian and
// English (docs/adr/0009-local-tts.md).
const (
	LangRussian = "ru"
	LangEnglish = "en"
)

// DetectLang picks the language of a line by its alphabet: Cyrillic wins
// ties, since Russian text often carries Latin names. It is deterministic,
// so the language is fixed by the text that is already in the cache key.
func DetectLang(text string) string {
	var cyr, lat int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Cyrillic, r):
			cyr++
		case unicode.Is(unicode.Latin, r):
			lat++
		}
	}
	if lat > cyr {
		return LangEnglish
	}
	return LangRussian
}
