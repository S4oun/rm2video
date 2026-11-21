package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"rm2video/contracts"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const testKey = "sk-test-not-a-real-key"

// reply is one canned HTTP answer of the fake transport.
type reply struct {
	status int
	body   string
	header http.Header
	err    error // transport failure instead of an answer
}

// replay is an http.RoundTripper that serves canned replies in order and
// records every request. No network is involved.
type replay struct {
	t        *testing.T
	replies  []reply
	requests []recorded
}

type recorded struct {
	header http.Header
	path   string
	body   map[string]any
	req    request
}

func (r *replay) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	rec := recorded{header: req.Header.Clone(), path: req.URL.Path}
	if err := json.Unmarshal(raw, &rec.body); err != nil {
		r.t.Fatalf("request body is not JSON: %v", err)
	}
	if err := json.Unmarshal(raw, &rec.req); err != nil {
		r.t.Fatal(err)
	}
	r.requests = append(r.requests, rec)
	if len(r.requests) > len(r.replies) {
		r.t.Fatalf("unexpected request #%d", len(r.requests))
	}
	rep := r.replies[len(r.requests)-1]
	if rep.err != nil {
		return nil, rep.err
	}
	h := rep.header
	if h == nil {
		h = http.Header{}
	}
	h.Set("request-id", fmt.Sprintf("req_test_%d", len(r.requests)))
	return &http.Response{
		StatusCode: rep.status, Header: h, Request: req,
		Body: io.NopCloser(strings.NewReader(rep.body)),
	}, nil
}

// answer builds a Messages API response: an omitted thinking block, then
// the text, as the Claude API returns them by default.
func answer(t *testing.T, text, stop string, in, out int) reply {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": DefaultModel,
		"content": []map[string]any{
			{"type": "thinking", "thinking": "", "signature": "sig-test"},
			{"type": "text", "text": text},
		},
		"stop_reason": stop,
		"usage":       map[string]int{"input_tokens": in, "output_tokens": out},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: http.StatusOK, body: string(body)}
}

func apiError(status int, typ, msg string) reply {
	return reply{status: status, body: fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, typ, msg)}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// demoChapter is our own demo text (testdata/demo.txt at the repo root).
func demoChapter(t *testing.T) domain.Chapter {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/demo.txt")
	if err != nil {
		t.Fatal(err)
	}
	return domain.Chapter{ID: "demo-ch001", Index: 1, Title: "Утро", Text: string(b)}
}

func demoBible(t *testing.T) domain.StoryBible {
	t.Helper()
	var b domain.StoryBible
	if err := json.Unmarshal([]byte(fixture(t, "bible_ok.json")), &b); err != nil {
		t.Fatal(err)
	}
	return b
}

// newTestAPI wires the adapter to a replay transport and records sleeps.
func newTestAPI(t *testing.T, replies ...reply) (*Client, *replay, *[]time.Duration) {
	t.Helper()
	rt := &replay{t: t, replies: replies}
	api, err := New(Config{APIKey: testKey, HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	var slept []time.Duration
	api.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	return api, rt, &slept
}

func usd(in, out int) float64 { return float64(in)*4e-6 + float64(out)*20e-6 }

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// extraction is one EstimateBible + ExtractBible on the demo chapter.
type extraction struct {
	bible domain.StoryBible
	est   float64
	err   error
	call  callInfo
}

type callInfo struct {
	provider, name string
	cost           float64
	attempts       int
	raw            []ports.LLMAttempt
}

func extract(t *testing.T, api *Client) extraction {
	t.Helper()
	a, err := NewAnalyzer(api)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	chs := []domain.Chapter{demoChapter(t)}
	est, err := a.EstimateBible(ctx, chs, domain.StoryBible{})
	if err != nil {
		t.Fatal(err)
	}
	b, call, err := a.ExtractBible(ctx, chs, domain.StoryBible{})
	info := callInfo{provider: call.Provider, attempts: len(call.Attempts), name: a.Name(), raw: call.Attempts}
	for _, at := range call.Attempts {
		info.cost += at.CostUSD
	}
	return extraction{bible: b, est: est, err: err, call: info}
}

func TestExtractBibleFirstTry(t *testing.T) {
	api, rt, _ := newTestAPI(t, answer(t, fixture(t, "bible_ok.json"), "end_turn", 1200, 900))
	x := extract(t, api)
	bible, est, call := x.bible, x.est, x.call
	if x.err != nil {
		t.Fatal(x.err)
	}
	if len(bible.Characters) != 2 || bible.Characters[0].Name != "Аки" || len(bible.Locations) != 1 {
		t.Errorf("unexpected bible %+v", bible)
	}
	if bible.Version != 1 {
		t.Errorf("version %d, want the previous version + 1", bible.Version)
	}
	if call.attempts != 1 || !near(call.cost, usd(1200, 900)) || call.provider != call.name {
		t.Errorf("call %+v, want 1 attempt costing $%v by %s", call, usd(1200, 900), call.name)
	}
	if est < call.cost {
		t.Errorf("estimate $%v is below the bill $%v", est, call.cost)
	}

	req := rt.requests[0]
	if req.path != "/v1/messages" || req.header.Get("x-api-key") != testKey || req.header.Get("anthropic-version") != APIVersion {
		t.Errorf("request %s with headers %v", req.path, req.header)
	}
	if req.req.Model != DefaultModel || req.req.MaxTokens != bibleMaxTokens || req.req.OutputConfig == nil || req.req.OutputConfig.Effort != "medium" {
		t.Errorf("request params %+v", req.req)
	}
	for _, removed := range []string{"temperature", "top_p", "top_k"} {
		if _, ok := req.body[removed]; ok {
			t.Errorf("request sends %s, which API version %s rejects", removed, APIVersion)
		}
	}
	var prompt string
	if len(req.req.Messages) != 1 || json.Unmarshal(req.req.Messages[0].Content, &prompt) != nil ||
		!strings.Contains(prompt, "Ты опять опоздала") || !strings.Contains(req.req.System, "story_bible.schema.json") {
		t.Errorf("prompt does not carry the chapter and the schema")
	}
}

func TestExtractBibleRetriesWithValidationErrors(t *testing.T) {
	bad := answer(t, fixture(t, "bible_bad.json"), "end_turn", 1000, 300)
	api, rt, _ := newTestAPI(t, bad, answer(t, fixture(t, "bible_ok.json"), "end_turn", 1500, 900))
	x := extract(t, api)
	bible, est, call := x.bible, x.est, x.call
	if x.err != nil {
		t.Fatal(x.err)
	}
	if len(bible.Characters) != 2 || call.attempts != 2 || !near(call.cost, usd(1000, 300)+usd(1500, 900)) {
		t.Errorf("got %d characters, call %+v; want the second answer, 2 attempts, both billed", len(bible.Characters), call)
	}
	if est < call.cost {
		t.Errorf("estimate $%v is below the bill $%v", est, call.cost)
	}

	retry := rt.requests[1].req.Messages
	if len(retry) != 3 || retry[1].Role != "assistant" || retry[2].Role != "user" {
		t.Fatalf("retry conversation %+v, want user, assistant, user", retry)
	}
	var first map[string]any
	_ = json.Unmarshal([]byte(bad.body), &first)
	echoed, _ := json.Marshal(first["content"])
	if !jsonEqual(t, retry[1].Content, echoed) {
		t.Errorf("the invalid answer must be echoed unchanged, thinking block included:\n%s", retry[1].Content)
	}
	var fb string
	_ = json.Unmarshal(retry[2].Content, &fb)
	for _, want := range []string{`/characters/0: missing required property "appearance"`, `/characters/0: property "age" is not allowed`} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback misses %q:\n%s", want, fb)
		}
	}
}

func TestExtractBibleGivesUpAfterMaxAttempts(t *testing.T) {
	bad := answer(t, fixture(t, "bible_bad.json"), "end_turn", 1000, 300)
	api, rt, _ := newTestAPI(t, bad, bad, bad)
	x := extract(t, api)
	est, err, call := x.est, x.err, x.call
	if !errors.Is(err, ErrSchema) {
		t.Fatalf("want ErrSchema, got %v", err)
	}
	if len(rt.requests) != 3 || call.attempts != 3 {
		t.Errorf("%d requests, %d attempts; want 3", len(rt.requests), call.attempts)
	}
	if !near(call.cost, 3*usd(1000, 300)) {
		t.Errorf("cost $%v, want every invalid answer billed: $%v", call.cost, 3*usd(1000, 300))
	}
	if est < call.cost {
		t.Errorf("estimate $%v is below the bill $%v", est, call.cost)
	}
	if !strings.Contains(err.Error(), `missing required property "appearance"`) {
		t.Errorf("error does not say what was wrong: %v", err)
	}
}

func TestProviderErrors(t *testing.T) {
	ok := func(t *testing.T) reply { return answer(t, fixture(t, "bible_ok.json"), "end_turn", 1200, 900) }
	overloaded := apiError(529, "overloaded_error", "Overloaded")
	limited := apiError(429, "rate_limit_error", "slow down")
	limited.header = http.Header{"Retry-After": []string{"7"}}
	tests := []struct {
		name         string
		replies      func(t *testing.T) []reply
		wantErr      error
		wantStatus   int
		wantRequests int
		wantCost     float64
		estimated    bool // cost unknown: one attempt booked at its upper bound
		wantSleeps   []time.Duration
	}{
		{
			name: "bad request is not retried",
			replies: func(*testing.T) []reply {
				return []reply{apiError(400, "invalid_request_error", "max_tokens: too large")}
			},
			wantErr: ErrProvider, wantStatus: 400, wantRequests: 1,
		},
		{
			name:         "overloaded, then answered",
			replies:      func(t *testing.T) []reply { return []reply{overloaded, ok(t)} },
			wantRequests: 2, wantCost: usd(1200, 900), wantSleeps: []time.Duration{time.Second},
		},
		{
			name:         "rate limited, waits retry-after",
			replies:      func(t *testing.T) []reply { return []reply{limited, ok(t)} },
			wantRequests: 2, wantCost: usd(1200, 900), wantSleeps: []time.Duration{7 * time.Second},
		},
		{
			name:    "overloaded until retries run out",
			replies: func(*testing.T) []reply { return []reply{overloaded, overloaded, overloaded} },
			wantErr: ErrProvider, wantStatus: 529, wantRequests: 3,
			wantSleeps: []time.Duration{time.Second, 2 * time.Second},
		},
		{
			name:    "connection lost after sending: maybe billed, not retried",
			replies: func(*testing.T) []reply { return []reply{{err: errors.New("connection reset")}} },
			wantErr: errMaybeBilled, wantRequests: 1, estimated: true,
		},
		{
			name: "could not connect: not billed",
			replies: func(*testing.T) []reply {
				return []reply{{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}}
			},
			wantErr: errors.New("connection refused"), wantRequests: 1,
		},
		{
			name:    "paid answer that cannot be read",
			replies: func(*testing.T) []reply { return []reply{{status: http.StatusOK, body: `{"content": [{"type": "te`}} },
			wantErr: errMaybeBilled, wantRequests: 1, estimated: true,
		},
		{
			name:    "refusal is billed and not retried",
			replies: func(t *testing.T) []reply { return []reply{answer(t, "", "refusal", 800, 10)} },
			wantErr: ports.ErrContentPolicy, wantRequests: 1, wantCost: usd(800, 10),
		},
		{
			name: "truncated answer is billed and not retried",
			replies: func(t *testing.T) []reply {
				return []reply{answer(t, `{"version": 1, "charac`, "max_tokens", 800, 8000)}
			},
			wantErr: ErrTruncated, wantRequests: 1, wantCost: usd(800, 8000),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api, rt, slept := newTestAPI(t, tc.replies(t)...)
			x := extract(t, api)
			est, err, call := x.est, x.err, x.call
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("want success, got %v", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr) && (err == nil || !strings.Contains(err.Error(), tc.wantErr.Error())):
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
			var se *StatusError
			if tc.wantStatus != 0 && (!errors.As(err, &se) || se.Status != tc.wantStatus || se.RequestID == "") {
				t.Errorf("want StatusError %d with a request id, got %#v", tc.wantStatus, err)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Errorf("the API key leaked into the error: %v", err)
			}
			if len(rt.requests) != tc.wantRequests {
				t.Errorf("%d requests, want %d", len(rt.requests), tc.wantRequests)
			}
			switch {
			case tc.estimated:
				if len(call.raw) != 1 || !call.raw[0].Estimated || !call.raw[0].Rejected || call.cost <= 0 || est < call.cost {
					t.Errorf("want one estimated attempt within the estimate $%v, got %+v", est, call.raw)
				}
			case !near(call.cost, tc.wantCost) || est < call.cost:
				t.Errorf("cost $%v (estimate $%v), want $%v", call.cost, est, tc.wantCost)
			}
			for i, at := range call.raw {
				if at.Rejected != (err != nil || i < len(call.raw)-1) {
					t.Errorf("attempt %d: rejected=%v with error %v", i+1, at.Rejected, err)
				}
			}
			if fmt.Sprint(*slept) != fmt.Sprint(tc.wantSleeps) {
				t.Errorf("slept %v, want %v", *slept, tc.wantSleeps)
			}
		})
	}
}

func TestWriteScenesRetriesDomainErrors(t *testing.T) {
	api, rt, _ := newTestAPI(t,
		answer(t, fixture(t, "scenes_unknown_char.json"), "end_turn", 2500, 1500),
		answer(t, "```json\n"+fixture(t, "scenes_ok.json")+"```", "end_turn", 4200, 1400),
	)
	w, err := NewScreenwriter(api)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	req := ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeDramatization, TargetSec: 60}
	est, err := w.EstimateScenes(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	scenes, call, err := w.WriteScenes(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(call.Attempts) != 2 || !call.Attempts[0].Rejected || call.Attempts[1].Rejected ||
		!near(call.Attempts[0].CostUSD+call.Attempts[1].CostUSD, usd(2500, 1500)+usd(4200, 1400)) ||
		est < call.Attempts[0].CostUSD+call.Attempts[1].CostUSD {
		t.Errorf("call %+v, estimate $%v", call, est)
	}
	if len(scenes) != 1 || len(scenes[0].Shots) != 2 || scenes[0].Shots[1].Tier != domain.TierI2V {
		t.Fatalf("unexpected scenes %+v", scenes)
	}
	for _, s := range scenes[0].Shots {
		if s.Status != domain.ShotPlanned || s.Take != 0 || len(s.Assets) != 0 {
			t.Errorf("shot %s is not a fresh plan: %+v", s.ID, s)
		}
	}
	var fb string
	_ = json.Unmarshal(rt.requests[1].req.Messages[2].Content, &fb)
	if !strings.Contains(fb, `character "char-3" is not in the story bible`) {
		t.Errorf("feedback does not name the unknown character:\n%s", fb)
	}
	if rt.requests[0].req.MaxTokens != scenesMaxTokens {
		t.Errorf("max_tokens %d, want %d", rt.requests[0].req.MaxTokens, scenesMaxTokens)
	}
	if sys := rt.requests[0].req.System; !strings.Contains(sys, "about 60 seconds") || !strings.Contains(sys, "do not translate") {
		t.Errorf("system prompt misses the target length or the language rule:\n%s", sys)
	}
}

// The estimate must hold even when every attempt fails at the maximum
// output and the input is billed at one token per byte, the bound the
// estimate assumes.
func TestEstimateCoversWorstCase(t *testing.T) {
	api, err := New(Config{APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAnalyzer(api)
	if err != nil {
		t.Fatal(err)
	}
	chs := []domain.Chapter{demoChapter(t)}
	tk, err := a.task(chs, domain.StoryBible{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bad := fixture(t, "bible_bad.json")
	msgs := []message{userText(tk.prompt)}
	var worst float64
	for k := 0; k < api.maxAttempts; k++ {
		in := len(tk.system)
		for _, m := range msgs {
			in += len(m.Content) // the JSON form is never shorter than the text
		}
		worst += api.price.cost(usage{InputTokens: in, OutputTokens: tk.maxTokens})
		content, _ := json.Marshal([]map[string]string{{"type": "text", "text": bad}})
		msgs = append(msgs, message{Role: "assistant", Content: content}, userText(feedback(tk.check(bad))))
	}
	est, err := a.EstimateBible(context.Background(), chs, domain.StoryBible{})
	if err != nil {
		t.Fatal(err)
	}
	if est < worst {
		t.Fatalf("estimate $%.4f is below the worst case $%.4f", est, worst)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want error
	}{
		{"no key", Config{}, ErrNoAPIKey},
		{"model without a price", Config{APIKey: testKey, Model: "claude-unknown-9"}, ErrUnknownModel},
		{"unknown effort", Config{APIKey: testKey, Effort: "extreme"}, nil},
	}
	for _, tc := range tests {
		_, err := New(tc.cfg)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: want %v, got %v", tc.name, tc.want, err)
		}
	}
	api, err := New(Config{APIKey: testKey, Model: "claude-sonnet-5-5", Effort: "low"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := NewAnalyzer(api)
	w, _ := NewScreenwriter(api)
	if a.Name() == w.Name() || !strings.Contains(a.Name(), "claude-sonnet-5-5/low/") {
		t.Errorf("names %q and %q must name the model, effort and prompt", a.Name(), w.Name())
	}
}

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

// The analyzer must extend the previous bible, not replace it: an answer
// that drops a known character is sent back with the domain error.
func TestExtractBibleRetriesDroppedCharacter(t *testing.T) {
	prev := domain.StoryBible{Version: 1, Characters: []domain.Character{
		{ID: "char-1", Name: "Аки", Appearance: "unknown", RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "ref/aki"}}},
		{ID: "char-2", Name: "Рен", Appearance: "unknown"},
		{ID: "char-3", Name: "Юки", Appearance: "unknown"},
	}}
	ok := strings.Replace(fixture(t, "bible_ok.json"), `"version": 1`, `"version": 2`, 1)
	withYuki := strings.Replace(ok, `"characters": [`, `"characters": [
    { "id": "char-3", "name": "Юки", "appearance": "unknown" },`, 1)
	api, rt, _ := newTestAPI(t, answer(t, ok, "end_turn", 1000, 500), answer(t, withYuki, "end_turn", 1200, 600))
	a, err := NewAnalyzer(api)
	if err != nil {
		t.Fatal(err)
	}
	bible, call, err := a.ExtractBible(context.Background(), []domain.Chapter{demoChapter(t)}, prev)
	if err != nil {
		t.Fatal(err)
	}
	if len(call.Attempts) != 2 || len(bible.Characters) != 3 || bible.Version != 2 {
		t.Fatalf("got %d attempts and %+v", len(call.Attempts), bible)
	}
	if c, _ := bible.Character("char-1"); len(c.RefImages) != 1 || c.RefImages[0].Key != "ref/aki" {
		t.Errorf("the reference image set in the previous bible was lost: %+v", c)
	}
	var fb string
	_ = json.Unmarshal(rt.requests[1].req.Messages[2].Content, &fb)
	if !strings.Contains(fb, `character "char-3" (Юки) from version 1 is missing`) {
		t.Errorf("feedback does not name the dropped character:\n%s", fb)
	}
}

// T0 needs a manga panel and T3 is not the LLM's call: a plan with them is
// sent back instead of being cached and failing at render on every rerun.
func TestWriteScenesRejectsTiersWithoutPanels(t *testing.T) {
	t0 := strings.Replace(fixture(t, "scenes_ok.json"), `"tier": "T2"`, `"tier": "T0"`, 1)
	api, rt, _ := newTestAPI(t, answer(t, t0, "end_turn", 2000, 1000), answer(t, fixture(t, "scenes_ok.json"), "end_turn", 2500, 1000))
	w, err := NewScreenwriter(api)
	if err != nil {
		t.Fatal(err)
	}
	req := ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeRecap}
	if _, call, err := w.WriteScenes(context.Background(), req); err != nil || len(call.Attempts) != 2 {
		t.Fatalf("want success on the second attempt, got %v, %+v", err, call)
	}
	var fb string
	_ = json.Unmarshal(rt.requests[1].req.Messages[2].Content, &fb)
	if !strings.Contains(fb, `shot demo-ch001-sc1-sh2: tier "T0" is not allowed`) {
		t.Errorf("feedback does not name the tier:\n%s", fb)
	}
	if strings.Contains(rt.requests[0].req.System, "seconds: the durations") {
		t.Errorf("no target was given, but the prompt sets one")
	}
}

func TestNegativeMaxRetriesDisablesResends(t *testing.T) {
	rt := &replay{t: t, replies: []reply{apiError(529, "overloaded_error", "Overloaded")}}
	api, err := New(Config{APIKey: testKey, MaxRetries: -1, HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	if x := extract(t, api); !errors.Is(x.err, ErrProvider) || len(rt.requests) != 1 {
		t.Fatalf("want one request and ErrProvider, got %d and %v", len(rt.requests), x.err)
	}
}

// A changed prompt or contract changes the name, and so the cache key.
func TestNameFollowsThePrompt(t *testing.T) {
	a := promptID("bible", bibleSystem(0, "{}"))
	b := promptID("bible", bibleSystem(0, `{"type":"object"}`))
	if a == b || !strings.HasPrefix(a, "bible-") {
		t.Fatalf("prompt ids %q and %q", a, b)
	}
}

// A redirect is never followed: the x-api-key header would go with it.
func TestRedirectIsNotFollowed(t *testing.T) {
	moved := reply{status: http.StatusTemporaryRedirect, body: "", header: http.Header{"Location": []string{"https://elsewhere.example/v1/messages"}}}
	api, rt, _ := newTestAPI(t, moved)
	x := extract(t, api)
	var se *StatusError
	if !errors.As(x.err, &se) || se.Status != http.StatusTemporaryRedirect {
		t.Fatalf("want a 307 StatusError, got %v", x.err)
	}
	if len(rt.requests) != 1 || x.call.cost != 0 {
		t.Errorf("%d requests, cost $%v; want one unbilled request", len(rt.requests), x.call.cost)
	}
}

// The estimate is the worst case ADR-0008 documents, written out here with
// its numbers so that no term of it can silently go: claude-opus-5-5, 3
// attempts, input at the cache-write rate $5/MTok, output $20/MTok, 1024
// tokens of framing per request, feedback capped at 4096 bytes, retry k
// resending k answers of max_tokens each.
func TestEstimateIsTheDocumentedWorstCase(t *testing.T) {
	api, err := New(Config{APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := NewAnalyzer(api)
	w, _ := NewScreenwriter(api)
	bible, err := a.task([]domain.Chapter{demoChapter(t)}, domain.StoryBible{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scenes, err := w.task(ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeDramatization, TargetSec: 60}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		task      task
		maxTokens int
	}{{bible, 8000}, {scenes, 16000}} {
		if tc.task.maxTokens != tc.maxTokens {
			t.Errorf("%s: max_tokens %d, want %d", tc.task.step, tc.task.maxTokens, tc.maxTokens)
		}
		base := len(tc.task.system) + len(tc.task.prompt) + 1024
		in := 3*base + (0+1+2)*(tc.maxTokens+4096+1024)
		out := 3 * tc.maxTokens
		want := float64(in)*5e-6 + float64(out)*20e-6
		if got := api.estimate(tc.task); math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: estimate $%.6f, want $%.6f", tc.task.step, got, want)
		}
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
		fb := feedback(tc.problems)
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

// A possibly billed attempt after a retry is booked at its own bound: the
// prompt, the earlier answer at its real output_tokens, the feedback and
// framing for both requests, and a full max_tokens answer.
func TestEstimatedAttemptAfterARetry(t *testing.T) {
	bad := fixture(t, "bible_bad.json")
	api, _, _ := newTestAPI(t, answer(t, bad, "end_turn", 1000, 300), reply{status: http.StatusOK, body: `{"content": [`})
	a, _ := NewAnalyzer(api)
	chs := []domain.Chapter{demoChapter(t)}
	tk, err := a.task(chs, domain.StoryBible{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, call, err := a.ExtractBible(context.Background(), chs, domain.StoryBible{})
	if !errors.Is(err, errMaybeBilled) || len(call.Attempts) != 2 {
		t.Fatalf("want two attempts and errMaybeBilled, got %+v, %v", call, err)
	}
	fb := feedback(tk.check(bad))
	in := len(tk.system) + len(tk.prompt) + 1024 + (300 + len(fb) + 1024)
	want := float64(in)*5e-6 + 8000*20e-6
	got := call.Attempts[1]
	if !got.Estimated || !got.Rejected || math.Abs(got.CostUSD-want) > 1e-12 {
		t.Errorf("second attempt %+v, want estimated at $%.6f", got, want)
	}
	if call.Attempts[0].Estimated || !near(call.Attempts[0].CostUSD, usd(1000, 300)) {
		t.Errorf("first attempt %+v, want the real bill", call.Attempts[0])
	}
}

// T3 is not the model's choice either: like T0 it is sent back.
func TestWriteScenesRejectsHeroTier(t *testing.T) {
	t3 := strings.Replace(fixture(t, "scenes_ok.json"), `"tier": "T2"`, `"tier": "T3"`, 1)
	api, rt, _ := newTestAPI(t, answer(t, t3, "end_turn", 2000, 1000), answer(t, fixture(t, "scenes_ok.json"), "end_turn", 2500, 1000))
	w, _ := NewScreenwriter(api)
	req := ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeDramatization}
	if _, call, err := w.WriteScenes(context.Background(), req); err != nil || len(call.Attempts) != 2 {
		t.Fatalf("want success on the second attempt, got %v, %+v", err, call)
	}
	var fb string
	_ = json.Unmarshal(rt.requests[1].req.Messages[2].Content, &fb)
	if !strings.Contains(fb, `tier "T3" is not allowed`) {
		t.Errorf("feedback does not name the tier:\n%s", fb)
	}
}

// Fields the pipeline owns are reset, whatever the model wrote into them.
func TestWriteScenesResetsPipelineFields(t *testing.T) {
	doc := fixture(t, "scenes_ok.json")
	doc = strings.Replace(doc, `"chapter_id": "demo-ch001"`, `"chapter_id": "other-ch"`, 1)
	doc = strings.Replace(doc, `"status": "planned",
        "take": 0,
        "cost_usd": 0`, `"status": "voiced",
        "take": 3,
        "cost_usd": 5,
        "assets": [{ "kind": "keyframe", "key": "keyframe/forged" }]`, 1)
	if !strings.Contains(doc, `"take": 3`) || !strings.Contains(doc, "other-ch") {
		t.Fatal("fixture edit did not apply")
	}
	api, _, _ := newTestAPI(t, answer(t, doc, "end_turn", 2000, 1000))
	w, _ := NewScreenwriter(api)
	req := ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeDramatization}
	scenes, call, err := w.WriteScenes(context.Background(), req)
	if err != nil || len(call.Attempts) != 1 {
		t.Fatalf("want acceptance on the first try, got %v, %+v", err, call)
	}
	for _, sc := range scenes {
		if sc.ChapterID != "demo-ch001" {
			t.Errorf("scene %s chapter %q, want demo-ch001", sc.ID, sc.ChapterID)
		}
		for _, s := range sc.Shots {
			if s.Status != domain.ShotPlanned || s.Take != 0 || s.CostUSD != 0 || len(s.Assets) != 0 {
				t.Errorf("shot %s keeps model-set pipeline fields: %+v", s.ID, s)
			}
		}
	}
}

// Voices and reference images belong to the pipeline: a new character gets
// none, a known one keeps what the previous bible had.
func TestExtractBibleKeepsPipelineFields(t *testing.T) {
	prev := domain.StoryBible{Version: 1, Characters: []domain.Character{{
		ID: "char-1", Name: "Аки", Appearance: "unknown", VoiceID: "voice-aki",
		RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "ref/aki"}},
	}}}
	doc := `{"version": 2, "characters": [
		{"id": "char-1", "name": "Аки", "appearance": "unknown", "voice_id": "voice-x", "ref_images": [{"kind": "ref_image", "key": "ref/forged"}]},
		{"id": "char-2", "name": "Рен", "appearance": "unknown", "voice_id": "voice-y", "ref_images": [{"kind": "ref_image", "key": "ref/forged-2"}]}
	], "locations": []}`
	api, _, _ := newTestAPI(t, answer(t, doc, "end_turn", 1000, 400))
	a, _ := NewAnalyzer(api)
	bible, _, err := a.ExtractBible(context.Background(), []domain.Chapter{demoChapter(t)}, prev)
	if err != nil {
		t.Fatal(err)
	}
	aki, _ := bible.Character("char-1")
	ren, _ := bible.Character("char-2")
	if aki.VoiceID != "voice-aki" || len(aki.RefImages) != 1 || aki.RefImages[0].Key != "ref/aki" {
		t.Errorf("known character lost its pipeline fields: %+v", aki)
	}
	if ren.VoiceID != "" || len(ren.RefImages) != 0 {
		t.Errorf("new character keeps model-set pipeline fields: %+v", ren)
	}
}

// The screenwriter's name covers the system prompt of both modes.
func TestScreenwriterNameCoversBothModes(t *testing.T) {
	api, _ := New(Config{APIKey: testKey})
	w, _ := NewScreenwriter(api)
	raw := string(contracts.ScenesSchema())
	want := promptID("scenes",
		scenesSystem("{chapter}", domain.ModeDramatization, 0, raw),
		scenesSystem("{chapter}", domain.ModeRecap, 60, raw))
	if w.prompt != want || promptID("scenes", scenesSystem("{chapter}", domain.ModeDramatization, 0, raw)) == want {
		t.Errorf("prompt id %q, want %q covering the recap template too", w.prompt, want)
	}
}
