// Package ttstest replays recorded provider answers for the TTS adapter
// tests. Error bodies come from each adapter's testdata/; audio is built
// in code, since binary fixtures would be noise in the repo. Nothing here
// touches the network beyond a local httptest server.
package ttstest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"rm2video/internal/adapters/ttskit"
)

// Answer is one recorded response. If Cut is set, the body is cut off
// after that many bytes while Content-Length promises all of it, as when a
// connection drops mid-download.
type Answer struct {
	Status      int
	ContentType string
	Body        []byte
	Cut         int
	Location    string // redirect target, for 3xx answers
}

// Request is what the server received.
type Request struct {
	Method, Path, Query string
	Header              http.Header
	Body                []byte
}

// Replay serves the answers in order, repeating the last one.
type Replay struct {
	URL      string
	mu       sync.Mutex
	answers  []Answer
	requests []Request
}

// New starts a replay server, closed when the test ends.
func New(t *testing.T, answers ...Answer) *Replay {
	t.Helper()
	r := &Replay{answers: answers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		n := len(r.requests)
		r.requests = append(r.requests, Request{req.Method, req.URL.Path, req.URL.RawQuery, req.Header.Clone(), body})
		a := r.answers[min(n, len(r.answers)-1)]
		r.mu.Unlock()
		w.Header().Set("Content-Type", a.ContentType)
		if a.Location != "" {
			w.Header().Set("Location", a.Location)
		}
		if a.Cut > 0 {
			w.Header().Set("Content-Length", strconv.Itoa(len(a.Body)))
			w.WriteHeader(a.Status)
			_, _ = w.Write(a.Body[:a.Cut]) // the server drops the connection on return
			return
		}
		w.WriteHeader(a.Status)
		_, _ = w.Write(a.Body)
	}))
	t.Cleanup(srv.Close)
	r.URL = srv.URL
	return r
}

// Requests returns what the server got so far.
func (r *Replay) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Request(nil), r.requests...)
}

// Calls counts the requests.
func (r *Replay) Calls() int { return len(r.Requests()) }

// JSON answers with a recorded body from testdata/name.
func JSON(t *testing.T, status int, name string) Answer {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return Answer{Status: status, ContentType: "application/json", Body: b}
}

// PCM is sec seconds of silent 16-bit mono PCM at rate Hz.
func PCM(rate int, sec float64) []byte { return make([]byte, int(float64(rate)*sec)*2) }

// WAV answers with sec seconds of silent 24 kHz WAV.
func WAV(sec float64) Answer {
	return Answer{Status: 200, ContentType: "audio/wav", Body: ttskit.EncodeWAV(PCM(24000, sec), 24000, 1, 16)}
}
