package mangapage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMain lets the test binary play the tool: execRunner starts it again
// with RM2V_FAKE_TOOL set.
func TestMain(m *testing.M) {
	switch os.Getenv("RM2V_FAKE_TOOL") {
	case "fail":
		fmt.Fprintln(os.Stderr, "error:", os.Getenv("PYTHONIOENCODING"), os.Args[1:])
		os.Exit(3)
	case "ok":
		os.Exit(0)
	case "hang":
		time.Sleep(time.Minute)
	}
	os.Exit(m.Run())
}

func TestExecRunner(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("exit code and error output", func(t *testing.T) {
		t.Setenv("RM2V_FAKE_TOOL", "fail")
		res, err := execRunner{}.run(context.Background(), self, []string{"--spec", "a b"})
		if err != nil || res.exitCode != 3 || res.stderr != "error: utf-8 [--spec a b]\n" {
			t.Errorf("got %+v, %v", res, err)
		}
	})
	t.Run("does not start", func(t *testing.T) {
		if _, err := (execRunner{}).run(context.Background(), filepath.Join(t.TempDir(), "none"), nil); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("killed by the context", func(t *testing.T) {
		t.Setenv("RM2V_FAKE_TOOL", "hang")
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _ = execRunner{}.run(ctx, self, nil)
		if took := time.Since(start); ctx.Err() == nil || took > 30*time.Second {
			t.Errorf("the process was not stopped: %s", took)
		}
	})
}
