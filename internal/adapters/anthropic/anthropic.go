// Package anthropic is the Claude API (Anthropic Messages API) backend of
// the LLM ports, StoryAnalyzer and Screenwriter. It talks plain HTTP with
// the stdlib: the core takes no SDK dependency
// (docs/adr/0008-llm-adapters.md).
//
// Prompts, validation and the retry loop live in llmkit and are the same
// for every provider; this package owns the wire format, prices and
// resends of the Claude API.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"rm2video/internal/adapters/llmkit"
)

const (
	// DefaultModel is the Claude model used when Config.Model is empty.
	DefaultModel = "claude-opus-5-5"
	// DefaultBaseURL is the Claude API.
	DefaultBaseURL = "https://api.anthropic.com"
	// APIVersion is the anthropic-version header this adapter speaks.
	APIVersion = "2026-10-21"

	defaultEffort      = "medium"
	defaultMaxAttempts = 3
	defaultMaxRetries  = 2
	defaultHTTPTimeout = 10 * time.Minute
	maxResponseBytes   = 16 << 20
	maxRetryWait       = time.Minute
)

var (
	// ErrNoAPIKey means the adapter was built without an API key.
	ErrNoAPIKey = errors.New("anthropic: API key is empty")
	// ErrUnknownModel means the model has no entry in the price table, so
	// its calls cannot be estimated and must not be made (ADR-0006).
	ErrUnknownModel = errors.New("anthropic: model has no known price")
	// ErrProvider wraps every non-2xx answer of the API.
	ErrProvider = errors.New("anthropic: API error")
	// ErrSchema means no response passed validation within MaxAttempts.
	ErrSchema = llmkit.ErrSchema
	// ErrTruncated means the response hit max_tokens and is incomplete.
	ErrTruncated = llmkit.ErrTruncated
	// errMaybeBilled marks a failure after the request may have been
	// processed: a 2xx answer that could not be read, or a connection lost
	// after sending. The attempt is booked at its upper bound.
	errMaybeBilled = llmkit.ErrMaybeBilled
)

// price is USD per token. Input is the plain input rate; cache writes and
// reads are listed separately because the API bills them separately.
type price struct {
	input, output, cacheWrite, cacheRead float64
}

// priceFor is the Claude API list price per model, from the official
// model table as of 2026-11-03. A model missing here cannot be used:
// without a price the run budget cannot protect anything.
func priceFor(model string) (price, bool) {
	const perMTok = 1e-6
	switch model {
	case "claude-opus-5-5":
		return price{input: 4 * perMTok, output: 20 * perMTok, cacheWrite: 5 * perMTok, cacheRead: 0.20 * perMTok}, true
	case "claude-sonnet-5-5":
		return price{input: 2 * perMTok, output: 10 * perMTok, cacheWrite: 2.5 * perMTok, cacheRead: 0.10 * perMTok}, true
	}
	return price{}, false
}

func knownModels() string { return "claude-opus-5-5, claude-sonnet-5-5" }

// cost is what one response with this usage is billed.
func (p price) cost(u usage) float64 {
	return float64(u.InputTokens)*p.input +
		float64(u.OutputTokens)*p.output +
		float64(u.CacheCreationInputTokens)*p.cacheWrite +
		float64(u.CacheReadInputTokens)*p.cacheRead
}

// worstCase bounds what inputTokens and outputTokens can be billed. Input is
// priced at the highest input rate, so a cache write cannot exceed it.
func (p price) worstCase(inputTokens, outputTokens int) float64 {
	in := p.input
	if p.cacheWrite > in {
		in = p.cacheWrite
	}
	return float64(inputTokens)*in + float64(outputTokens)*p.output
}

// Config configures the Claude API adapter. Only APIKey is required.
type Config struct {
	// APIKey is sent in the x-api-key header and nowhere else: it is never
	// part of an error, a log line or a cache key.
	APIKey string
	// Model defaults to DefaultModel. It must have a known price.
	Model string
	// Effort is output_config.effort: low, medium, high, xhigh or max.
	// Defaults to medium, set explicitly because model defaults differ.
	Effort string
	// MaxAttempts caps model responses per call, the first one included,
	// when responses fail validation. Defaults to 3. Every attempt is
	// billed, and the estimate assumes all of them are made.
	MaxAttempts int
	// MaxRetries caps resends of one request after 408, 409, 429 or 5xx;
	// 0 means the default of 2, a negative value disables resends. Such
	// answers are not billed. Network errors are not resent: whether the
	// request was processed and billed is unknown.
	MaxRetries int
	BaseURL    string // defaults to DefaultBaseURL
	// HTTPClient defaults to a client with a 10 minute timeout. The adapter
	// uses a copy that never follows redirects.
	HTTPClient *http.Client
}

// Client calls the Claude Messages API and implements llmkit.Backend.
// Build it with New and hand it to NewAnalyzer and NewScreenwriter. It is
// safe for concurrent use.
type Client struct {
	apiKey      string
	model       string
	effort      string
	baseURL     string
	maxAttempts int
	maxRetries  int
	price       price
	http        *http.Client
	sleep       func(context.Context, time.Duration) error
}

// New validates cfg and fills in defaults.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, ErrNoAPIKey
	}
	a := &Client{
		apiKey: cfg.APIKey, model: cfg.Model, effort: cfg.Effort, baseURL: cfg.BaseURL,
		maxAttempts: cfg.MaxAttempts, maxRetries: cfg.MaxRetries, http: cfg.HTTPClient, sleep: sleepCtx,
	}
	if a.model == "" {
		a.model = DefaultModel
	}
	p, ok := priceFor(a.model)
	if !ok {
		return nil, fmt.Errorf("%w: %q (known: %s)", ErrUnknownModel, a.model, knownModels())
	}
	a.price = p
	switch a.effort {
	case "":
		a.effort = defaultEffort
	case "low", "medium", "high", "xhigh", "max":
	default:
		return nil, fmt.Errorf("anthropic: unknown effort %q", a.effort)
	}
	if a.baseURL == "" {
		a.baseURL = DefaultBaseURL
	}
	a.baseURL = strings.TrimRight(a.baseURL, "/")
	if a.maxAttempts == 0 {
		a.maxAttempts = defaultMaxAttempts
	}
	switch {
	case a.maxRetries == 0:
		a.maxRetries = defaultMaxRetries
	case a.maxRetries < 0:
		a.maxRetries = 0
	}
	if a.maxAttempts < 1 {
		return nil, fmt.Errorf("anthropic: MaxAttempts must be at least 1")
	}
	hc := http.Client{Timeout: defaultHTTPTimeout}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient // a copy: the caller's client is not changed
	}
	// Redirects are never followed. Go drops Authorization on a redirect to
	// another host, but not x-api-key: following one could send the key
	// elsewhere. A 3xx answer becomes a StatusError instead.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	a.http = &hc
	return a, nil
}

// Name identifies the provider and everything about it that changes the
// output; llmkit adds the prompt on top.
func (a *Client) Name() string { return "anthropic/" + a.model + "/" + a.effort }

// MaxAttempts caps model responses per call.
func (a *Client) MaxAttempts() int { return a.maxAttempts }

// WorstCase bounds the bill of inputTokens and outputTokens.
func (a *Client) WorstCase(inputTokens, outputTokens int) float64 {
	return a.price.worstCase(inputTokens, outputTokens)
}

// Complete sends the conversation as one Messages API request. Rejected
// answers are echoed back exactly as the API returned them, thinking
// blocks included.
func (a *Client) Complete(ctx context.Context, c llmkit.Conversation) (llmkit.Reply, error) {
	msgs := []message{userText(c.Prompt)}
	for _, r := range c.Rounds {
		msgs = append(msgs, message{Role: "assistant", Content: r.Reply.Raw}, userText(r.Feedback))
	}
	resp, err := a.complete(ctx, c.System, msgs, c.MaxTokens)
	if err != nil {
		return llmkit.Reply{}, err
	}
	reply := llmkit.Reply{CostUSD: a.price.cost(resp.Usage), OutputTokens: resp.Usage.OutputTokens, Raw: resp.Content}
	switch resp.StopReason {
	case "refusal":
		reply.Stop = llmkit.StopRefusal
		return reply, nil
	case "max_tokens":
		reply.Stop = llmkit.StopTruncated
		return reply, nil
	}
	if reply.Text, err = resp.text(); err != nil {
		return reply, fmt.Errorf("%w: %w", llmkit.ErrBilled, err)
	}
	return reply, nil
}

// message is one turn of a Messages API conversation. Content is kept raw:
// a user turn is a JSON string, an assistant turn is echoed back exactly as
// the API returned it, thinking blocks included.
type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func userText(text string) message {
	raw, _ := json.Marshal(text) // a string always marshals
	return message{Role: "user", Content: raw}
}

type request struct {
	Model        string        `json:"model"`
	MaxTokens    int           `json:"max_tokens"`
	System       string        `json:"system,omitempty"`
	Messages     []message     `json:"messages"`
	OutputConfig *outputConfig `json:"output_config,omitempty"`
}

type outputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type response struct {
	Content    json.RawMessage `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      usage           `json:"usage"`
}

// text joins the text blocks of the response; thinking blocks are skipped.
func (r response) text() (string, error) {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(r.Content, &blocks); err != nil {
		return "", fmt.Errorf("anthropic: decode content blocks: %w", err)
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String(), nil
}

// StatusError is a non-2xx answer of the API. It matches ErrProvider.
type StatusError struct {
	Status    int
	Type      string // e.g. "overloaded_error", "invalid_request_error"
	Message   string
	RequestID string
	retryWait time.Duration // from the retry-after header, if any
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d %s: %s (request-id %s)", ErrProvider, e.Status, e.Type, e.Message, e.RequestID)
}

func (e *StatusError) Unwrap() error { return ErrProvider }

func (e *StatusError) retryable() bool {
	return e.Status == http.StatusRequestTimeout || e.Status == http.StatusConflict ||
		e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// complete sends one Messages API request, resending it after a retryable
// status at most maxRetries times.
func (a *Client) complete(ctx context.Context, system string, msgs []message, maxTokens int) (response, error) {
	body, err := json.Marshal(request{
		Model: a.model, MaxTokens: maxTokens, System: system, Messages: msgs,
		OutputConfig: &outputConfig{Effort: a.effort},
	})
	if err != nil {
		return response{}, fmt.Errorf("anthropic: encode request: %w", err)
	}
	for retry := 0; ; retry++ {
		resp, err := a.post(ctx, body)
		var se *StatusError
		if err == nil || !errors.As(err, &se) || !se.retryable() || retry >= a.maxRetries {
			return resp, err
		}
		wait := se.retryWait
		if wait <= 0 {
			wait = time.Second << retry
		}
		if err := a.sleep(ctx, min(wait, maxRetryWait)); err != nil {
			return response{}, fmt.Errorf("anthropic: wait before retry: %w", err)
		}
	}
}

func (a *Client) post(ctx context.Context, body []byte) (response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return response{}, fmt.Errorf("anthropic: build request: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", APIVersion)
	req.Header.Set("x-api-key", a.apiKey)

	if err := ctx.Err(); err != nil {
		return response{}, fmt.Errorf("anthropic: not sent: %w", err)
	}
	res, err := a.http.Do(req)
	if err != nil {
		if notSent(err) {
			return response{}, fmt.Errorf("anthropic: connect: %w", err)
		}
		return response{}, fmt.Errorf("anthropic: send request: %w: %w", errMaybeBilled, err)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	_ = res.Body.Close() // fully read or failed; a close error changes nothing
	if res.StatusCode/100 != 2 {
		return response{}, statusError(res, raw)
	}
	if err != nil {
		return response{}, fmt.Errorf("anthropic: read response: %w: %w", errMaybeBilled, err)
	}
	if len(raw) > maxResponseBytes {
		return response{}, fmt.Errorf("anthropic: response larger than %d bytes: %w", maxResponseBytes, errMaybeBilled)
	}
	var out response
	if err := json.Unmarshal(raw, &out); err != nil {
		return response{}, fmt.Errorf("anthropic: decode response: %w: %w", errMaybeBilled, err)
	}
	return out, nil
}

func statusError(res *http.Response, raw []byte) *StatusError {
	e := &StatusError{Status: res.StatusCode, RequestID: res.Header.Get("request-id"), Type: "unknown_error"}
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Error.Type != "" {
		e.Type, e.Message = body.Error.Type, clip(body.Error.Message, 300)
	} else {
		e.Message = clip(strings.TrimSpace(string(raw)), 300)
	}
	if s, err := strconv.Atoi(res.Header.Get("retry-after")); err == nil && s > 0 {
		e.retryWait = time.Duration(s) * time.Second
	}
	return e
}

// notSent reports a failure to connect: the request never left, so it
// cannot have been billed.
func notSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// clip shortens s to n runes for an error message.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
