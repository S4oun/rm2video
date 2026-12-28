package prockit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary play the program.
func TestMain(m *testing.M) {
	switch os.Getenv("RM2V_FAKE_TOOL") {
	case "echo":
		in, _ := io.ReadAll(os.Stdin)
		dir, _ := os.Getwd()
		fmt.Printf("%s|%s|%s", os.Args[1:], in, filepath.Base(dir))
		fmt.Fprint(os.Stderr, "warning")
		os.Exit(3)
	case "hang":
		time.Sleep(time.Minute)
	case "parent":
		// Like a .cmd shim: the child does the work and inherits the pipes.
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "RM2V_FAKE_TOOL=beat")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Run(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	case "beat":
		beat()
	}
	os.Exit(m.Run())
}

// beat keeps a file in the working directory open and growing. It ends by
// itself after a while, so a failing test leaves no process behind for long.
func beat() {
	f, err := os.Create("beat")
	if err != nil {
		os.Exit(1)
	}
	for range 1500 {
		if _, err := f.WriteString("."); err != nil {
			os.Exit(1)
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Exit(0)
}

// The program may be a shim: its child must not go on working, and holding the
// working directory, after the run was stopped.
func TestRunStopsDescendants(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		info, err := os.Stat(filepath.Join(dir, "beat"))
		if err != nil {
			return 0
		}
		return info.Size()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, Cmd{Bin: self, Dir: dir, Env: append(os.Environ(), "RM2V_FAKE_TOOL=parent")})
		done <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); size() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the grandchild did not start")
		}
	}
	cancel()
	if err := <-done; errors.Is(err, exec.ErrWaitDelay) {
		t.Error("a descendant held the pipes open")
	}
	before := size()
	time.Sleep(300 * time.Millisecond)
	if after := size(); after != before {
		t.Errorf("the grandchild goes on: %d bytes, then %d", before, after)
	}
	// On Windows this fails while a process has a file or the directory open.
	if err := os.RemoveAll(dir); err != nil {
		t.Errorf("the working directory is still in use: %v", err)
	}
}

func TestRun(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("input, output and exit code", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "work")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), Cmd{
			Bin: self, Args: []string{"a b", ""}, Dir: dir, Stdin: "текст", Env: append(os.Environ(), "RM2V_FAKE_TOOL=echo"),
		})
		if want := (Result{ExitCode: 3, Stdout: "[a b ]|текст|work", Stderr: "warning"}); err != nil || res != want {
			t.Errorf("got %+v, %v, want %+v", res, err, want)
		}
	})
	t.Run("does not start", func(t *testing.T) {
		if res, err := Run(context.Background(), Cmd{Bin: filepath.Join(t.TempDir(), "none")}); err == nil || res.ExitCode != -1 {
			t.Errorf("got %+v, %v", res, err)
		}
	})
	t.Run("killed by the context", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _ = Run(ctx, Cmd{Bin: self, Env: append(os.Environ(), "RM2V_FAKE_TOOL=hang")})
		if took := time.Since(start); ctx.Err() == nil || took > 30*time.Second {
			t.Errorf("the process was not stopped: %s", took)
		}
	})
}

func TestIsPython(t *testing.T) {
	for bin, want := range map[string]bool{
		"py": true, "python3.12": true, filepath.Join("venv", "Python.EXE"): true, "rm2v-refcrop": false, "pyrm2v": false, "": false,
	} {
		if IsPython(bin) != want {
			t.Errorf("%q: want %v", bin, want)
		}
	}
}

func TestTail(t *testing.T) {
	if got := Tail(" \n" + strings.Repeat("я", 600) + "end\n"); len(got) > 1000 || !strings.HasSuffix(got, "яend") || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("got %d bytes: %q", len(got), got)
	}
}

func TestWithoutPath(t *testing.T) {
	reason := errors.New("in use")
	for _, err := range []error{
		&os.PathError{Op: "unlinkat", Path: "Users/someone/Temp", Err: reason},
		fmt.Errorf("Users/someone: %w", &os.PathError{Op: "unlinkat", Path: "Users/someone/Temp", Err: reason}),
		errors.New("Users/someone"),
	} {
		if got := WithoutPath(err).Error(); got == "" || strings.Contains(got, "someone") {
			t.Errorf("%v: got %q", err, got)
		}
	}
	for _, err := range []error{&exec.Error{Name: "Users/someone/claude", Err: exec.ErrNotFound}, fmt.Errorf("Users/someone: %w", exec.ErrWaitDelay)} {
		if got := WithoutPath(err); !errors.Is(err, got) || strings.Contains(got.Error(), "someone") {
			t.Errorf("%v: got %q", err, got)
		}
	}
}
