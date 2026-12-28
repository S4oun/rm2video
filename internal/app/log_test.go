package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// A run logs its start, its end and one record per generation step, in the
// order of the ledger. A rerun logs the same steps as cache hits.
func TestRunLogsEveryStep(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct{ name, cache string }{{"first run", "miss"}, {"rerun", "hit"}} {
		forgetSaved(t, root)
		var rec logtest.Recorder
		p := newPipeline(t, root)
		p.Logger = slog.New(app.NewLogHandler(rec.Handler()))
		res, err := p.RunChapter(context.Background(), project(), 1)
		if err != nil {
			t.Fatal(err)
		}

		steps := rec.Records("step done")
		if len(steps) != len(res.Ledger.Entries) {
			t.Fatalf("%s: %d step records, %d ledger entries", tc.name, len(steps), len(res.Ledger.Entries))
		}
		seen := map[string]bool{}
		for i, e := range res.Ledger.Entries {
			r := steps[i]
			seen[e.Step] = true
			cache := "miss"
			if e.Cached {
				cache = "hit"
			}
			if r.Str("step") != e.Step || r.Str("shot") != e.ShotID || r.Str("key") != e.Key ||
				r.Str("cache") != cache || r.Str("provider") == "" || r.Str("run") != res.RunID ||
				r.Has("duration") == e.Cached {
				t.Errorf("%s: record %v does not match ledger entry %+v", tc.name, r, e)
			}
		}
		for _, step := range []string{"bible", "scenes", "speech", "charsheet", "keyframe", "animate", "assemble"} {
			if !seen[step] {
				t.Errorf("%s: no %s step", tc.name, step)
			}
		}
		if tc.cache == "hit" && res.Ledger.CacheHits() != len(steps) {
			t.Errorf("rerun: %d hits of %d steps", res.Ledger.CacheHits(), len(steps))
		}
		start, end := rec.Records("run started"), rec.Records("run finished")
		if len(start) != 1 || len(end) != 1 || end[0].Str("outcome") != "succeeded" ||
			end[0].Attrs["duration"].Duration() <= 0 || end[0].Attrs["spent_usd"].Float64() != res.Ledger.Total() {
			t.Errorf("%s: start %v, end %v", tc.name, start, end)
		}
		assertNoChapterText(t, &rec)
	}
}

// Logs must not carry the author's text (docs/review/checklist.md).
func assertNoChapterText(t *testing.T, rec *logtest.Recorder) {
	t.Helper()
	for _, r := range rec.Records("") {
		for _, line := range strings.Split(chapterText, "\n") {
			if strings.Contains(r.String(), line) {
				t.Errorf("record quotes the chapter: %v", r)
			}
		}
	}
}

func TestStoppedRunLogsWhy(t *testing.T) {
	errDown := errors.New("provider is down")
	tests := []struct {
		name    string
		arrange func(p *app.Pipeline)
		level   slog.Level
		outcome string
		wantErr error
	}{
		{"provider failed", func(p *app.Pipeline) { p.Images = failingImages{m: &meter{}, err: errDown} },
			slog.LevelError, "failed", errDown},
		{"over the budget", func(p *app.Pipeline) { p.MaxUSD = 1e-6 },
			slog.LevelWarn, "budget_exceeded", app.ErrBudgetExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			p := newPipeline(t, t.TempDir())
			p.Logger = rec.Logger()
			tc.arrange(p)
			if _, err := p.RunChapter(context.Background(), project(), 1); !errors.Is(err, tc.wantErr) {
				t.Fatalf("error %v, want %v", err, tc.wantErr)
			}
			for _, msg := range []string{"step failed", "run finished"} {
				got := rec.Records(msg)
				if len(got) != 1 || got[0].Level != tc.level {
					t.Fatalf("%s: got %v, want one record at %s", msg, got, tc.level)
				}
				if logged, _ := got[0].Attrs["error"].Any().(error); !errors.Is(logged, tc.wantErr) {
					t.Errorf("%s: logged error %v", msg, logged)
				}
			}
			if got := rec.Records("run finished")[0].Str("outcome"); got != tc.outcome {
				t.Errorf("outcome %q, want %q", got, tc.outcome)
			}
			assertNoChapterText(t, &rec)
		})
	}
}

// Logging changes neither the result nor the money nor the cache keys.
func TestLoggingDoesNotChangeTheRun(t *testing.T) {
	quiet, err := newPipeline(t, t.TempDir()).RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	p := newPipeline(t, t.TempDir())
	p.Logger = (&logtest.Recorder{}).Logger()
	logged, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(quiet, logged) {
		t.Errorf("results differ:\n%+v\n%+v", quiet, logged)
	}
}

func TestReviewLogs(t *testing.T) {
	ctx := context.Background()
	var rec logtest.Recorder
	p := newPipeline(t, t.TempDir())
	res, err := p.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	id := res.Scenes[0].Shots[0].ID
	p.Logger = rec.Logger()
	if err := p.RejectShots(ctx, "demo", 1, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.RegenerateRejected(ctx, "demo", 1); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"shots rejected", "retaking rejected shots"} {
		got := rec.Records(msg)
		if len(got) != 1 || got[0].Str("shots") != "["+id+"]" || got[0].Str("project") != "demo" {
			t.Errorf("%s: %v", msg, got)
		}
	}
	for _, r := range rec.Records("step done") {
		if shot := r.Str("shot"); shot != "" && shot != id {
			t.Errorf("regen logged a step of another shot: %v", r)
		}
	}
	if _, err := p.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	if got := rec.Records("continuing saved scenes"); len(got) != 1 {
		t.Errorf("continued run: %v", got)
	}
}

// roundTrip is an http.RoundTripper made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// brokenAnalyzer returns a bible that breaks a domain rule, like an adapter
// that does not check the model's answer itself.
type brokenAnalyzer struct {
	fake.Analyzer
	bible domain.StoryBible
}

func (a brokenAnalyzer) ExtractBible(context.Context, []domain.Chapter, domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	return a.bible, ports.LLMCall{Provider: a.Name()}, nil
}

// An error may quote what the model or the API answered. The user and the
// run journal get the whole text, the logs do not.
func TestLogsNeverQuoteTheModel(t *testing.T) {
	const marker = "MARKER-from-the-answer"
	claude := func(status int, body string) ports.StoryAnalyzer {
		t.Helper()
		api, err := anthropic.New(anthropic.Config{APIKey: "test", HTTPClient: &http.Client{
			Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: http.Header{}, Request: r,
					Body: io.NopCloser(strings.NewReader(body))}, nil
			}),
		}})
		if err != nil {
			t.Fatal(err)
		}
		a, err := anthropic.NewAnalyzer(api)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	answer := func(text string) string {
		quoted, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return `{"content":[{"type":"text","text":` + string(quoted) + `}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":10}}`
	}
	tests := []struct {
		name     string
		analyzer ports.StoryAnalyzer
		wantErr  error
		wantLog  string // what is left to diagnose by
	}{
		{"extra property", claude(200, answer(`{"version":1,"characters":[],"locations":[],"`+marker+`":1}`)),
			anthropic.ErrSchema, "1 validation problem"},
		{"value of a wrong type", claude(200, answer(`{"version":"`+marker+`","characters":[],"locations":[]}`)),
			anthropic.ErrSchema, "1 validation problem"},
		{"domain rule", claude(200, answer(`{"version":1,"characters":[],"locations":[{"id":"`+marker+`","name":"a","description":"b"},{"id":"`+marker+`","name":"a","description":"b"}]}`)),
			anthropic.ErrSchema, "1 validation problem"},
		{"API error", claude(400, `{"error":{"type":"invalid_request_error","message":"bad text: `+marker+`"}}`),
			anthropic.ErrProvider, "HTTP 400 invalid_request_error"},
		{"adapter that does not validate", brokenAnalyzer{bible: domain.StoryBible{
			Version: 1, Characters: []domain.Character{{ID: "c1", Appearance: marker}}}},
			domain.ErrInvalid, "result rejected, not cached"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			p := newPipeline(t, t.TempDir())
			p.Logger = rec.Logger()
			p.Analyzer = tc.analyzer
			_, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), marker) {
				t.Fatalf("error %v, want %v quoting the answer", err, tc.wantErr)
			}
			runs, runsErr := p.Runs.Runs(context.Background(), "demo")
			if runsErr != nil || len(runs) != 1 || runs[0].Error != err.Error() {
				t.Errorf("journal %+v, %v; want the whole error", runs, runsErr)
			}
			for _, r := range rec.Records("") {
				if strings.Contains(r.String(), marker) {
					t.Errorf("record quotes the answer: %v", r)
				}
			}
			for _, msg := range []string{"step failed", "run finished"} {
				got := rec.Records(msg)
				if len(got) != 1 || !strings.Contains(got[0].Str("error"), tc.wantLog) {
					t.Errorf("%s: %v, want an error with %q", msg, got, tc.wantLog)
				}
			}
		})
	}
}
