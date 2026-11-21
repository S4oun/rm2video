package app

import (
	"errors"
	"math"
	"testing"
)

func TestNewBudgetRejectsMissingLimit(t *testing.T) {
	for _, limit := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if _, err := newBudget(limit); !errors.Is(err, ErrNoBudget) {
			t.Errorf("limit %v: want ErrNoBudget, got %v", limit, err)
		}
	}
}

func TestBudgetReserveRejectsInvalidEstimate(t *testing.T) {
	for _, est := range []float64{-0.01, math.NaN(), math.Inf(1)} {
		b, err := newBudget(1)
		if err != nil {
			t.Fatal(err)
		}
		err = b.reserve(target{shotID: "sh"}, "keyframe", est)
		if err == nil || errors.Is(err, ErrBudgetExceeded) {
			t.Errorf("estimate %v: want an invalid-estimate error, got %v", est, err)
		}
	}
}

// Steps run in order against one budget of $0.10.
func TestBudgetReservations(t *testing.T) {
	type step struct {
		name    string
		do      func(b *budget) error
		refused bool
	}
	reserve := func(est float64) func(*budget) error {
		return func(b *budget) error { return b.reserve(target{shotID: "sh"}, "keyframe", est) }
	}
	steps := []step{
		{name: "reserve 0.06", do: reserve(0.06)},
		{name: "in-flight reservation counts", do: reserve(0.05), refused: true},
		{name: "cancel frees it", do: func(b *budget) error { b.cancel(0.06); return nil }},
		{name: "reserve 0.05", do: reserve(0.05)},
		{name: "settle cheaper than estimated", do: func(b *budget) error { b.settle(0.05, 0.04); return nil }},
		{name: "exact remainder fits", do: reserve(0.06)},
		{name: "nothing left", do: reserve(0.000001), refused: true},
	}
	b, err := newBudget(0.10)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		err := s.do(b)
		var be *BudgetError
		if got := errors.As(err, &be); got != s.refused {
			t.Fatalf("%s: refused=%v, want %v (err %v)", s.name, got, s.refused, err)
		}
		if !s.refused && err != nil {
			t.Fatalf("%s: unexpected error %v", s.name, err)
		}
	}
}
