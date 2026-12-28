package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// brokenStore fails the cache lookup.
type brokenStore struct {
	memStore
	err error
}

func (s brokenStore) Exists(context.Context, string) (bool, error) { return false, s.err }

// Every call of cached leaves one record that names the step, the shot, the
// provider, the cache result and, if the provider was called, how long it
// took and what it cost.
func TestCachedLogsEveryOutcome(t *testing.T) {
	errFail := errors.New("provider failed")
	shot := func() costTarget { return forShot(&domain.Shot{ID: "sh1"}) }
	chapter := func() costTarget { return forChapter("ch1") }
	hitStore := func(p *Pipeline) {
		if _, _, err := p.cached(context.Background(), &runState{budget: &budget{limit: 1}}, shot(), "keyframe", "key", gen(tries(0.02), nil)); err != nil {
			panic(err)
		}
	}
	tests := []struct {
		name     string
		target   func() costTarget
		prepare  func(p *Pipeline)
		limit    float64
		gen      generation
		level    slog.Level
		msg      string
		cache    string
		called   bool
		cost     float64
		attempts int64
		wantErr  error
	}{
		{name: "miss", target: shot, limit: 1, gen: gen(tries(0.02), nil),
			level: slog.LevelInfo, msg: "step done", cache: "miss", called: true, cost: 0.02, attempts: 1},
		{name: "miss with a retry", target: shot, limit: 1, gen: gen(tries(0.25, 0.5), nil),
			level: slog.LevelInfo, msg: "step done", cache: "miss", called: true, cost: 0.75, attempts: 2},
		{name: "chapter step", target: chapter, limit: 1, gen: gen(tries(0.02), nil),
			level: slog.LevelInfo, msg: "step done", cache: "miss", called: true, cost: 0.02, attempts: 1},
		{name: "hit", target: shot, prepare: hitStore, limit: 1, gen: gen(outcome{}, errFail),
			level: slog.LevelInfo, msg: "step done", cache: "hit"},
		{name: "unbilled failure", target: shot, limit: 1, gen: gen(outcome{}, errFail),
			level: slog.LevelError, msg: "step failed", cache: "miss", called: true, wantErr: errFail},
		{name: "billed failure", target: shot, limit: 1, gen: gen(oneResponse(0.03), errFail),
			level: slog.LevelError, msg: "step failed", cache: "miss", called: true, cost: 0.03, attempts: 1, wantErr: errFail},
		{name: "canceled", target: shot, limit: 1, gen: gen(outcome{}, context.Canceled),
			level: slog.LevelWarn, msg: "step failed", cache: "miss", called: true, wantErr: context.Canceled},
		{name: "over the budget", target: shot, limit: testEstimate / 2, gen: gen(outcome{}, nil),
			level: slog.LevelWarn, msg: "step failed", cache: "miss", wantErr: ErrBudgetExceeded},
		{name: "cache lookup failed", target: shot, limit: 1, gen: gen(outcome{}, nil),
			prepare: func(p *Pipeline) { p.Store = brokenStore{err: errFail} },
			level:   slog.LevelError, msg: "step failed", wantErr: errFail},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{Store: memStore{}, Runs: &memJournal{}, Clock: &fake.Clock{Step: time.Second}}
			if tc.prepare != nil {
				tc.prepare(p)
			}
			var rec logtest.Recorder
			p.Logger = rec.Logger()
			run := newRun(t, tc.limit)
			run.record = ports.RunRecord{ID: "run-1", ProjectID: "p1", Chapter: 3}
			tc.gen.provider = "prov/model"

			_, _, err := p.cached(context.Background(), run, tc.target(), "keyframe", "key", tc.gen)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error %v, want %v", err, tc.wantErr)
			}
			got := append(rec.Records("step done"), rec.Records("step failed")...)
			if len(got) != 1 {
				t.Fatalf("want exactly one step record, got %v", got)
			}
			r := got[0]
			if r.Level != tc.level || r.Message != tc.msg {
				t.Errorf("got %s %q, want %s %q", r.Level, r.Message, tc.level, tc.msg)
			}
			for key, want := range map[string]string{
				"run": "run-1", "project": "p1", "chapter": "3", "step": "keyframe",
				"shot": tc.target().shotID, "provider": "prov/model", "cache": tc.cache,
			} {
				if r.Str(key) != want || r.Has(key) != (want != "") {
					t.Errorf("%s = %q, want %q", key, r.Str(key), want)
				}
			}
			if !strings.HasPrefix(r.Str("key"), "keyframe/") {
				t.Errorf("key = %q", r.Str("key"))
			}
			if r.Has("duration") != tc.called || r.Has("cost_usd") != tc.called || r.Has("attempts") != tc.called {
				t.Fatalf("provider called = %v, record %v", tc.called, r)
			}
			if tc.called && (r.Attrs["duration"].Duration() != time.Second ||
				r.Attrs["cost_usd"].Float64() != tc.cost || r.Attrs["attempts"].Int64() != tc.attempts) {
				t.Errorf("record %v, want 1s, $%v, %d attempts", r, tc.cost, tc.attempts)
			}
			if logged, _ := r.Attrs["error"].Any().(error); !errors.Is(logged, tc.wantErr) {
				t.Errorf("logged error %v, want %v", logged, tc.wantErr)
			}
			if started := len(rec.Records("calling provider")); (started == 1) != tc.called {
				t.Errorf("%d start records, provider called = %v", started, tc.called)
			}
		})
	}
}

// What an adapter logs with its context names the run, step and shot,
// through derived loggers as well; outside a provider call nothing is added.
func TestLogHandlerNamesTheShotOfAProviderCall(t *testing.T) {
	var rec logtest.Recorder
	log := slog.New(NewLogHandler(rec.Handler()))
	p := &Pipeline{Store: memStore{}, Runs: &memJournal{}, Clock: &fake.Clock{}, Logger: log}
	run := newRun(t, 1)
	run.record.ID = "run-1"
	g := gen(tries(0.01), nil)
	call := g.call
	g.call = func(ctx context.Context) (outcome, error) {
		log.With("provider", "prov").WarnContext(ctx, "retrying")
		return call(ctx)
	}
	// The recorder panics on a repeated attribute, so this also checks that
	// the pipeline's own records do not get them twice.
	if _, _, err := p.cached(context.Background(), run, forShot(&domain.Shot{ID: "sh1"}), "speech", "key", g); err != nil {
		t.Fatal(err)
	}
	log.Info("outside")

	in, out := rec.Records("retrying"), rec.Records("outside")
	if len(in) != 1 || in[0].Str("run") != "run-1" || in[0].Str("step") != "speech" ||
		in[0].Str("shot") != "sh1" || in[0].Str("provider") != "prov" {
		t.Errorf("record of the adapter: %v", in)
	}
	if len(out) != 1 || len(out[0].Attrs) != 0 {
		t.Errorf("record outside a call: %v", out)
	}
}

// Without a logger the pipeline is silent and does not read the clock.
func TestNilLogger(t *testing.T) {
	clock := &fake.Clock{Step: time.Second}
	for name, log := range map[string]*slog.Logger{"nil": nil, "discard": slog.New(slog.DiscardHandler)} {
		p := &Pipeline{Store: memStore{}, Runs: &memJournal{}, Clock: clock, Logger: log}
		for range 2 { // a miss, then a hit
			if _, _, err := p.cached(context.Background(), newRun(t, 1), forChapter("c"), "bible", "key", gen(tries(0.01), nil)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if p.logger().Enabled(context.Background(), slog.LevelError) {
			t.Errorf("%s: the logger writes records", name)
		}
	}
	if got := clock.Now(); !got.Equal(clock.Start) {
		t.Errorf("the clock was read %v times", got.Sub(clock.Start).Seconds())
	}
}

// A provider's timeout is a failure; only the end of the run's own context
// is a stop. The outcome in the journal does not make this difference.
func TestLogLevelOfATimeout(t *testing.T) {
	live := func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := live()
		cancel()
		return ctx, cancel
	}
	expired := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Unix(0, 0))
	}
	timeout := fmt.Errorf("send request: %w", context.DeadlineExceeded)
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		err     error
		level   slog.Level
		outcome ports.RunOutcome
	}{
		{"provider timed out", live, timeout, slog.LevelError, ports.RunCanceled},
		{"run out of time", expired, timeout, slog.LevelWarn, ports.RunCanceled},
		{"timeout after Ctrl-C", canceled, timeout, slog.LevelWarn, ports.RunCanceled},
		{"Ctrl-C", canceled, context.Canceled, slog.LevelWarn, ports.RunCanceled},
		{"provider failed", live, errors.New("down"), slog.LevelError, ports.RunFailed},
		{"over the budget", live, &BudgetError{}, slog.LevelWarn, ports.RunBudgetExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			var rec logtest.Recorder
			journal := &memJournal{}
			p := &Pipeline{Store: memStore{}, Runs: journal, Clock: &fake.Clock{}, Logger: rec.Logger()}
			run := newRun(t, 1)
			_, _, err := p.cached(ctx, run, forChapter("c"), "bible", "key", gen(outcome{}, tc.err))
			if err := p.finishRun(ctx, run, err); !errors.Is(err, tc.err) {
				t.Fatalf("error %v, want %v", err, tc.err)
			}
			for _, msg := range []string{"step failed", "run finished"} {
				if got := rec.Records(msg); len(got) != 1 || got[0].Level != tc.level {
					t.Errorf("%s: %v, want level %s", msg, got, tc.level)
				}
			}
			if journal.last.Outcome != tc.outcome {
				t.Errorf("outcome %q, want %q", journal.last.Outcome, tc.outcome)
			}
		})
	}
}
