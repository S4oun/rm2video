package ports

import (
	"errors"
	"fmt"
	"io"
	"testing"
)

func TestLogError(t *testing.T) {
	hidden := HideFromLog(fmt.Errorf("model said secret: %w", io.EOF), "2 problems")
	long := HideFromLog(errors.New("model said secret: EOF and more secret"), "3 problems")
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nothing to hide", fmt.Errorf("a: %w", io.EOF), "a: EOF"},
		{"bare", hidden, "2 problems"},
		{"wrapped", fmt.Errorf("a: %w (b)", fmt.Errorf("c: %w", hidden)), "a: c: 2 problems (b)"},
		{"joined", errors.Join(io.ErrClosedPipe, hidden), "io: read/write on closed pipe\n2 problems"},
		{"twice", fmt.Errorf("%w; %w", hidden, hidden), "2 problems; 2 problems"},
		{"two different", fmt.Errorf("%w; %w", HideFromLog(errors.New("x1"), "one"), HideFromLog(errors.New("y2"), "two")), "one; two"},
		{"nested", HideFromLog(fmt.Errorf("outer: %w", hidden), "outer hidden"), "outer hidden"},
		// Texts that cannot be cut out cleanly drop the context, not the secret.
		{"overlapping", fmt.Errorf("%w; %w", hidden, long), "3 problems"},
		{"reworded by a wrapper", reworded{hidden}, "2 problems"},
		{"empty text", fmt.Errorf("a: %w", HideFromLog(errors.New(""), "none")), "a: "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := LogError(tc.err)
			if got.Error() != tc.want || fmt.Sprintf("%+v", got) != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if !errors.Is(got, tc.err) {
				t.Error("the logged error does not match the original")
			}
		})
	}
	if LogError(nil) != nil || HideFromLog(nil, "x") != nil {
		t.Error("nil must stay nil")
	}
	if hidden.Error() != "model said secret: EOF" || !errors.Is(hidden, io.EOF) {
		t.Errorf("hiding changed the error: %v", hidden)
	}
}

// reworded quotes the inner error in a form of its own.
type reworded struct{ err error }

func (r reworded) Error() string { return fmt.Sprintf("%.12s...", r.err) }
func (r reworded) Unwrap() error { return r.err }
