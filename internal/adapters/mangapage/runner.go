package mangapage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// result is how a finished process ended.
type result struct {
	exitCode int
	stderr   string
}

// runner starts a process and waits for it. A non-zero exit code is a result;
// err means the process did not start or did not finish.
type runner interface {
	run(ctx context.Context, bin string, args []string) (result, error)
}

type execRunner struct{}

func (execRunner) run(ctx context.Context, bin string, args []string) (result, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// Otherwise Python on Windows writes errors in the system code page.
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// On Windows rm2v-manga.exe starts Python as a child, which outlives a
	// killed parent and holds stderr open: do not wait for it forever.
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	res := result{exitCode: cmd.ProcessState.ExitCode(), stderr: stderr.String()}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return res, nil
	}
	return res, err
}
