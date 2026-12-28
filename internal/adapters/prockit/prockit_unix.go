//go:build !windows

package prockit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// killTree makes the end of the context stop cmd with all its descendants:
// they share a process group of their own.
func killTree(_ context.Context, cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
