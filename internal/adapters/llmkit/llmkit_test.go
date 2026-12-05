package llmkit

import (
	"strings"
	"testing"

	"rm2video/contracts"
	"rm2video/internal/domain"
)

// A changed prompt or contract changes the name, and so the cache key.
func TestNameFollowsThePrompt(t *testing.T) {
	a := promptID("bible", bibleSystem(0, "{}"))
	b := promptID("bible", bibleSystem(0, `{"type":"object"}`))
	if a == b || !strings.HasPrefix(a, "bible-") {
		t.Fatalf("prompt ids %q and %q", a, b)
	}
}

// The estimate counts on retry feedback staying within 4096 bytes, however
// many and however long the problems are.
func TestFeedbackStaysWithinItsCap(t *testing.T) {
	long := strings.Repeat("я", 150) // 300 bytes
	tests := []struct {
		problems []string
		want     string
	}{
		{repeat(long, 100), "- and more problems"},
		{repeat("short", 25), "- and 5 more problems"},
	}
	for _, tc := range tests {
		fb := Feedback(tc.problems)
		if len(fb) > 4096 || !strings.Contains(fb, tc.want) || !strings.HasSuffix(fb, "no Markdown code fences.") {
			t.Errorf("feedback of %d bytes for %d problems:\n%s", len(fb), len(tc.problems), fb)
		}
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// The screenwriter's name covers the system prompt of both modes.
func TestScreenwriterNameCoversBothModes(t *testing.T) {
	w, _ := NewScreenwriter(nil)
	raw := string(contracts.ScenesSchema())
	want := promptID("scenes",
		scenesSystem("{chapter}", domain.ModeDramatization, 0, raw),
		scenesSystem("{chapter}", domain.ModeRecap, 60, raw))
	if w.prompt != want || promptID("scenes", scenesSystem("{chapter}", domain.ModeDramatization, 0, raw)) == want {
		t.Errorf("prompt id %q, want %q covering the recap template too", w.prompt, want)
	}
}
