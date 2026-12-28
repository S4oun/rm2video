// Package logtest is a slog.Handler that keeps records for tests to check.
package logtest

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
)

// Record is one log record with its attributes by key.
type Record struct {
	Level   slog.Level
	Message string
	Attrs   map[string]slog.Value
}

// Has reports whether the record has the attribute.
func (r Record) Has(key string) bool { _, ok := r.Attrs[key]; return ok }

// Str is the attribute as text, empty if it is missing.
func (r Record) Str(key string) string {
	if !r.Has(key) {
		return ""
	}
	return r.Attrs[key].String()
}

func (r Record) String() string {
	parts := []string{r.Level.String(), r.Message}
	for k, v := range r.Attrs {
		parts = append(parts, k+"="+v.String())
	}
	slices.Sort(parts[2:])
	return strings.Join(parts, " ")
}

// Recorder collects every record of every level.
type Recorder struct {
	mu      sync.Mutex
	records []Record
}

// Handler returns a slog.Handler that writes to the recorder. It does not
// support groups: the project's records are flat.
func (r *Recorder) Handler() slog.Handler { return handler{rec: r} }

// Logger returns a logger that writes to the recorder.
func (r *Recorder) Logger() *slog.Logger { return slog.New(r.Handler()) }

// Records returns the records with the message, or all if msg is empty.
func (r *Recorder) Records(msg string) []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Record
	for _, rec := range r.records {
		if msg == "" || rec.Message == msg {
			out = append(out, rec)
		}
	}
	return out
}

type handler struct {
	rec   *Recorder
	attrs []slog.Attr
}

func (handler) Enabled(context.Context, slog.Level) bool { return true }

func (h handler) Handle(_ context.Context, r slog.Record) error {
	out := Record{Level: r.Level, Message: r.Message, Attrs: map[string]slog.Value{}}
	var dup error
	add := func(a slog.Attr) bool {
		if _, ok := out.Attrs[a.Key]; ok {
			dup = fmt.Errorf("record %q has attribute %q twice", r.Message, a.Key)
		}
		out.Attrs[a.Key] = a.Value.Resolve()
		return true
	}
	for _, a := range h.attrs {
		add(a)
	}
	r.Attrs(add)
	if dup != nil {
		panic(dup) // slog drops handler errors; a test must not
	}
	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	h.rec.records = append(h.rec.records, out)
	return nil
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.attrs = append(slices.Clone(h.attrs), attrs...)
	return h
}

func (handler) WithGroup(name string) slog.Handler {
	panic("logtest: groups are not supported: " + name)
}
