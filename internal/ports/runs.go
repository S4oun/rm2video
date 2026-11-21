package ports

import (
	"context"
	"encoding/json"
	"time"

	"rm2video/internal/domain"
)

// RunOutcome says how a pipeline run ended.
type RunOutcome string

const (
	// RunUnfinished is the outcome of a run that has started and not ended
	// yet. A record that keeps it after the process is gone belongs to a run
	// that crashed or was killed.
	RunUnfinished RunOutcome = "unfinished"
	// RunSucceeded means the chapter was rendered and saved.
	RunSucceeded RunOutcome = "succeeded"
	// RunBudgetExceeded means the run stopped before a call that would
	// have taken it past its limit.
	RunBudgetExceeded RunOutcome = "budget_exceeded"
	// RunCanceled means the caller canceled the run, e.g. with Ctrl-C.
	RunCanceled RunOutcome = "canceled"
	// RunFailed means the run stopped on any other error.
	RunFailed RunOutcome = "failed"
)

// RunRecord is one entry of the run journal: who ran what, on which
// declared rights, with which limit, and how it ended.
// See docs/adr/0013-run-journal.md.
type RunRecord struct {
	ID         string             `json:"id"` // assigned by RunJournal.StartRun
	ProjectID  string             `json:"project_id"`
	Chapter    int                `json:"chapter"`
	Rights     domain.RightsBasis `json:"rights"`
	MaxUSD     float64            `json:"max_usd"`
	StartedAt  time.Time          `json:"started_at"`
	FinishedAt time.Time          `json:"finished_at,omitzero"`
	Outcome    RunOutcome         `json:"outcome"`
	SpentUSD   float64            `json:"spent_usd"`
	Error      string             `json:"error,omitempty"`
	// Ledger is the run's ledger as encoded by the app. Storage keeps it
	// as is and does not interpret it.
	Ledger json.RawMessage `json:"ledger,omitempty"`
}

// RunJournal is the append-only record of pipeline runs. The app writes a
// run's record before its first provider call and updates it as the run
// spends money and when it ends.
type RunJournal interface {
	// StartRun appends a new record and returns the id it was given. It
	// never replaces an existing record.
	StartRun(ctx context.Context, rec RunRecord) (string, error)
	// UpdateRun replaces the record of a run that StartRun created. It
	// fails for any other id.
	UpdateRun(ctx context.Context, rec RunRecord) error
	// Runs returns the records of a project's runs, oldest first.
	Runs(ctx context.Context, projectID string) ([]RunRecord, error)
}

// Clock tells the time. The app never reads the system clock itself, so
// tests control every timestamp.
type Clock interface {
	Now() time.Time
}
