package prockit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// killTimeout bounds taskkill, so a stuck one does not hold up the caller.
const killTimeout = 10 * time.Second

// taskkillPath is a full path: PATH may name another taskkill, or none. Without
// a usable SystemRoot it is where Windows is installed by default: a relative
// path would run whatever lies in the current directory.
func taskkillPath() string {
	root := os.Getenv("SystemRoot")
	if !filepath.IsAbs(root) {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "taskkill.exe")
}

// killTree makes the end of the context stop cmd with all its descendants.
// The program is often a .cmd shim or a console script whose child does the
// work, and Windows does not stop children together with their parent.
func killTree(ctx context.Context, cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// ctx has ended by now, and taskkill has to run all the same.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
		defer cancel()
		if err := exec.CommandContext(ctx, taskkillPath(), "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
			// At least the program itself. It may also be gone already.
			return cmd.Process.Kill()
		}
		return nil
	}
}
