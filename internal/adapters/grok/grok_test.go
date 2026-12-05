package grok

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

	"rm2video/internal/adapters/llmkit"
	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const testKey = "xai-test-not-a-real-key"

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
	req    request
}

func (r *replay) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	rec := recorded{header: req.Header.Clone(), path: req.URL.Path}
	if err := json.Unmarshal(raw, &rec.req); err != nil {
		r.t.Fatalf("request body is not JSON: %v", err)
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
	return &http.Response{
		StatusCode: rep.status, Header: h, Request: req,
		Body: io.NopCloser(strings.NewReader(rep.body)),
	}, nil
}

// answer builds a Chat Completions response with the given usage.
func answer(t *testing.T, text, finish string, in, out int) reply {
	t.Helper()
	return answerWith(t, text, finish, map[string]any{
		"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out,
	})
}

func answerWith(t *testing.T, text, finish string, usage map[string]any) reply {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": "chatcmpl-test", "object": "chat.completion", "model": DefaultModel,
		"choices": []map[string]any{{
			"index": 0, "finish_reason": finish,
			"message": map[string]any{"role": "assistant", "content": text, "refusal": nil},
		}},
		"usage": usage,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: http.StatusOK, body: string(body)}
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../llmkit/testdata/" + name)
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

func newTestAPI(t *testing.T, replies ...reply) (*Client, *replay) {
	t.Helper()
	rt := &replay{t: t, replies: replies}
	api, err := New(Config{
		APIKey: testKey, HTTPClient: &http.Client{Transport: rt},
		Retry: ttskit.Retry{Attempts: 3, Backoff: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	return api, rt
}

// usd is the short-context bill of grok-4.20-0309-non-reasoning.
func usd(in, out int) float64 { return float64(in)*1.25e-6 + float64(out)*2.50e-6 }

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

type extraction struct {
	bible domain.StoryBible
	est   float64
	err   error
	call  ports.LLMCall
	name  string
}

func (x extraction) cost() float64 {
	var sum float64
	for _, at := range x.call.Attempts {
		sum += at.CostUSD
	}
	return sum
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
	return extraction{bible: b, est: est, err: err, call: call, name: a.Name()}
}

func TestExtractBibleFirstTry(t *testing.T) {
	api, rt := newTestAPI(t, answer(t, fixture(t, "bible_ok.json"), "stop", 1200, 900))
	x := extract(t, api)
	if x.err != nil {
		t.Fatal(x.err)
	}
	if len(x.bible.Characters) != 2 || x.bible.Characters[0].Name != "Аки" || x.bible.Version != 1 {
		t.Errorf("unexpected bible %+v", x.bible)
	}
	if len(x.call.Attempts) != 1 || !near(x.cost(), usd(1200, 900)) || x.call.Provider != x.name {
		t.Errorf("call %+v, want 1 attempt costing $%v by %s", x.call, usd(1200, 900), x.name)
	}
	if !strings.HasPrefix(x.name, "grok/"+DefaultModel+"/bible-") {
		t.Errorf("name %q must name the provider, model and prompt", x.name)
	}
	if x.est < x.cost() {
		t.Errorf("estimate $%v is below the bill $%v", x.est, x.cost())
	}
	req := rt.requests[0]
	if req.path != "/v1/chat/completions" || req.header.Get("authorization") != "Bearer "+testKey {
		t.Errorf("request %s with headers %v", req.path, req.header)
	}
	if req.req.Model != DefaultModel || req.req.MaxCompletionTokens != llmkit.BibleMaxTokens {
		t.Errorf("request params %+v", req.req)
	}
	m := req.req.Messages
	if len(m) != 2 || m[0].Role != "system" || m[1].Role != "user" ||
		!strings.Contains(m[0].Content, "story_bible.schema.json") || !strings.Contains(m[1].Content, "Ты опять опоздала") {
		t.Errorf("messages do not carry the schema and the chapter: %+v", m)
	}
}

func TestExtractBibleRetriesWithValidationErrors(t *testing.T) {
	bad := fixture(t, "bible_bad.json")
	api, rt := newTestAPI(t, answer(t, bad, "stop", 1000, 300), answer(t, fixture(t, "bible_ok.json"), "stop", 1500, 900))
	x := extract(t, api)
	if x.err != nil {
		t.Fatal(x.err)
	}
	if len(x.call.Attempts) != 2 || !x.call.Attempts[0].Rejected || x.call.Attempts[1].Rejected ||
		!near(x.cost(), usd(1000, 300)+usd(1500, 900)) || x.est < x.cost() {
		t.Errorf("call %+v, estimate $%v", x.call, x.est)
	}
	m := rt.requests[1].req.Messages
	if len(m) != 4 || m[2].Role != "assistant" || m[2].Content != bad || m[3].Role != "user" {
		t.Fatalf("retry conversation %+v, want system, user, the bad answer, feedback", m)
	}
	if !strings.Contains(m[3].Content, `missing required property "appearance"`) {
		t.Errorf("feedback does not say what was wrong:\n%s", m[3].Content)
	}
}

func TestProviderErrors(t *testing.T) {
	ok := func(t *testing.T) reply { return answer(t, fixture(t, "bible_ok.json"), "stop", 1200, 900) }
	unavailable := reply{status: http.StatusServiceUnavailable, body: `{"error":"overloaded"}`}
	refusal := func(t *testing.T) reply {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": nil, "refusal": "I can't help with that."}}},
			"usage":   map[string]int{"prompt_tokens": 800, "completion_tokens": 10, "total_tokens": 810},
		})
		return reply{status: http.StatusOK, body: string(body)}
	}
	tests := []struct {
		name         string
		replies      func(t *testing.T) []reply
		wantErr      error
		wantRequests int
		wantCost     float64
		estimated    bool // cost unknown: one attempt booked at its upper bound
	}{
		{
			name: "bad request is not retried",
			replies: func(*testing.T) []reply {
				return []reply{{status: 400, body: `{"code":"Client specified an invalid argument","error":"bad"}`}}
			},
			wantErr: ErrProvider, wantRequests: 1,
		},
		{
			name:         "unavailable, then answered",
			replies:      func(t *testing.T) []reply { return []reply{unavailable, ok(t)} },
			wantRequests: 2, wantCost: usd(1200, 900),
		},
		{
			name:    "unavailable until retries run out",
			replies: func(*testing.T) []reply { return []reply{unavailable, unavailable, unavailable} },
			wantErr: ErrProvider, wantRequests: 3,
		},
		{
			name:    "connection lost after sending: maybe billed, not retried",
			replies: func(*testing.T) []reply { return []reply{{err: errors.New("connection reset")}} },
			wantErr: llmkit.ErrMaybeBilled, wantRequests: 1, estimated: true,
		},
		{
			name: "could not connect: not billed",
			replies: func(*testing.T) []reply {
				dial := reply{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
				return []reply{dial, dial, dial}
			},
			wantErr: errors.New("connection refused"), wantRequests: 3,
		},
		{
			name:    "paid answer that cannot be read",
			replies: func(*testing.T) []reply { return []reply{{status: http.StatusOK, body: `{"choices": [{"mess`}} },
			wantErr: llmkit.ErrMaybeBilled, wantRequests: 1, estimated: true,
		},
		{
			name:    "answer without usage",
			replies: func(*testing.T) []reply { return []reply{{status: http.StatusOK, body: `{"choices": []}`}} },
			wantErr: llmkit.ErrMaybeBilled, wantRequests: 1, estimated: true,
		},
		{
			name: "billed answer without choices",
			replies: func(*testing.T) []reply {
				return []reply{{status: http.StatusOK, body: `{"choices": [], "usage": {"prompt_tokens": 700, "completion_tokens": 0, "total_tokens": 700}}`}}
			},
			wantErr: llmkit.ErrBilled, wantRequests: 1, wantCost: usd(700, 0),
		},
		{
			name:    "refusal is billed and not retried",
			replies: func(t *testing.T) []reply { return []reply{refusal(t)} },
			wantErr: ports.ErrContentPolicy, wantRequests: 1, wantCost: usd(800, 10),
		},
		{
			name:    "content filter is a refusal",
			replies: func(t *testing.T) []reply { return []reply{answer(t, "", "content_filter", 800, 0)} },
			wantErr: ports.ErrContentPolicy, wantRequests: 1, wantCost: usd(800, 0),
		},
		{
			name: "truncated answer is billed and not retried",
			replies: func(t *testing.T) []reply {
				return []reply{answer(t, `{"version": 1, "charac`, "length", 800, 8000)}
			},
			wantErr: llmkit.ErrTruncated, wantRequests: 1, wantCost: usd(800, 8000),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api, rt := newTestAPI(t, tc.replies(t)...)
			x := extract(t, api)
			switch {
			case tc.wantErr == nil && x.err != nil:
				t.Fatalf("want success, got %v", x.err)
			case tc.wantErr != nil && !errors.Is(x.err, tc.wantErr) && (x.err == nil || !strings.Contains(x.err.Error(), tc.wantErr.Error())):
				t.Fatalf("want %v, got %v", tc.wantErr, x.err)
			}
			if x.err != nil && strings.Contains(x.err.Error(), testKey) {
				t.Errorf("the API key leaked into the error: %v", x.err)
			}
			if len(rt.requests) != tc.wantRequests {
				t.Errorf("%d requests, want %d", len(rt.requests), tc.wantRequests)
			}
			at := x.call.Attempts
			switch {
			case tc.estimated:
				if len(at) != 1 || !at[0].Estimated || !at[0].Rejected || x.cost() <= 0 || x.est < x.cost() {
					t.Errorf("want one estimated attempt within the estimate $%v, got %+v", x.est, at)
				}
			case !near(x.cost(), tc.wantCost) || x.est < x.cost():
				t.Errorf("cost $%v (estimate $%v), want $%v", x.cost(), x.est, tc.wantCost)
			}
			for i, a := range at {
				if a.Rejected != (x.err != nil || i < len(at)-1) {
					t.Errorf("attempt %d: rejected=%v with error %v", i+1, a.Rejected, x.err)
				}
			}
		})
	}
}

// Cached input is billed at its own rate, reasoning tokens reported only in
// total_tokens are billed as output, and a prompt at the long-context
// threshold moves every token of the request to the long rates.
func TestCost(t *testing.T) {
	p, _ := priceFor(DefaultModel)
	tests := []struct {
		name string
		u    usage
		want float64
	}{
		{"plain", usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}, 1000*1.25e-6 + 500*2.5e-6},
		{"cached", func() usage {
			u := usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500}
			u.PromptTokensDetails.CachedTokens = 400
			return u
		}(), 600*1.25e-6 + 400*0.20e-6 + 500*2.5e-6},
		{"reasoning outside completion", usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1700}, 1000*1.25e-6 + 700*2.5e-6},
		{"long context", usage{PromptTokens: 200_000, CompletionTokens: 100, TotalTokens: 200_100}, 200_000*2.5e-6 + 100*5e-6},
		{"just below", usage{PromptTokens: 199_999, CompletionTokens: 100, TotalTokens: 200_099}, 199_999*1.25e-6 + 100*2.5e-6},
	}
	for _, tc := range tests {
		if got := p.cost(tc.u); math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("%s: $%.8f, want $%.8f", tc.name, got, tc.want)
		}
	}
	if p.worstCase(200_000, 0) < p.cost(usage{PromptTokens: 200_000, TotalTokens: 200_000}) {
		t.Error("worst case is below the long-context bill")
	}
}

// The estimate is the worst case ADR-0008 documents, here with Grok's
// numbers: 3 attempts, input $1.25/MTok, output $2.50/MTok, 1024 tokens of
// framing per request, feedback capped at 4096 bytes, retry k resending k
// answers of max_tokens each.
func TestEstimateIsTheDocumentedWorstCase(t *testing.T) {
	api, err := New(Config{APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := NewAnalyzer(api)
	w, _ := NewScreenwriter(api)
	bible, err := a.Task([]domain.Chapter{demoChapter(t)}, domain.StoryBible{})
	if err != nil {
		t.Fatal(err)
	}
	scenes, err := w.Task(ports.ScenesRequest{Chapter: demoChapter(t), Bible: demoBible(t), Mode: domain.ModeDramatization, TargetSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []llmkit.Task{bible, scenes} {
		base := len(tk.System) + len(tk.Prompt) + 1024
		in := 3*base + (0+1+2)*(tk.MaxTokens+4096+1024)
		out := 3 * tk.MaxTokens
		want := float64(in)*1.25e-6 + float64(out)*2.50e-6
		if got := llmkit.Estimate(api, tk); math.Abs(got-want) > 1e-9 {
			t.Errorf("%s: estimate $%.6f, want $%.6f", tk.Step, got, want)
		}
	}
}

func TestNewValidatesConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want error
	}{
		{"no key", Config{}, ErrNoAPIKey},
		{"reasoning model: no bound on its bill", Config{APIKey: testKey, Model: "grok-4.7"}, ErrUnknownModel},
		{"unknown model", Config{APIKey: testKey, Model: "grok-unknown"}, ErrUnknownModel},
		{"zero attempts", Config{APIKey: testKey, MaxAttempts: -1}, nil},
	}
	for _, tc := range tests {
		_, err := New(tc.cfg)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: want %v, got %v", tc.name, tc.want, err)
		}
	}
}

// A redirect is never followed: the Authorization header would go with it
// to the same host, the user's chapter to any host.
func TestRedirectIsNotFollowed(t *testing.T) {
	moved := reply{status: http.StatusTemporaryRedirect, header: http.Header{"Location": []string{"https://elsewhere.example/v1/chat/completions"}}}
	rt := &replay{t: t, replies: []reply{moved}}
	api, err := New(Config{APIKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	api.http.Transport = rt // the default client, with its redirect policy
	x := extract(t, api)
	if !errors.Is(x.err, ErrProvider) || len(rt.requests) != 1 || x.cost() != 0 {
		t.Fatalf("want one unbilled request and ErrProvider, got %d, $%v, %v", len(rt.requests), x.cost(), x.err)
	}
}

func TestWriteScenes(t *testing.T) {
	api, rt := newTestAPI(t,
		answer(t, fixture(t, "scenes_unknown_char.json"), "stop", 2500, 1500),
		answer(t, "```json\n"+fixture(t, "scenes_ok.json")+"```", "stop", 4200, 1400),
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
	cost := call.Attempts[0].CostUSD + call.Attempts[1].CostUSD
	if len(call.Attempts) != 2 || !near(cost, usd(2500, 1500)+usd(4200, 1400)) || est < cost {
		t.Errorf("call %+v, estimate $%v", call, est)
	}
	if len(scenes) != 1 || len(scenes[0].Shots) != 2 {
		t.Fatalf("unexpected scenes %+v", scenes)
	}
	if fb := rt.requests[1].req.Messages[3].Content; !strings.Contains(fb, `character "char-3" is not in the story bible`) {
		t.Errorf("feedback does not name the unknown character:\n%s", fb)
	}
	if got := rt.requests[0].req.MaxCompletionTokens; got != llmkit.ScenesMaxTokens {
		t.Errorf("max_completion_tokens %d, want %d", got, llmkit.ScenesMaxTokens)
	}
	if fmt.Sprint(w.Name()) == "" || !strings.HasPrefix(w.Name(), "grok/") {
		t.Errorf("name %q", w.Name())
	}
}
