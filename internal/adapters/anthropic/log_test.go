package anthropic

import (
	"log/slog"
	"strings"
	"testing"

	"rm2video/internal/adapters/logkit/logtest"
)

// Every resend, answer and rejected answer is logged, with the provider and
// without the key, the chapter or what the model wrote.
func TestLogsAnswersAndRetries(t *testing.T) {
	api, _, _ := newTestAPI(t,
		apiError(529, "overloaded_error", "Overloaded"),
		answer(t, fixture(t, "bible_bad.json"), "end_turn", 1000, 300),
		answer(t, fixture(t, "bible_ok.json"), "end_turn", 1500, 900))
	var rec logtest.Recorder
	api.log = rec.Logger()
	if x := extract(t, api); x.err != nil {
		t.Fatal(x.err)
	}

	want := []struct {
		level slog.Level
		msg   string
		attrs map[string]string
	}{
		{slog.LevelWarn, "provider request failed", map[string]string{"retry": "true", "wait": "1s"}},
		{slog.LevelDebug, "provider answered", map[string]string{"attempt": "1", "input_tokens": "1000", "output_tokens": "300"}},
		{slog.LevelWarn, "answer failed validation", map[string]string{"attempt": "1", "retry": "true"}},
		{slog.LevelDebug, "provider answered", map[string]string{"attempt": "2", "stop_reason": "end_turn"}},
	}
	got := rec.Records("")
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		r := got[i]
		if r.Level != w.level || r.Message != w.msg || r.Str("provider") != api.name() {
			t.Errorf("record %d: %v, want %s %q", i, r, w.level, w.msg)
		}
		for k, v := range w.attrs {
			if r.Str(k) != v {
				t.Errorf("record %d: %s = %q, want %q", i, k, r.Str(k), v)
			}
		}
		if r.Message == "provider answered" && (!r.Has("duration") || !r.Has("cost_usd")) {
			t.Errorf("record %d has no duration or cost: %v", i, r)
		}
		for _, secret := range []string{testKey, "опоздала", "Аки"} {
			if strings.Contains(r.String(), secret) {
				t.Errorf("record %d carries %q: %v", i, secret, r)
			}
		}
	}
}

// The message of an API error may quote the request.
func TestRetryDoesNotLogTheAPIMessage(t *testing.T) {
	const marker = "MARKER-from-the-api"
	api, _, _ := newTestAPI(t, apiError(529, "overloaded_error", marker),
		answer(t, fixture(t, "bible_ok.json"), "end_turn", 1500, 900))
	var rec logtest.Recorder
	api.log = rec.Logger()
	if x := extract(t, api); x.err != nil {
		t.Fatal(x.err)
	}
	got := rec.Records("provider request failed")
	if len(got) != 1 || strings.Contains(got[0].String(), marker) ||
		!strings.Contains(got[0].Str("error"), "HTTP 529 overloaded_error (request-id req_test_1)") {
		t.Errorf("got %v", got)
	}
}
