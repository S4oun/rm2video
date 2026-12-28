package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// ErrNoRunJournal means the pipeline has nowhere to record its runs. A run
// that leaves no record must not send text to providers or spend money.
// See docs/adr/0013-run-journal.md.
var ErrNoRunJournal = errors.New("run journal is not set: Pipeline.Runs and Pipeline.Clock are required")

// startRun reads what earlier runs of the chapter paid for and appends the
// record of a new run. It is called after the project is validated and
// before any provider, so every run that may send text out is on disk.
func (p *Pipeline) startRun(ctx context.Context, b *budget, proj domain.Project, chapter int) (*runState, error) {
	if p.Runs == nil || p.Clock == nil {
		return nil, ErrNoRunJournal
	}
	past, err := p.Runs.Runs(ctx, proj.ID)
	if err != nil {
		return nil, fmt.Errorf("read run journal: %w", err)
	}
	paid := map[string]float64{}
	for _, rec := range past {
		if rec.Chapter != chapter || len(rec.Ledger) == 0 {
			continue
		}
		var l Ledger
		if err := json.Unmarshal(rec.Ledger, &l); err != nil {
			return nil, fmt.Errorf("read run journal: run %s: decode ledger: %w", rec.ID, err)
		}
		l.addPaid(paid)
	}

	rec := ports.RunRecord{
		ProjectID: proj.ID,
		Chapter:   chapter,
		Rights:    proj.Rights,
		MaxUSD:    p.MaxUSD,
		StartedAt: p.Clock.Now(),
		Outcome:   ports.RunUnfinished,
	}
	id, err := p.Runs.StartRun(ctx, rec)
	if err != nil {
		return nil, fmt.Errorf("record run start: %w", err)
	}
	rec.ID = id
	run := &runState{budget: b, record: rec, paidBefore: paid}
	p.logger().LogAttrs(ctx, slog.LevelInfo, "run started", append(run.attrs(),
		slog.String("rights", string(rec.Rights)), slog.Float64("max_usd", rec.MaxUSD))...)
	return run, nil
}

// checkpoint saves the ledger so far into the run's record. It runs after
// every paid call, so a process that dies mid-run still leaves on disk what
// it paid for.
func (p *Pipeline) checkpoint(ctx context.Context, run *runState) error {
	rec, err := run.snapshot()
	if err != nil {
		return err
	}
	if err := p.Runs.UpdateRun(ctx, rec); err != nil {
		return fmt.Errorf("record spend of run %s: %w", rec.ID, err)
	}
	return nil
}

// finishRun records how the run ended and returns runErr, joined with the
// error of saving the record if that failed. The record is saved even if
// ctx was canceled: a run stopped with Ctrl-C must still show its spend.
func (p *Pipeline) finishRun(ctx context.Context, run *runState, runErr error) (err error) {
	var rec ports.RunRecord
	defer func() { p.logRunEnd(ctx, run, rec, err) }()
	rec, err = run.snapshot()
	if err != nil {
		return errors.Join(runErr, err)
	}
	rec.Outcome = outcomeOf(runErr)
	if runErr != nil {
		rec.Error = runErr.Error()
	}
	rec.FinishedAt = p.Clock.Now()
	if err := p.Runs.UpdateRun(context.WithoutCancel(ctx), rec); err != nil {
		return errors.Join(runErr, fmt.Errorf("record end of run %s: %w", rec.ID, err))
	}
	return runErr
}

// logRunEnd reports how the run ended. rec is the record finishRun saved, or
// tried to; err also covers a failure to save it.
func (p *Pipeline) logRunEnd(ctx context.Context, run *runState, rec ports.RunRecord, err error) {
	attrs := append(run.attrs(),
		slog.String("outcome", string(rec.Outcome)),
		slog.Duration("duration", rec.FinishedAt.Sub(rec.StartedAt)),
		slog.Float64("spent_usd", rec.SpentUSD),
		slog.Int("steps", len(run.ledger.Entries)),
		slog.Int("cache_hits", run.ledger.CacheHits()))
	if err != nil {
		attrs = append(attrs, slog.Any("error", ports.LogError(err)))
	}
	p.logger().LogAttrs(ctx, levelOf(ctx, err), "run finished", attrs...)
}

// snapshot is the run's record with the ledger as it is now.
func (run *runState) snapshot() (ports.RunRecord, error) {
	raw, err := json.Marshal(run.ledger)
	if err != nil {
		return ports.RunRecord{}, fmt.Errorf("encode ledger: %w", err)
	}
	rec := run.record
	rec.Ledger = raw
	rec.SpentUSD = run.ledger.Total()
	return rec, nil
}

func outcomeOf(err error) ports.RunOutcome {
	switch {
	case err == nil:
		return ports.RunSucceeded
	case errors.Is(err, ErrBudgetExceeded):
		return ports.RunBudgetExceeded
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ports.RunCanceled
	default:
		return ports.RunFailed
	}
}

// chargeShots sets each shot's CostUSD to what was paid for the assets it
// references, in this run or an earlier one. A cache hit is free for the
// run but not for the shot: its asset was paid for once, and that price
// stays with it. An asset shared by several shots is charged to the first
// of them in render order, the one that paid for it, so shot costs add up
// to what the chapter's current assets cost.
func (run *runState) chargeShots(scenes []domain.Scene) {
	paid := make(map[string]float64, len(run.paidBefore))
	for k, v := range run.paidBefore {
		paid[k] = v
	}
	run.ledger.addPaid(paid)

	charged := map[string]bool{}
	for i := range scenes {
		for j := range scenes[i].Shots {
			s := &scenes[i].Shots[j]
			s.CostUSD = 0
			for _, a := range s.Assets {
				if charged[a.Key] {
					continue
				}
				charged[a.Key] = true
				s.CostUSD += paid[a.Key]
			}
		}
	}
}
