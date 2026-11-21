package app

import (
	"errors"
	"fmt"
	"math"
	"sync"
)

var (
	// ErrNoBudget means the pipeline was started without a positive MaxUSD.
	// There is no "unlimited" mode: a zero value must not spend money.
	ErrNoBudget = errors.New("run budget is not set: MaxUSD must be positive")
	// ErrBudgetExceeded means a provider call was refused because its
	// estimate would take the run past MaxUSD. Match it with errors.Is;
	// errors.As with *BudgetError gives the details.
	ErrBudgetExceeded = errors.New("run budget exceeded")
	// ErrInvalidCost means a provider reported a negative, NaN or infinite
	// cost. The run stops: such a value would silently disable the budget.
	ErrInvalidCost = errors.New("provider reported an invalid cost")
)

// validUSD reports whether v is a usable amount of money.
func validUSD(v float64) bool { return v >= 0 && !math.IsInf(v, 1) } // NaN fails v >= 0

// budgetSlack absorbs float rounding so that a budget equal to the exact sum
// of estimates is not refused.
const budgetSlack = 1e-9

// BudgetError describes the call that was refused. Nothing was sent to the
// provider for it.
type BudgetError struct {
	ShotID      string // empty for a step that belongs to no shot
	CharacterID string // set for a character sheet
	Step        string
	SpentUSD    float64 // committed spend plus in-flight reservations
	EstimateUSD float64
	LimitUSD    float64
}

func (e *BudgetError) Error() string {
	subject := "shot " + e.ShotID
	if e.ShotID == "" && e.CharacterID != "" {
		subject = "character " + e.CharacterID
	}
	return fmt.Sprintf("%s: %s step %s needs ~$%.4f, already $%.4f of $%.4f",
		ErrBudgetExceeded, subject, e.Step, e.EstimateUSD, e.SpentUSD, e.LimitUSD)
}

// Unwrap makes errors.Is(err, ErrBudgetExceeded) true.
func (e *BudgetError) Unwrap() error { return ErrBudgetExceeded }

// budget is the spending limit of one run. A call first reserves its
// estimate, then settles with the actual cost or cancels on failure. The
// mutex keeps the check-then-call race-free once shots render in parallel.
//
// A provider that bills more than it estimated can push spent past the
// limit; the next reservation is then refused.
type budget struct {
	mu       sync.Mutex
	limit    float64
	spent    float64
	reserved float64
}

func newBudget(limitUSD float64) (*budget, error) {
	if !(limitUSD > 0) || math.IsInf(limitUSD, 1) { // also rejects NaN
		return nil, fmt.Errorf("%w (got %v)", ErrNoBudget, limitUSD)
	}
	return &budget{limit: limitUSD}, nil
}

// reserve holds estimate for one call or refuses it.
func (b *budget) reserve(t target, step string, estimate float64) error {
	if !validUSD(estimate) {
		return fmt.Errorf("%s: invalid cost estimate %v", step, estimate)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	committed := b.spent + b.reserved
	// Written so that a NaN anywhere refuses instead of passing.
	if !(committed+estimate <= b.limit+budgetSlack) {
		return &BudgetError{
			ShotID: t.shotID, CharacterID: t.characterID, Step: step,
			SpentUSD: committed, EstimateUSD: estimate, LimitUSD: b.limit,
		}
	}
	b.reserved += estimate
	return nil
}

// settle replaces a reservation with what the call actually cost.
func (b *budget) settle(estimate, actual float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved -= estimate
	b.spent += actual
}

// cancel drops a reservation for a call that returned an error. Failed
// calls are assumed unbilled; revisit if a provider bills them (ADR-0006).
func (b *budget) cancel(estimate float64) { b.settle(estimate, 0) }
