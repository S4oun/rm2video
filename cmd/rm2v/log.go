package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"

	"rm2video/internal/app"
)

func registerLogLevel(fs *flag.FlagSet) *string {
	return fs.String("log-level", "off", "structured logs on stderr: off | debug | info | warn | error")
}

// newLogger returns a logger writing to w at the level of -log-level. The
// callers pass stderr: stdout is the command's result, read by scripts.
func newLogger(level string, w io.Writer) (*slog.Logger, error) {
	var l slog.Level
	switch level {
	case "off":
		return slog.New(slog.DiscardHandler), nil
	case "debug":
		l = slog.LevelDebug
	case "info":
		l = slog.LevelInfo
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		return nil, fmt.Errorf("-log-level %q: want off, debug, info, warn or error", level)
	}
	return slog.New(app.NewLogHandler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l}))), nil
}
