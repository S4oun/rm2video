package ttskit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"rm2video/internal/adapters/logkit"
	"rm2video/internal/ports"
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
	Logger   *slog.Logger  // gets one record per try; nil means no logging
}

// WithLogger returns r writing to l.
func (r Retry) WithLogger(l *slog.Logger) Retry {
	r.Logger = l
	return r
}

// DefaultRetry tries three times, waiting 1 s and then 2 s.
var DefaultRetry = Retry{Attempts: 3, Backoff: time.Second}

// ErrMaybeBilled marks a failure after which the provider may already have
// done and billed the work: a timeout, a dropped connection, a cut-off or
// unusable answer. Adapters book such a call at its estimate
// (ports.Generated.Estimated) instead of as free.
var ErrMaybeBilled = errors.New("the provider may have billed this failed call")

// NewClient is an HTTP client for a TTS provider that does not follow
// redirects. A redirect to another host would carry the API key header and
// the user's text with it (Go strips only Authorization and Cookie); a 3xx
// is returned as a StatusError instead.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// CheckPrice refuses a price that would break the budget: negative, NaN or
// infinite.
func CheckPrice(usdPer1KChars float64) error {
	if !(usdPer1KChars >= 0) || math.IsInf(usdPer1KChars, 1) { // also rejects NaN
		return fmt.Errorf("price %v per 1000 characters must be a finite amount, zero or more", usdPer1KChars)
	}
	return nil
}

// StatusError is a non-2xx answer from a provider.
type StatusError struct {
	Provider string
	Status   int
	Body     string // start of the response body, for diagnosis
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.Status, e.Body)
}

// LogText leaves out Body: a server may echo the line it was sent.
func (e *StatusError) LogText() string { return fmt.Sprintf("%s: HTTP %d", e.Provider, e.Status) }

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
	log := logkit.OrDiscard(r.Logger)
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
		start := time.Now()
		resp, err := send(client, req, provider)
		attrs := []slog.Attr{
			slog.String("provider", provider), slog.Int("attempt", i+1), slog.Duration("duration", time.Since(start)),
		}
		if err == nil {
			log.LogAttrs(ctx, slog.LevelDebug, "provider answered", append(attrs, slog.Int("bytes", len(resp.Body)))...)
			return resp, nil
		}
		log.LogAttrs(ctx, slog.LevelWarn, "provider request failed", append(attrs,
			slog.Bool("retry", unbilled(err) && ctx.Err() == nil && i+1 < attempts), slog.Any("error", ports.LogError(err)))...)
		last = err
		if !unbilled(err) {
			return Response{}, maybeBilled(err)
		}
		if ctx.Err() != nil {
			return Response{}, err
		}
	}
	return Response{}, fmt.Errorf("gave up after %d attempts: %w", attempts, last)
}

// maybeBilled marks a failure that reached the provider and is not a
// refusal: a 4xx answer did no paid work, anything else may have.
func maybeBilled(err error) error {
	var se *StatusError
	if errors.As(err, &se) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrMaybeBilled, err)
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
