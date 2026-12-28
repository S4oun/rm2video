// Package logkit holds what the adapters share for logging.
// See docs/adr/0019-structured-logging.md.
package logkit

import "log/slog"

// OrDiscard returns l, or a logger that drops everything if l is nil, so an
// adapter built without a logger stays quiet.
func OrDiscard(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}
