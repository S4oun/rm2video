package app

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"rm2video/internal/domain"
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

const testEstimate = 0.1

// gen is a provider call with a fixed estimate and a fixed result.
func gen(out outcome, err error) generation {
	return generation{
		estimate: func() (float64, error) { return testEstimate, nil },
		call: func(context.Context) (outcome, error) {
			out.Data, out.Provider = []byte("{}"), "prov"
			return out, err
		},
	}
}

// tries are attempts as a retrying adapter marks them: all rejected but the
// last one.
func tries(costs ...float64) outcome {
	var out outcome
	for i, c := range costs {
		out.attempts = append(out.attempts, attempt{costUSD: c, rejected: i < len(costs)-1})
	}
	return out
}

func marked(rejected ...bool) outcome {
	var out outcome
	for _, r := range rejected {
		out.attempts = append(out.attempts, attempt{costUSD: 0.01, rejected: r})
	}
	return out
}

func oneResponse(cost float64) outcome { return outcome{Generated: ports.Generated{CostUSD: cost}} }

// TestCachedBooksEveryAttempt covers the money branches of cached: what is
// booked, to whom, with which flags, and what is returned and stored.
func TestCachedBooksEveryAttempt(t *testing.T) {
	errFail := errors.New("provider failed")
	chapter := func(*domain.Shot) costTarget { return forChapter("ch1") }
	project := func(*domain.Shot) costTarget { return forProject("p1") }
	tests := []struct {
		name      string
		target    func(*domain.Shot) costTarget
		out       outcome
		err       error
		wantErrs  []error
		wantMsg   string    // substring of the error
		wantCosts []float64 // per ledger entry
		wantRej   []bool
		wantEst   []bool
		wantFirst [2]int // FirstTry: first, calls
		stored    bool
	}{
		{
			name: "chapter step, retried once", target: chapter, out: tries(0.01, 0.02),
			wantCosts: []float64{0.01, 0.02}, wantRej: []bool{true, false}, wantFirst: [2]int{0, 1}, stored: true,
		},
		{
			name: "project step, first try", target: project, out: tries(0.04),
			wantCosts: []float64{0.04}, wantRej: []bool{false}, wantFirst: [2]int{1, 1}, stored: true,
		},
		{
			name: "gave up after billed attempts", target: chapter, out: tries(0.01, 0.01, 0.01), err: errFail,
			wantErrs:  []error{errFail},
			wantCosts: []float64{0.01, 0.01, 0.01}, wantRej: []bool{true, true, true}, wantFirst: [2]int{0, 1},
		},
		{
			name: "single response failed unbilled", target: chapter, out: oneResponse(0), err: errFail,
			wantErrs: []error{errFail},
		},
		{
			name: "failed call cannot have a used attempt", target: chapter, out: marked(false), err: errFail,
			wantErrs:  []error{errFail},
			wantCosts: []float64{0.01}, wantRej: []bool{true}, wantFirst: [2]int{0, 1},
		},
		{
			name: "successful call uses its last attempt", target: chapter, out: marked(true, true),
			wantCosts: []float64{0.01, 0.01}, wantRej: []bool{true, false}, wantFirst: [2]int{0, 1}, stored: true,
		},
		{
			name: "free attempts of a failed call are still attempts", target: chapter, out: tries(0, 0), err: errFail,
			wantErrs:  []error{errFail},
			wantCosts: []float64{0, 0}, wantRej: []bool{true, true}, wantFirst: [2]int{0, 1},
		},
		{
			name: "negative attempt among valid ones", target: chapter, out: tries(-0.04, 0.05),
			wantErrs: []error{ErrInvalidCost}, wantMsg: "attempt 1 reported -0.04",
			wantCosts: []float64{testEstimate, 0.05}, wantRej: []bool{true, true}, wantEst: []bool{true, false},
			wantFirst: [2]int{0, 1},
		},
		{
			name: "NaN attempt among valid ones", target: chapter, out: tries(0.01, math.NaN()),
			wantErrs: []error{ErrInvalidCost}, wantMsg: "attempt 2 reported NaN",
			wantCosts: []float64{0.01, testEstimate}, wantRej: []bool{true, true}, wantEst: []bool{false, true},
			wantFirst: [2]int{0, 1},
		},
		{
			name: "shot step failed but billed", target: forShot, out: oneResponse(0.03), err: errFail,
			wantErrs:  []error{errFail},
			wantCosts: []float64{0.03}, wantRej: []bool{true}, wantFirst: [2]int{0, 1},
		},
		{
			name: "failure with an invalid cost", target: forShot, out: oneResponse(math.Inf(1)), err: errFail,
			wantErrs: []error{errFail, ErrInvalidCost}, wantMsg: "attempt 1 reported +Inf",
			wantCosts: []float64{testEstimate}, wantRej: []bool{true}, wantEst: []bool{true},
			wantFirst: [2]int{0, 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := memStore{}
			p := &Pipeline{Store: store, Runs: &memJournal{}}
			run := newRun(t, 1)
			shot := &domain.Shot{ID: "sh1"}
			target := tc.target(shot)
			_, _, err := p.cached(context.Background(), run, target, "bible", "key", gen(tc.out, tc.err))

			if len(tc.wantErrs) == 0 && err != nil {
				t.Fatalf("want success, got %v", err)
			}
			for _, want := range tc.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("error %v does not match %v", err, want)
				}
			}
			if tc.wantMsg != "" && (err == nil || !strings.Contains(err.Error(), tc.wantMsg)) {
				t.Errorf("error %v does not say %q", err, tc.wantMsg)
			}

			var wantTotal float64
			for _, c := range tc.wantCosts {
				wantTotal += c
			}
			if got := run.ledger.Total(); math.Abs(got-wantTotal) > 1e-12 {
				t.Errorf("ledger total $%v, want $%v", got, wantTotal)
			}
			if math.Abs(run.budget.spent-wantTotal) > 1e-12 || run.budget.reserved != 0 {
				t.Errorf("budget spent $%v reserved $%v, want $%v and nothing reserved",
					run.budget.spent, run.budget.reserved, wantTotal)
			}
			wantShot := 0.0
			if target.shotID != "" {
				wantShot = wantTotal
			}
			if math.Abs(shot.CostUSD-wantShot) > 1e-12 {
				t.Errorf("Shot.CostUSD $%v, want $%v", shot.CostUSD, wantShot)
			}

			if len(run.ledger.Entries) != len(tc.wantCosts) {
				t.Fatalf("want %d entries, got %+v", len(tc.wantCosts), run.ledger.Entries)
			}
			for i, e := range run.ledger.Entries {
				wantEst := tc.wantEst != nil && tc.wantEst[i]
				if e.Attempt != i+1 || math.Abs(e.CostUSD-tc.wantCosts[i]) > 1e-12 ||
					e.Rejected != tc.wantRej[i] || e.Estimated != wantEst || e.Provider != "prov" ||
					e.ShotID != target.shotID || e.ChapterID != target.chapterID || e.ProjectID != target.projectID {
					t.Errorf("entry %d: %+v", i, e)
				}
			}
			if first, calls := run.ledger.FirstTry("bible"); [2]int{first, calls} != tc.wantFirst {
				t.Errorf("FirstTry = %d/%d, want %d/%d", first, calls, tc.wantFirst[0], tc.wantFirst[1])
			}
			if stored := len(store) == 1; stored != tc.stored {
				t.Errorf("stored = %v, want %v", stored, tc.stored)
			}
		})
	}
}

func TestCachedRefusalNamesTheTarget(t *testing.T) {
	tests := []struct {
		target costTarget
		check  func(*BudgetError) bool
		msg    string
	}{
		{forChapter("ch1"), func(be *BudgetError) bool { return be.ChapterID == "ch1" && be.ShotID == "" }, "chapter ch1 step scenes"},
		{forProject("p1"), func(be *BudgetError) bool { return be.ProjectID == "p1" && be.ShotID == "" }, "project p1 step scenes"},
	}
	for _, tc := range tests {
		p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
		called := false
		g := generation{
			estimate: func() (float64, error) { return 0.5, nil },
			call:     func(context.Context) (outcome, error) { called = true; return outcome{}, nil },
		}
		_, _, err := p.cached(context.Background(), newRun(t, 0.1), tc.target, "scenes", "key", g)
		var be *BudgetError
		if !errors.As(err, &be) || !tc.check(be) || be.Step != "scenes" || !strings.Contains(be.Error(), tc.msg) {
			t.Errorf("%s: want a BudgetError naming it, got %v", tc.msg, err)
		}
		if called {
			t.Errorf("%s: a refused call reached the provider", tc.msg)
		}
	}
}

// The estimate of a retrying call must cover all its attempts. If an
// adapter breaks that, the real spend is booked and the next reservation
// is refused, as for any underestimate (ADR-0006, ADR-0008).
func TestRetriesBeyondTheEstimateStopTheNextCall(t *testing.T) {
	p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
	run := newRun(t, 0.05)
	ctx := context.Background()
	over := generation{
		estimate: func() (float64, error) { return 0.04, nil },
		call: func(context.Context) (outcome, error) {
			out := tries(0.04, 0.04, 0.04)
			out.Data = []byte("{}")
			return out, nil
		},
	}
	if _, _, err := p.cached(ctx, run, forChapter("ch1"), "bible", "k1", over); err != nil {
		t.Fatal(err)
	}
	if got := run.ledger.Total(); math.Abs(got-0.12) > 1e-12 {
		t.Fatalf("booked $%v, want the real $0.12", got)
	}
	next := generation{
		estimate: func() (float64, error) { return 0.001, nil },
		call: func(context.Context) (outcome, error) {
			t.Fatal("the next call must be refused")
			return outcome{}, nil
		},
	}
	if _, _, err := p.cached(ctx, run, forChapter("ch1"), "scenes", "k2", next); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
}

func TestCachedChapterStepIsFreeOnRerun(t *testing.T) {
	p := &Pipeline{Store: memStore{}, Runs: &memJournal{}}
	ctx := context.Background()
	if _, _, err := p.cached(ctx, newRun(t, 1), forChapter("ch1"), "bible", "key", gen(tries(0.02), nil)); err != nil {
		t.Fatal(err)
	}
	run := newRun(t, 1)
	if _, _, err := p.cached(ctx, run, forChapter("ch1"), "bible", "key", gen(tries(0.02), nil)); err != nil {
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

// A result that fails the step's check is paid for, booked and on record,
// but not cached: the next run asks the provider again.
func TestRejectedResultIsBookedButNotCached(t *testing.T) {
	errDup := errors.New("duplicate shot id")
	store, journal := memStore{}, &memJournal{}
	p := &Pipeline{Store: store, Runs: journal}
	calls := 0
	g := gen(tries(0.01, 0.02), nil)
	call := g.call
	g.call = func(ctx context.Context) (outcome, error) { calls++; return call(ctx) }
	g.check = func([]byte) error { return errDup }
	ctx := context.Background()

	run := newRun(t, 1)
	_, _, err := p.cached(ctx, run, forChapter("ch1"), "scenes", "key", g)
	if !errors.Is(err, errDup) || !strings.Contains(err.Error(), "not cached") {
		t.Fatalf("want the check error, got %v", err)
	}
	if len(store) != 0 {
		t.Fatal("a rejected result reached the store")
	}
	if got := run.ledger.Total(); math.Abs(got-0.03) > 1e-12 || math.Abs(run.budget.spent-0.03) > 1e-12 {
		t.Errorf("booked $%v, spent $%v, want the paid $0.03", got, run.budget.spent)
	}
	for _, e := range run.ledger.Entries {
		if !e.Rejected {
			t.Errorf("attempt of a rejected result not marked rejected: %+v", e)
		}
	}
	if math.Abs(journal.last.SpentUSD-0.03) > 1e-12 {
		t.Errorf("journal has $%v, want the paid $0.03 on record before the error", journal.last.SpentUSD)
	}

	if _, _, err := p.cached(ctx, newRun(t, 1), forChapter("ch1"), "scenes", "key", g); !errors.Is(err, errDup) {
		t.Fatalf("want the check error again, got %v", err)
	}
	if calls != 2 {
		t.Errorf("provider calls = %d, want 2: a rejected result must not be served from the cache", calls)
	}
}
