package ttskit_test

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/ttskit"
	"rm2video/internal/adapters/ttskit/ttstest"
)

var fast = ttskit.Retry{Attempts: 3, Backoff: time.Millisecond}

func post(url string) func() (*http.Request, error) {
	return func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader("{}"))
	}
}

func text(status int, body string) ttstest.Answer {
	return ttstest.Answer{Status: status, ContentType: "application/json", Body: []byte(body)}
}

var audioOK = ttstest.Answer{Status: 200, ContentType: "audio/wav", Body: []byte("audio")}

// A call is retried only when it cannot have been billed; otherwise one
// reserved estimate would cover several paid calls (ADR-0006).
func TestRetryOnlyUnbilledFailures(t *testing.T) {
	tests := []struct {
		name      string
		answers   []ttstest.Answer
		wantCalls int
		wantOK    bool
		wantCode  int
	}{
		{"success", []ttstest.Answer{audioOK}, 1, true, 0},
		{"rate limit, then success", []ttstest.Answer{text(429, "slow down"), audioOK}, 2, true, 0},
		{"server error, then success", []ttstest.Answer{text(503, "busy"), audioOK}, 2, true, 0},
		{"server error every time", []ttstest.Answer{text(500, "boom")}, 3, false, 500},
		{"bad request is final", []ttstest.Answer{text(400, "no"), audioOK}, 1, false, 400},
		{"auth error is final", []ttstest.Answer{text(401, "key"), audioOK}, 1, false, 401},
		{"body cut mid-download is final", []ttstest.Answer{{Status: 200, ContentType: "audio/pcm", Body: make([]byte, 1000), Cut: 10}, audioOK}, 1, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := ttstest.New(t, tc.answers...)
			resp, err := fast.Do(context.Background(), http.DefaultClient, "prov", post(rep.URL))
			if rep.Calls() != tc.wantCalls {
				t.Errorf("calls = %d, want %d", rep.Calls(), tc.wantCalls)
			}
			if tc.wantOK {
				if err != nil || string(resp.Body) != "audio" {
					t.Fatalf("want audio, got %q, %v", resp.Body, err)
				}
				return
			}
			if err == nil {
				t.Fatal("want an error")
			}
			// Only a failure after the provider may have worked is
			// marked: not a refusal, not an exhausted retry of unbilled
			// failures.
			if maybe := errors.Is(err, ttskit.ErrMaybeBilled); maybe != (tc.wantCode == 0) {
				t.Errorf("ErrMaybeBilled = %v for %v", maybe, err)
			}
			var se *ttskit.StatusError
			if tc.wantCode != 0 && (!errors.As(err, &se) || se.Status != tc.wantCode || se.Provider != "prov") {
				t.Errorf("want StatusError %d from prov, got %v", tc.wantCode, err)
			}
		})
	}
}

// A refused connection did nothing on the provider side: safe to retry.
func TestRetryRefusedConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens there now
	_, err = fast.Do(context.Background(), http.DefaultClient, "prov", post("http://"+addr))
	if err == nil || !strings.Contains(err.Error(), "gave up after 3 attempts") {
		t.Fatalf("want three refused attempts, got %v", err)
	}
}

// A timeout may come after the provider did the work: not retried.
func TestRetryDoesNotRepeatTimeout(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	rep := ttstest.New(t, audioOK)
	slow := &http.Client{Timeout: 50 * time.Millisecond, Transport: delayed{block}}
	_, err := fast.Do(context.Background(), slow, "prov", post(rep.URL))
	if err == nil {
		t.Fatal("want the timeout")
	}
	if strings.Contains(err.Error(), "gave up") {
		t.Fatalf("a timeout was retried: %v", err)
	}
	if !errors.Is(err, ttskit.ErrMaybeBilled) {
		t.Errorf("a timeout may have been billed: %v", err)
	}
}

// delayed is a transport that never answers until released.
type delayed struct{ release chan struct{} }

func (d delayed) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case <-d.release:
		return nil, errors.New("released")
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

// A cancelled run stops retrying instead of sleeping through the backoff.
func TestRetryStopsOnCancel(t *testing.T) {
	rep := ttstest.New(t, text(500, "boom"))
	r := ttskit.Retry{Attempts: 5, Backoff: time.Hour}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := r.Do(ctx, http.DefaultClient, "prov", post(rep.URL))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the context error, got %v", err)
	}
	if rep.Calls() != 1 {
		t.Errorf("calls = %d, want 1", rep.Calls())
	}
}

func TestCheckPrice(t *testing.T) {
	for _, ok := range []float64{0, 0.1, 30} {
		if err := ttskit.CheckPrice(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []float64{-0.01, math.NaN(), math.Inf(1)} {
		if ttskit.CheckPrice(bad) == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}
