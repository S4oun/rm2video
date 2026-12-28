package mangapage

import (
	"context"
	"os"

	"rm2video/internal/adapters/prockit"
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
	res, err := prockit.Run(ctx, prockit.Cmd{
		Bin: bin, Args: args,
		// Otherwise Python on Windows writes errors in the system code page.
		Env: append(os.Environ(), "PYTHONIOENCODING=utf-8"),
	})
	return result{exitCode: res.ExitCode, stderr: res.Stderr}, err
}
