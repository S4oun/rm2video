// Package grok is the xAI Grok API backend of the LLM ports, StoryAnalyzer
// and Screenwriter (docs/adr/0017-grok-llm.md). It speaks the stateless,
// OpenAI-compatible Chat Completions endpoint with plain stdlib HTTP.
//
// Prompts, validation and the retry loop live in llmkit and are the same
// for every provider; this package owns the wire format, prices and
// resends of the Grok API.
//
// Only non-reasoning models are priced. On Chat Completions the output
// limit, max_completion_tokens, caps the visible answer but not reasoning
// tokens, so a reasoning model has no upper bound on its bill and the run
// budget could not protect it (docs/adr/0006-run-budget.md).
package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"rm2video/internal/adapters/llmkit"
	"rm2video/internal/adapters/ttskit"
)

const (
	// DefaultModel is the Grok model used when Config.Model is empty.
	DefaultModel = "grok-4.20-0309-non-reasoning"
	// DefaultBaseURL is the xAI API.
	DefaultBaseURL = "https://api.x.ai"

	defaultMaxAttempts = 3
	defaultHTTPTimeout = 10 * time.Minute
	maxResponseBytes   = 16 << 20
	// longContextTokens is where xAI bills every token of a request at its
	// long-context rates: when the prompt reaches it.
	longContextTokens = 200_000
)

var (
	// ErrNoAPIKey means the adapter was built without an API key.
	ErrNoAPIKey = errors.New("grok: API key is empty")
	// ErrUnknownModel means the model has no entry in the price table, so
	// its calls cannot be estimated and must not be made (ADR-0006).
	ErrUnknownModel = errors.New("grok: model has no known price")
	// ErrProvider wraps every non-2xx answer of the API.
	ErrProvider = errors.New("grok: API error")
)

// rates is USD per token at one context tier.
type rates struct{ input, cachedInput, output float64 }

// price is a model's short- and long-context rates.
type price struct{ short, long rates }

// priceFor is the xAI list price per model, from the official pricing page
// (docs.x.ai/developers/pricing) as of 2026-12-05. A model missing here
// cannot be used: without a price the run budget cannot protect anything,
// and reasoning models are left out on purpose (see the package doc).
func priceFor(model string) (price, bool) {
	const perMTok = 1e-6
	prices := map[string]price{
		"grok-4.20-0309-non-reasoning": {
			short: rates{input: 1.25 * perMTok, cachedInput: 0.20 * perMTok, output: 2.50 * perMTok},
			long:  rates{input: 2.50 * perMTok, cachedInput: 0.40 * perMTok, output: 5.00 * perMTok},
		},
	}
	p, ok := prices[model]
	return p, ok
}

func knownModels() string { return "grok-4.20-0309-non-reasoning" }

func (p price) at(promptTokens int) rates {
	if promptTokens >= longContextTokens {
		return p.long
	}
	return p.short
}

// cost is what one response with this usage is billed. Output counts
// reasoning tokens too: total_tokens minus the prompt, if that is more than
// completion_tokens, since the API does not say whether completion_tokens
// includes them.
func (p price) cost(u usage) float64 {
	r := p.at(u.PromptTokens)
	cached := min(max(u.PromptTokensDetails.CachedTokens, 0), u.PromptTokens)
	out := max(u.CompletionTokens, u.TotalTokens-u.PromptTokens, 0)
	return float64(u.PromptTokens-cached)*r.input + float64(cached)*r.cachedInput + float64(out)*r.output
}

// worstCase bounds what inputTokens and outputTokens can be billed. Input
// is priced at the full input rate. inputTokens at or past the long-context
// threshold takes the long rates: for one request that is the rule, for a
// sum over requests it can only overstate.
func (p price) worstCase(inputTokens, outputTokens int) float64 {
	r := p.at(inputTokens)
	return float64(inputTokens)*r.input + float64(outputTokens)*r.output
}

// Config configures the Grok API adapter. Only APIKey is required.
type Config struct {
	// APIKey is sent in the Authorization header and nowhere else: it is
	// never part of an error, a log line or a cache key.
	APIKey string
	// Model defaults to DefaultModel. It must have a known price.
	Model string
	// MaxAttempts caps model responses per call, the first one included,
	// when responses fail validation. Defaults to 3. Every attempt is
	// billed, and the estimate assumes all of them are made.
	MaxAttempts int
	// Retry bounds resends of one request. Only failures that cannot have
	// been billed are resent: 429, 5xx and a failure to connect. Defaults
	// to ttskit.DefaultRetry.
	Retry   ttskit.Retry
	BaseURL string // defaults to DefaultBaseURL
	// HTTPClient defaults to a client with a 10 minute timeout that does
	// not follow redirects. A client given here is used as is.
	HTTPClient *http.Client
}

// Client calls the Grok Chat Completions API and implements
// llmkit.Backend. Build it with New and hand it to NewAnalyzer and
// NewScreenwriter. It is safe for concurrent use.
type Client struct {
	apiKey      string
	model       string
	baseURL     string
	maxAttempts int
	retry       ttskit.Retry
	price       price
	http        *http.Client
}

// New validates cfg and fills in defaults.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, ErrNoAPIKey
	}
	c := &Client{
		apiKey: cfg.APIKey, model: cfg.Model, baseURL: cfg.BaseURL,
		maxAttempts: cfg.MaxAttempts, retry: cfg.Retry, http: cfg.HTTPClient,
	}
	if c.model == "" {
		c.model = DefaultModel
	}
	p, ok := priceFor(c.model)
	if !ok {
		return nil, fmt.Errorf("%w: %q (known: %s; reasoning models are not supported, see docs/adr/0017-grok-llm.md)",
			ErrUnknownModel, c.model, knownModels())
	}
	c.price = p
	if c.baseURL == "" {
		c.baseURL = DefaultBaseURL
	}
	c.baseURL = strings.TrimRight(c.baseURL, "/")
	if c.maxAttempts == 0 {
		c.maxAttempts = defaultMaxAttempts
	}
	if c.maxAttempts < 1 {
		return nil, errors.New("grok: MaxAttempts must be at least 1")
	}
	if c.retry.Attempts == 0 {
		c.retry = ttskit.DefaultRetry
	}
	if c.http == nil {
		c.http = ttskit.NewClient(defaultHTTPTimeout)
	}
	return c, nil
}

// Name identifies the provider and model; llmkit adds the prompt on top.
func (c *Client) Name() string { return "grok/" + c.model }

// MaxAttempts caps model responses per call.
func (c *Client) MaxAttempts() int { return c.maxAttempts }

// WorstCase bounds the bill of inputTokens and outputTokens.
func (c *Client) WorstCase(inputTokens, outputTokens int) float64 {
	return c.price.worstCase(inputTokens, outputTokens)
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type request struct {
	Model               string    `json:"model"`
	Messages            []message `json:"messages"`
	MaxCompletionTokens int       `json:"max_completion_tokens"`
}

type usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type response struct {
	Choices []struct {
		Message struct {
			Content *string `json:"content"`
			Refusal *string `json:"refusal"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

// Complete sends the conversation as one Chat Completions request:
// system, the prompt, then each rejected answer and its feedback.
func (c *Client) Complete(ctx context.Context, conv llmkit.Conversation) (llmkit.Reply, error) {
	msgs := []message{{Role: "system", Content: conv.System}, {Role: "user", Content: conv.Prompt}}
	for _, r := range conv.Rounds {
		msgs = append(msgs, message{Role: "assistant", Content: r.Reply.Text}, message{Role: "user", Content: r.Feedback})
	}
	body, err := json.Marshal(request{Model: c.model, Messages: msgs, MaxCompletionTokens: conv.MaxTokens})
	if err != nil {
		return llmkit.Reply{}, fmt.Errorf("grok: encode request: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return llmkit.Reply{}, fmt.Errorf("grok: not sent: %w", err)
	}
	resp, err := c.retry.Do(ctx, c.http, "grok", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", "Bearer "+c.apiKey)
		return req, nil
	})
	if err != nil {
		var se *ttskit.StatusError
		if errors.As(err, &se) {
			return llmkit.Reply{}, fmt.Errorf("%w: %w", ErrProvider, err)
		}
		if errors.Is(err, ttskit.ErrMaybeBilled) {
			return llmkit.Reply{}, fmt.Errorf("%w: %w", llmkit.ErrMaybeBilled, err)
		}
		return llmkit.Reply{}, err // not billed: no connection, or cancelled before sending
	}
	return c.reply(resp.Body)
}

// reply reads a 2xx answer. One that cannot be read may still have been
// billed, so it is booked at its bound; one without usage likewise.
func (c *Client) reply(raw []byte) (llmkit.Reply, error) {
	if len(raw) > maxResponseBytes {
		return llmkit.Reply{}, fmt.Errorf("grok: response larger than %d bytes: %w", maxResponseBytes, llmkit.ErrMaybeBilled)
	}
	var r response
	if err := json.Unmarshal(raw, &r); err != nil {
		return llmkit.Reply{}, fmt.Errorf("grok: decode response: %w: %w", llmkit.ErrMaybeBilled, err)
	}
	if r.Usage == nil || r.Usage.PromptTokens <= 0 {
		// Every request has a prompt; usage without one is not a bill.
		return llmkit.Reply{}, fmt.Errorf("grok: response has no usage: %w", llmkit.ErrMaybeBilled)
	}
	u := *r.Usage
	reply := llmkit.Reply{
		CostUSD:      c.price.cost(u),
		OutputTokens: max(u.CompletionTokens, u.TotalTokens-u.PromptTokens, 0),
	}
	if len(r.Choices) == 0 {
		return reply, fmt.Errorf("grok: response has no choices: %w", llmkit.ErrBilled)
	}
	ch := r.Choices[0]
	if ch.Message.Refusal != nil && *ch.Message.Refusal != "" {
		reply.Stop = llmkit.StopRefusal
		return reply, nil
	}
	switch ch.FinishReason {
	case "length":
		reply.Stop = llmkit.StopTruncated
		return reply, nil
	case "content_filter":
		reply.Stop = llmkit.StopRefusal
		return reply, nil
	}
	if ch.Message.Content != nil {
		reply.Text = *ch.Message.Content
	}
	if strings.TrimSpace(reply.Text) == "" {
		// Nothing to validate, and an empty assistant message would make
		// the retry request invalid.
		return reply, fmt.Errorf("grok: empty answer (finish_reason %q): %w", ch.FinishReason, llmkit.ErrBilled)
	}
	return reply, nil
}
