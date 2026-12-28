package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewLogger(t *testing.T) {
	tests := []struct {
		level string
		want  []string // messages written
	}{
		{"off", nil},
		{"debug", []string{"d", "i", "w", "e"}},
		{"info", []string{"i", "w", "e"}},
		{"warn", []string{"w", "e"}},
		{"error", []string{"e"}},
	}
	for _, tc := range tests {
		var buf bytes.Buffer
		log, err := newLogger(tc.level, &buf)
		if err != nil {
			t.Fatal(err)
		}
		for msg, l := range map[string]slog.Level{"d": slog.LevelDebug, "i": slog.LevelInfo, "w": slog.LevelWarn, "e": slog.LevelError} {
			log.Log(context.Background(), l, msg)
		}
		if got := strings.Count(buf.String(), "\n"); got != len(tc.want) {
			t.Errorf("%s: %d records, want %d", tc.level, got, len(tc.want))
		}
		for _, msg := range tc.want {
			if !strings.Contains(buf.String(), "msg="+msg+"\n") {
				t.Errorf("%s: no record %q in %s", tc.level, msg, buf.String())
			}
		}
	}
	if _, err := newLogger("loud", os.Stderr); err == nil || !strings.Contains(err.Error(), "-log-level") {
		t.Errorf("unknown level: %v", err)
	}
}

// captureStderr runs fn with os.Stderr going to a file and returns what was
// written.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	func() {
		defer func() { os.Stderr = old }()
		fn()
	}()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// stdout is one JSON document whatever -log-level says: make contracts and
// CI read it. Logs go to stderr, and only if asked for.
func TestLogsNeverReachStdout(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	in := filepath.Join(t.TempDir(), "demo.txt")
	if err := os.WriteFile(in, []byte(demoText), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		flags []string
		logs  bool
	}{
		{"default", nil, false},
		{"debug", []string{"-log-level", "debug"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			args := append([]string{"-in", in, "-rights", "own", "-out", t.TempDir()}, tc.flags...)
			stderr := captureStderr(t, func() {
				if err := dispatch(context.Background(), args, &stdout); err != nil {
					t.Error(err)
				}
			})
			var summary map[string]any
			dec := json.NewDecoder(&stdout)
			if err := dec.Decode(&summary); err != nil || summary["project"] != "demo" || dec.More() {
				t.Errorf("stdout is not one JSON summary: %v, %v", summary, err)
			}
			if !tc.logs {
				if stderr != "" {
					t.Errorf("logs are off, stderr has:\n%s", stderr)
				}
				return
			}
			for _, want := range []string{`msg="run started"`, "step=keyframe shot=" + lineShot, "cache=miss", "duration=", `msg="ffmpeg exited"`} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr has no %q:\n%s", want, stderr)
				}
			}
		})
	}
}

func TestStorePaths(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	replace, err := storePaths(out)
	if err != nil {
		t.Fatal(err)
	}
	inside, beside := filepath.Join("projects", "x", "bible.json"), filepath.Join(dir, "output", "x")
	for name, tc := range map[string]struct {
		value slog.Value
		want  string
	}{
		"error":     {slog.AnyValue(&os.PathError{Op: "open", Path: filepath.Join(out, inside), Err: os.ErrNotExist}), "open " + inside + ": file does not exist"},
		"text":      {slog.StringValue(filepath.Join(out, "a") + " " + filepath.Join(out, "b")), "a b"},
		"the store": {slog.StringValue("open " + out + ": gone"), "open .: gone"},
		"beside":    {slog.StringValue(beside), beside},
		"number":    {slog.IntValue(7), "7"},
	} {
		if got := replace(nil, slog.Attr{Key: "k", Value: tc.value}).Value.String(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
