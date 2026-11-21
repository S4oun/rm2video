package app

import (
	"context"
	"errors"
	"math"
	"testing"

	"rm2video/internal/ports"
)

// memStore is an in-memory AssetStore for cached tests.
type memStore map[string][]byte

func (m memStore) Exists(_ context.Context, key string) (bool, error) {
	_, ok := m[key]
	return ok, nil
}
func (m memStore) Get(_ context.Context, key string) ([]byte, error) { return m[key], nil }
func (m memStore) Put(_ context.Context, key string, data []byte, _ string) error {
	m[key] = data
	return nil
}

func newRun(t *testing.T, limit float64) *runState {
	t.Helper()
	b, err := newBudget(limit)
	if err != nil {
		t.Fatal(err)
	}
	return &runState{budget: b}
}

// retried is a call that needed several billed responses, like an LLM asked
// again after an invalid answer.
func retried(costs []float64, accepted bool, err error) generation {
	return generation{
		estimate: func() (float64, error) { return 0.1, nil },
		call: func() (outcome, error) {
			out := outcome{Generated: ports.Generated{Data: []byte("{}"), Provider: "llm"}}
			for i, c := range costs {
				last := i == len(costs)-1
				out.attempts = append(out.attempts, attempt{costUSD: c, rejected: !last || !accepted})
			}
			return out, err
		},
	}
}

// Steps that are not about a shot are booked against their chapter or
// project, one ledger entry per billed attempt.
func TestCachedBooksEveryAttempt(t *testing.T) {
	errGaveUp := errors.New("no valid answer")
	tests := []struct {
		name      string
		target    costTarget
		gen       generation
		wantErr   error
		wantTotal float64
		wantRej   []bool // per attempt entry
		wantFirst [2]int // FirstTry: first, calls
	}{
		{
			name: "chapter step, retried once", target: forChapter("ch1"),
			gen: retried([]float64{0.01, 0.02}, true, nil), wantTotal: 0.03,
			wantRej: []bool{true, false}, wantFirst: [2]int{0, 1},
		},
		{
			name: "project step, first try", target: forProject("p1"),
			gen: retried([]float64{0.04}, true, nil), wantTotal: 0.04,
			wantRej: []bool{false}, wantFirst: [2]int{1, 1},
		},
		{
			name: "gave up after billed attempts", target: forChapter("ch1"),
			gen: retried([]float64{0.01, 0.01, 0.01}, false, errGaveUp), wantErr: errGaveUp, wantTotal: 0.03,
			wantRej: []bool{true, true, true}, wantFirst: [2]int{0, 1},
		},
		{
			name: "failed before anything was billed", target: forChapter("ch1"),
			gen: retried(nil, false, errGaveUp), wantErr: errGaveUp,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
			run := newRun(t, 1)
			_, _, err := p.cached(context.Background(), run, tc.target, "bible", "key", tc.gen)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
			if got := run.ledger.Total(); math.Abs(got-tc.wantTotal) > 1e-12 {
				t.Errorf("ledger total $%v, want $%v", got, tc.wantTotal)
			}
			if math.Abs(run.budget.spent-tc.wantTotal) > 1e-12 || run.budget.reserved != 0 {
				t.Errorf("budget spent $%v reserved $%v, want $%v and nothing reserved",
					run.budget.spent, run.budget.reserved, tc.wantTotal)
			}
			if len(run.ledger.Entries) != len(tc.wantRej) {
				t.Fatalf("want %d entries, got %+v", len(tc.wantRej), run.ledger.Entries)
			}
			for i, e := range run.ledger.Entries {
				if e.Attempt != i+1 || e.Rejected != tc.wantRej[i] || e.ShotID != "" ||
					e.ChapterID != tc.target.chapterID || e.ProjectID != tc.target.projectID {
					t.Errorf("entry %d: %+v", i, e)
				}
			}
			if first, calls := run.ledger.FirstTry("bible"); [2]int{first, calls} != tc.wantFirst {
				t.Errorf("FirstTry = %d/%d, want %d/%d", first, calls, tc.wantFirst[0], tc.wantFirst[1])
			}
		})
	}
}

func TestCachedChapterStepRefusedByBudget(t *testing.T) {
	p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
	called := false
	gen := generation{
		estimate: func() (float64, error) { return 0.5, nil },
		call:     func() (outcome, error) { called = true; return outcome{}, nil },
	}
	_, _, err := p.cached(context.Background(), newRun(t, 0.1), forChapter("ch1"), "scenes", "key", gen)
	var be *BudgetError
	if !errors.As(err, &be) || be.ChapterID != "ch1" || be.ShotID != "" || be.Step != "scenes" {
		t.Fatalf("want a BudgetError for chapter ch1, got %v", err)
	}
	if called {
		t.Fatal("a refused call reached the provider")
	}
	if be.Error() != "run budget exceeded: chapter ch1 step scenes needs ~$0.5000, already $0.0000 of $0.1000" {
		t.Errorf("message %q", be.Error())
	}
}

func TestCachedChapterStepIsFreeOnRerun(t *testing.T) {
	p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
	ctx := context.Background()
	if _, _, err := p.cached(ctx, newRun(t, 1), forChapter("ch1"), "bible", "key", retried([]float64{0.02}, true, nil)); err != nil {
		t.Fatal(err)
	}
	run := newRun(t, 1)
	if _, _, err := p.cached(ctx, run, forChapter("ch1"), "bible", "key", retried([]float64{0.02}, true, nil)); err != nil {
		t.Fatal(err)
	}
	e := run.ledger.Entries
	if len(e) != 1 || !e[0].Cached || e[0].Attempt != 0 || e[0].ChapterID != "ch1" || run.ledger.Total() != 0 {
		t.Fatalf("want one free cache hit for ch1, got %+v", e)
	}
	if _, calls := run.ledger.FirstTry("bible"); calls != 0 {
		t.Errorf("a cache hit is not a call, got %d calls", calls)
	}
}
