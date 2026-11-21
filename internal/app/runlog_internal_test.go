package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func TestOutcomeOf(t *testing.T) {
	tests := []struct {
		err  error
		want ports.RunOutcome
	}{
		{nil, ports.RunSucceeded},
		{fmt.Errorf("render: %w", &BudgetError{}), ports.RunBudgetExceeded},
		{fmt.Errorf("render: %w", context.Canceled), ports.RunCanceled},
		{context.DeadlineExceeded, ports.RunCanceled},
		{errors.New("provider is down"), ports.RunFailed},
	}
	for _, tc := range tests {
		if got := outcomeOf(tc.err); got != tc.want {
			t.Errorf("outcomeOf(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// Shot costs come from what was paid per asset key, in earlier runs and in
// this one. A shared asset is charged once, to the first shot that uses it.
func TestChargeShots(t *testing.T) {
	shot := func(id string, keys ...string) domain.Shot {
		s := domain.Shot{ID: id, CostUSD: 99} // stale value must be replaced
		for _, k := range keys {
			s.Assets = append(s.Assets, domain.AssetRef{Key: k})
		}
		return s
	}
	run := &runState{paidBefore: map[string]float64{"keyframe/a": 0.04, "speech/hi": 0.01}}
	run.ledger.Add(LedgerEntry{ShotID: "a", Step: "keyframe", Cached: true, Key: "keyframe/a"})
	run.ledger.Add(LedgerEntry{ShotID: "b", Step: "keyframe", CostUSD: 0.05, Key: "keyframe/b"})
	run.ledger.Add(LedgerEntry{ShotID: "b", Step: "keyframe", CostUSD: 0.07, Key: "keyframe/b"}) // paid twice
	scenes := []domain.Scene{
		{Shots: []domain.Shot{shot("a", "keyframe/a", "speech/hi"), shot("b", "keyframe/b", "speech/hi")}},
		{Shots: []domain.Shot{shot("c", "panel/c")}},
	}

	run.chargeShots(scenes)

	want := map[string]float64{"a": 0.05, "b": 0.12, "c": 0}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			if diff := s.CostUSD - want[s.ID]; diff > 1e-12 || diff < -1e-12 {
				t.Errorf("shot %s cost $%v, want $%v", s.ID, s.CostUSD, want[s.ID])
			}
		}
	}
}
