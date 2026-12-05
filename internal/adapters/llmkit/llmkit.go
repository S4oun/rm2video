// Package llmkit is what every LLM adapter shares: the StoryAnalyzer and
// Screenwriter prompts, validation of the answers against the contract
// schemas in contracts/ and the domain rules, the retry loop that sends the
// problems back to the model, and the worst-case estimate of that loop
// (docs/adr/0008-llm-adapters.md, docs/adr/0017-grok-llm.md).
//
// A provider package implements Backend, one request to its API, and hands
// it to NewAnalyzer and NewScreenwriter. It owns its wire format, prices and
// HTTP; this package owns everything that must not differ between providers.
package llmkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"rm2video/internal/ports"
)

const (
	// RequestOverheadTokens covers what a request costs beyond the bytes of
	// our own text: message framing, role markers, the API's own system
	// additions. A generous constant; see Estimate.
	RequestOverheadTokens = 1024
	// MaxFeedbackBytes caps the validation feedback sent on a retry.
	MaxFeedbackBytes = 4096
	// feedbackProblems caps how many problems a retry quotes back.
	feedbackProblems = 20
)

var (
	// ErrSchema means no response passed validation within MaxAttempts.
	ErrSchema = errors.New("LLM output failed the contract schema")
	// ErrTruncated means the response hit the output limit and is
	// incomplete.
	ErrTruncated = errors.New("LLM response truncated at max_tokens")
	// ErrMaybeBilled marks a failure after the request may have been
	// processed: a 2xx answer that could not be read, or a connection lost
	// after sending. The attempt is booked at its upper bound.
	ErrMaybeBilled = errors.New("the request may have been billed")
	// ErrBilled marks a failure of a response that was billed and whose
	// cost is known, returned in Reply.CostUSD: a body that decoded but
	// cannot be used. The attempt is booked at that cost.
	ErrBilled = errors.New("the failed response was billed")
)

// Stop is how a model response ended.
type Stop int

const (
	// StopDone is a complete answer.
	StopDone Stop = iota
	// StopRefusal is a refusal on content policy grounds: billed, not
	// retried, reported as ports.ErrContentPolicy.
	StopRefusal
	// StopTruncated is an answer cut off at the output limit: billed, not
	// retried, reported as ErrTruncated.
	StopTruncated
)

// Reply is one billed model response.
type Reply struct {
	Text    string
	Stop    Stop
	CostUSD float64
	// OutputTokens is the billed output, reasoning included. A retry
	// resends the answer, so it bounds the answer's input tokens there.
	OutputTokens int
	// Raw is the answer in the provider's own format, for a backend that
	// must echo it back unchanged (Claude thinking blocks). Others use Text.
	Raw json.RawMessage
}

// Round is one rejected answer and the feedback sent after it.
type Round struct {
	Reply    Reply
	Feedback string
}

// Conversation is everything a backend needs for one request: the fixed
// prompt and the rounds of answers and feedback so far.
type Conversation struct {
	System    string
	Prompt    string
	Rounds    []Round
	MaxTokens int // output limit of the response
}

// Backend is one LLM provider and model.
type Backend interface {
	// Name identifies the provider and every setting that changes the
	// answer to the same prompt. It is part of the cache key.
	Name() string
	// MaxAttempts caps model responses per call, the first one included.
	MaxAttempts() int
	// WorstCase bounds what a request with at most inputTokens of input and
	// outputTokens of output can be billed. With an inputTokens summed over
	// several requests it must still bound their sum.
	WorstCase(inputTokens, outputTokens int) float64
	// Complete sends one request, resending it only where the provider
	// cannot have billed it. An error wrapping ErrMaybeBilled means the
	// request may have been billed at an unknown cost; ErrBilled means the
	// returned Reply.CostUSD was billed; any other error means no bill.
	Complete(ctx context.Context, c Conversation) (Reply, error)
}

// Task is one structured LLM call: the prompt and how to check the answer.
type Task struct {
	Step      string // "bible" or "scenes", for errors
	System    string
	Prompt    string
	MaxTokens int
	// Check validates a response text against the contract schema and the
	// domain rules. It returns the problems to send back to the model, or
	// none if the text is accepted; the caller keeps the decoded result.
	Check func(text string) []string
}

// Estimate bounds what Run(t) can be billed, every retry included, so the
// run budget can refuse the call before it is made (ADR-0006).
//
// Input tokens are bounded by input bytes: a token covers at least one byte
// of UTF-8, and RequestOverheadTokens covers framing. Retry k (from 0)
// resends the conversation so far: the prompt, k earlier responses of at
// most MaxTokens tokens each, and k feedback messages. Output is bounded by
// MaxTokens, which the backend must make include reasoning.
func Estimate(b Backend, t Task) float64 {
	base := len(t.System) + len(t.Prompt) + RequestOverheadTokens
	perRetry := t.MaxTokens + MaxFeedbackBytes + RequestOverheadTokens
	var in, out int
	for k := 0; k < b.MaxAttempts(); k++ {
		in += base + k*perRetry
		out += t.MaxTokens
	}
	return b.WorstCase(in, out)
}

// Run makes the call and retries invalid responses with the problems found,
// at most MaxAttempts responses in total. Every billed response becomes an
// attempt of the returned LLMCall, also when Run fails.
func Run(ctx context.Context, b Backend, t Task) (ports.LLMCall, error) {
	call := ports.LLMCall{Provider: b.Name()}
	conv := Conversation{System: t.System, Prompt: t.Prompt, MaxTokens: t.MaxTokens}
	// resent bounds the input tokens of the conversation after the prompt,
	// the same way Estimate does, but with the real output sizes.
	resent := 0
	var problems []string
	for n := 1; n <= b.MaxAttempts(); n++ {
		fail := func(err error) (ports.LLMCall, error) {
			return call, fmt.Errorf("%s: %s attempt %d: %w", t.Step, b.Name(), n, err)
		}
		reply, err := b.Complete(ctx, conv)
		switch {
		case errors.Is(err, ErrMaybeBilled):
			// Possibly billed, cost unknown: book the attempt's upper bound.
			in := len(t.System) + len(t.Prompt) + RequestOverheadTokens + resent
			call.Attempts = append(call.Attempts, ports.LLMAttempt{
				CostUSD: b.WorstCase(in, t.MaxTokens), Rejected: true, Estimated: true,
			})
			return fail(err)
		case errors.Is(err, ErrBilled):
			call.Attempts = append(call.Attempts, ports.LLMAttempt{CostUSD: reply.CostUSD, Rejected: true})
			return fail(err)
		case err != nil:
			return fail(err) // not billed: an API error status or no connection
		}
		billed := ports.LLMAttempt{CostUSD: reply.CostUSD, Rejected: true}
		switch reply.Stop {
		case StopRefusal:
			call.Attempts = append(call.Attempts, billed)
			return fail(ports.ErrContentPolicy)
		case StopTruncated:
			call.Attempts = append(call.Attempts, billed)
			return fail(fmt.Errorf("%w (max_tokens %d)", ErrTruncated, t.MaxTokens))
		}
		problems = t.Check(reply.Text)
		billed.Rejected = len(problems) > 0
		call.Attempts = append(call.Attempts, billed)
		if !billed.Rejected {
			return call, nil
		}
		fb := Feedback(problems)
		conv.Rounds = append(conv.Rounds, Round{Reply: reply, Feedback: fb})
		resent += reply.OutputTokens + len(fb) + RequestOverheadTokens
	}
	shown := problems
	if len(shown) > 3 {
		shown = shown[:3]
	}
	return call, fmt.Errorf("%s: %s: %w after %d attempts: %s",
		t.Step, b.Name(), ErrSchema, b.MaxAttempts(), strings.Join(shown, "; "))
}

// Feedback is the retry message: what was wrong and what to send instead.
// It never exceeds MaxFeedbackBytes, which Estimate counts on.
func Feedback(problems []string) string {
	var b strings.Builder
	b.WriteString("Your previous response failed validation:\n")
	for i, p := range problems {
		if i == feedbackProblems {
			fmt.Fprintf(&b, "- and %d more problems\n", len(problems)-i)
			break
		}
		line := "- " + p + "\n"
		if b.Len()+len(line) > MaxFeedbackBytes-200 {
			b.WriteString("- and more problems\n")
			break
		}
		b.WriteString(line)
	}
	b.WriteString("Fix every problem and return the whole corrected JSON document only: no prose, no Markdown code fences.")
	return b.String()
}

// extractJSON returns the JSON document in a response text. Models
// sometimes wrap it in a Markdown code fence despite the instructions; the
// fence is dropped, anything else is left to the validator to reject.
func extractJSON(text string) []byte {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "```") && strings.HasSuffix(t, "```") && len(t) >= 6 {
		t = strings.TrimSuffix(t, "```")
		if nl := strings.IndexByte(t, '\n'); nl >= 0 {
			t = t[nl+1:] // drops the opening fence and its language tag
		} else {
			t = strings.TrimPrefix(t, "```")
		}
	}
	return []byte(strings.TrimSpace(t))
}

// promptID names a prompt by a hash of its fixed text, the schema included.
// It goes into Name and so into the cache key: a changed prompt or contract
// never reuses results of the old one, even if nobody bumps a version.
func promptID(step string, templates ...string) string {
	h := sha256.New()
	for _, t := range templates {
		h.Write([]byte(t))
		h.Write([]byte{0})
	}
	return step + "-" + hex.EncodeToString(h.Sum(nil))[:12]
}
