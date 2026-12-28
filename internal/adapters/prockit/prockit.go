// Package prockit holds what the adapters that run a local program share.
package prockit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Cmd is a program to run. Env and Dir are as in exec.Cmd: nil and empty stand
// for those of this process.
type Cmd struct {
	Bin   string
	Args  []string
	Env   []string
	Dir   string
	Stdin string
}

// Result is how a finished process ended.
type Result struct {
	ExitCode       int
	Stdout, Stderr string
}

// Runner is Run, or a fake of it.
type Runner func(ctx context.Context, c Cmd) (Result, error)

// Run starts a program and waits for it. A non-zero exit code is a result; an
// error means the process did not start or did not finish. When ctx ends, the
// program is stopped together with the processes it started.
func Run(ctx context.Context, c Cmd) (Result, error) {
	cmd := exec.CommandContext(ctx, c.Bin, c.Args...)
	cmd.Env, cmd.Dir, cmd.Stdin = c.Env, c.Dir, strings.NewReader(c.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	killTree(ctx, cmd)
	// A descendant that got away may hold the pipes open: do not wait forever.
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	res := Result{ExitCode: cmd.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return res, nil
	}
	return res, err
}

// IsPython tells an interpreter from a program by its file name.
func IsPython(bin string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(bin)), ".exe")
	return name == "py" || strings.HasPrefix(name, "python")
}

// WithoutPath is the reason of a failed file operation or Run. The path is left out of
// the log: the temp directory of Windows has the name of the user in it.
func WithoutPath(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return execErr.Err
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return exec.ErrWaitDelay
	}
	return errors.New("file error")
}

// Tail is the end of an error output: a Python traceback has the reason in its
// last line. It may quote the input, so it does not belong in a log.
func Tail(s string) string {
	const most = 1000
	s = strings.TrimSpace(s)
	if len(s) > most {
		s = s[len(s)-most:]
	}
	return strings.ToValidUTF8(s, "")
}
