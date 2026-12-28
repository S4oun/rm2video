package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"

	"rm2video/internal/app"
)

func registerLogLevel(fs *flag.FlagSet) *string {
	return fs.String("log-level", "off", "structured logs on stderr: off | debug | info | warn | error")
}

// newLogger returns a logger writing to w at the level of -log-level. The
// callers pass stderr: stdout is the command's result, read by scripts.
func newLogger(level string, w io.Writer) (*slog.Logger, error) {
	return newLoggerWith(level, w, nil)
}

// newLoggerWith is newLogger with slog.HandlerOptions.ReplaceAttr.
func newLoggerWith(level string, w io.Writer, replace func([]string, slog.Attr) slog.Attr) (*slog.Logger, error) {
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
	return slog.New(app.NewLogHandler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l, ReplaceAttr: replace}))), nil
}

// storePaths returns a slog.HandlerOptions.ReplaceAttr that writes paths in the
// store at out relative to it. The log of rm2v serve must not tell where the
// store is; the errors themselves keep whole paths, which the CLI shows to its
// user.
func storePaths(out string) (func([]string, slog.Attr) slog.Attr, error) {
	root, err := filepath.Abs(out)
	if err != nil {
		return nil, fmt.Errorf("-out %s: %w", out, err)
	}
	var pairs []string
	// On Windows a path like \data\out has no drive, but is no relative one either.
	for _, dir := range []string{root, filepath.Clean(out)} {
		if !filepath.IsLocal(dir) && filepath.Dir(dir) != dir && !strings.HasPrefix(dir, "..") {
			pairs = append(pairs, dir+string(filepath.Separator), "", dir+":", ".:")
		}
	}
	paths := strings.NewReplacer(pairs...)
	return func(_ []string, a slog.Attr) slog.Attr {
		if err, ok := a.Value.Any().(error); ok {
			a.Value = slog.StringValue(err.Error())
		}
		if a.Value.Kind() == slog.KindString {
			a.Value = slog.StringValue(paths.Replace(a.Value.String()))
		}
		return a
	}, nil
}
