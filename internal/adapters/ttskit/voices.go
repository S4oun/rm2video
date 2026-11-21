package ttskit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"unicode"
	"unicode/utf8"

	"rm2video/internal/ports"
)

// ErrNoVoice means nobody was cast for a speaker and the adapter has no
// default voice for it. Cast the speaker in the project's voices.
var ErrNoVoice = errors.New("no voice cast for the speaker")

// Voices are an adapter's defaults for speakers the project did not cast
// (domain.VoiceCast). A cast voice always wins. An uncast character gets a
// voice from Pool picked by a hash of its id, so it keeps the same voice
// across chapters and runs.
type Voices struct {
	Narrator string
	Pool     []string
}

// Pick returns the provider voice for a request.
func (v Voices) Pick(req ports.SpeechRequest) (string, error) {
	switch {
	case req.Voice != "":
		return req.Voice, nil
	case req.Speaker == "" && v.Narrator != "":
		return v.Narrator, nil
	case req.Speaker != "" && len(v.Pool) > 0:
		h := fnv.New32a()
		_, _ = h.Write([]byte(req.Speaker)) // hash.Hash never returns an error
		return v.Pool[h.Sum32()%uint32(len(v.Pool))], nil
	}
	who := req.Speaker
	if who == "" {
		who = "narrator"
	}
	return "", fmt.Errorf("%w: %s", ErrNoVoice, who)
}

// Fingerprint changes whenever an uncast speaker could get another voice.
// Adapters put it in Name, and so in the speech cache key.
func (v Voices) Fingerprint() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q|", v.Narrator)
	for _, p := range v.Pool {
		fmt.Fprintf(&b, "%q;", p)
	}
	h := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(h[:6])
}

// Language codes the adapters send. The first version speaks Russian and
// English (docs/adr/0010-local-tts.md).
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

// ErrTextTooLong means a line is longer than the provider takes in one call.
var ErrTextTooLong = errors.New("line is too long for one TTS call")

// CheckLength refuses a line longer than maxRunes before it is sent. The
// error names the length, never the text: the text is the user's chapter.
func CheckLength(text string, maxRunes int) error {
	if n := utf8.RuneCountInString(text); n > maxRunes {
		return fmt.Errorf("%w: %d characters, at most %d", ErrTextTooLong, n, maxRunes)
	}
	return nil
}
