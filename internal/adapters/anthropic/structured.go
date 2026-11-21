package anthropic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"rm2video/internal/ports"
)

const (
	// requestOverheadTokens covers what a request costs beyond the bytes of
	// our own text: message framing, role markers, the API's own system
	// additions. A generous constant; see estimate.
	requestOverheadTokens = 1024
	// maxFeedbackBytes caps the validation feedback sent on a retry.
	maxFeedbackBytes = 4096
	// feedbackProblems caps how many problems a retry quotes back.
	feedbackProblems = 20
)

// task is one structured LLM call: the prompt and how to check the answer.
type task struct {
	step      string // "bible" or "scenes", for errors
	system    string
	prompt    string
	maxTokens int
	// check validates a response text against the contract schema and the
	// domain rules. It returns the problems to send back to the model, or
	// none if the text is accepted; the caller keeps the decoded result.
	check func(text string) []string
}

// estimate bounds what run(t) can be billed, every retry included, so the
// run budget can refuse the call before it is made (ADR-0006).
//
// Input tokens are bounded by input bytes: a token covers at least one byte
// of UTF-8, and requestOverheadTokens covers framing. Retry k (from 0)
// resends the conversation so far: the prompt, k earlier responses of at
// most maxTokens tokens each, and k feedback messages. Output is bounded by
// max_tokens, which includes thinking.
func (a *Client) estimate(t task) float64 {
	base := len(t.system) + len(t.prompt) + requestOverheadTokens
	perRetry := t.maxTokens + maxFeedbackBytes + requestOverheadTokens
	var in, out int
	for k := 0; k < a.maxAttempts; k++ {
		in += base + k*perRetry
		out += t.maxTokens
	}
	return a.price.worstCase(in, out)
}

// run makes the call and retries invalid responses with the problems found,
// at most maxAttempts responses in total. Every billed response becomes an
// attempt of the returned LLMCall, also when run fails.
func (a *Client) run(ctx context.Context, t task) (ports.LLMCall, error) {
	call := ports.LLMCall{Provider: a.name()}
	msgs := []message{userText(t.prompt)}
	// resent bounds the input tokens of the conversation after the prompt,
	// the same way estimate does, but with the real output sizes.
	resent := 0
	var problems []string
	for n := 1; n <= a.maxAttempts; n++ {
		fail := func(err error) (ports.LLMCall, error) {
			return call, fmt.Errorf("%s: %s attempt %d: %w", t.step, a.name(), n, err)
		}
		resp, err := a.complete(ctx, t.system, msgs, t.maxTokens)
		if errors.Is(err, errMaybeBilled) {
			// Possibly billed, cost unknown: book the attempt's upper bound.
			in := len(t.system) + len(t.prompt) + requestOverheadTokens + resent
			call.Attempts = append(call.Attempts, ports.LLMAttempt{
				CostUSD: a.price.worstCase(in, t.maxTokens), Rejected: true, Estimated: true,
			})
			return fail(err)
		}
		if err != nil {
			return fail(err) // not billed: an API error status or no connection
		}
		billed := ports.LLMAttempt{CostUSD: a.price.cost(resp.Usage), Rejected: true}
		switch resp.StopReason {
		case "refusal":
			call.Attempts = append(call.Attempts, billed)
			return fail(ports.ErrContentPolicy)
		case "max_tokens":
			call.Attempts = append(call.Attempts, billed)
			return fail(fmt.Errorf("%w (max_tokens %d)", ErrTruncated, t.maxTokens))
		}
		text, err := resp.text()
		if err != nil {
			call.Attempts = append(call.Attempts, billed)
			return fail(err)
		}
		problems = t.check(text)
		billed.Rejected = len(problems) > 0
		call.Attempts = append(call.Attempts, billed)
		if !billed.Rejected {
			return call, nil
		}
		fb := feedback(problems)
		msgs = append(msgs, message{Role: "assistant", Content: resp.Content}, userText(fb))
		resent += resp.Usage.OutputTokens + len(fb) + requestOverheadTokens
	}
	shown := problems
	if len(shown) > 3 {
		shown = shown[:3]
	}
	return call, fmt.Errorf("%s: %s: %w after %d attempts: %s",
		t.step, a.name(), ErrSchema, a.maxAttempts, strings.Join(shown, "; "))
}

// feedback is the retry message: what was wrong and what to send instead.
func feedback(problems []string) string {
	var b strings.Builder
	b.WriteString("Your previous response failed validation:\n")
	for i, p := range problems {
		if i == feedbackProblems {
			fmt.Fprintf(&b, "- and %d more problems\n", len(problems)-i)
			break
		}
		line := "- " + p + "\n"
		if b.Len()+len(line) > maxFeedbackBytes-200 {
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
