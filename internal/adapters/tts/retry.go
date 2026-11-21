package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// Retry bounds how often a failed call is repeated. Only transient
// failures are retried: network errors, 429 and 5xx. A 4xx is the caller's
// fault and is returned at once.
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

func (e *StatusError) retryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// do sends the request built by newReq until it succeeds, fails for good or
// runs out of attempts, and returns the body of the successful response.
func (r Retry) do(ctx context.Context, client *http.Client, provider string, newReq func() (*http.Request, error)) ([]byte, http.Header, error) {
	attempts := max(r.Attempts, 1)
	wait := r.Backoff
	var last error
	for i := range attempts {
		if i > 0 {
			if err := sleep(ctx, wait); err != nil {
				return nil, nil, fmt.Errorf("%w (after %d attempts, last: %w)", err, i, last)
			}
			wait *= 2
		}
		req, err := newReq()
		if err != nil {
			return nil, nil, fmt.Errorf("%s: build request: %w", provider, err)
		}
		body, header, err := send(client, req, provider)
		if err == nil {
			return body, header, nil
		}
		last = err
		var se *StatusError
		if ctx.Err() != nil || (errors.As(err, &se) && !se.retryable()) {
			return nil, nil, err
		}
	}
	return nil, nil, fmt.Errorf("gave up after %d attempts: %w", attempts, last)
}

func send(client *http.Client, req *http.Request, provider string) ([]byte, http.Header, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", provider, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: read response: %w", provider, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, nil, &StatusError{Provider: provider, Status: resp.StatusCode, Body: excerpt(body)}
	}
	return body, resp.Header, nil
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
