package ttskit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Retry bounds how often a failed call is repeated. A TTS call is paid, so
// only failures that cannot have been billed are retried: 429, 5xx (assumed
// unbilled, docs/adr/0006-run-budget.md) and a connection that failed before
// the request was sent. A 4xx, a timeout or a body cut off mid-read is
// returned at once: the provider may already have done and billed the work,
// and the budget reserved one call, not several.
type Retry struct {
	Attempts int           // total tries, at least 1
	Backoff  time.Duration // wait before the 2nd try; doubles after each
}

// DefaultRetry tries three times, waiting 1 s and then 2 s.
var DefaultRetry = Retry{Attempts: 3, Backoff: time.Second}

// StatusError is a non-2xx answer from a provider.
type StatusError struct {
	Provider string
	Status   int
	Body     string // start of the response body, for diagnosis
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.Status, e.Body)
}

// Response is a successful answer.
type Response struct {
	Body   []byte
	Header http.Header
}

// Do sends the request built by newReq until it succeeds, fails for good or
// runs out of attempts.
func (r Retry) Do(ctx context.Context, client *http.Client, provider string, newReq func() (*http.Request, error)) (Response, error) {
	attempts := max(r.Attempts, 1)
	wait := r.Backoff
	var last error
	for i := range attempts {
		if i > 0 {
			if err := sleep(ctx, wait); err != nil {
				return Response{}, fmt.Errorf("%w (after %d attempts, last: %w)", err, i, last)
			}
			wait *= 2
		}
		req, err := newReq()
		if err != nil {
			return Response{}, fmt.Errorf("%s: build request: %w", provider, err)
		}
		resp, err := send(client, req, provider)
		if err == nil {
			return resp, nil
		}
		last = err
		if ctx.Err() != nil || !unbilled(err) {
			return Response{}, err
		}
	}
	return Response{}, fmt.Errorf("gave up after %d attempts: %w", attempts, last)
}

// unbilled reports whether a failed call certainly did no paid work.
func unbilled(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status == http.StatusTooManyRequests || se.Status >= 500
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func send(client *http.Client, req *http.Request, provider string) (Response, error) {
	resp, err := client.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("%s: %w", provider, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Response{}, fmt.Errorf("%s: read response: %w", provider, err)
	}
	if resp.StatusCode/100 != 2 {
		return Response{}, &StatusError{Provider: provider, Status: resp.StatusCode, Body: excerpt(body)}
	}
	return Response{Body: body, Header: resp.Header}, nil
}

func excerpt(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = s[:300]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
