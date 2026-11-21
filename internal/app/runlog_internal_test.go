package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// memJournal is an in-memory RunJournal for tests that drive cached
// directly, without RunChapter. It keeps the last record written.
type memJournal struct{ last ports.RunRecord }

func (j *memJournal) StartRun(_ context.Context, rec ports.RunRecord) (string, error) {
	j.last = rec
	return "run-000001", nil
}

func (j *memJournal) UpdateRun(_ context.Context, rec ports.RunRecord) error {
	j.last = rec
	return nil
}

func (j *memJournal) Runs(context.Context, string) ([]ports.RunRecord, error) { return nil, nil }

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

// A chapter step billed in several attempts (an LLM asked again) lands in
// the saved run record with every attempt numbered, before the call
// returns, also when the call gives up after paying.
func TestChapterStepAttemptsReachRunRecord(t *testing.T) {
	errGaveUp := errors.New("no valid answer")
	tests := []struct {
		name     string
		gen      generation
		wantErr  error
		wantRej  []bool
		wantCost float64
	}{
		{"accepted on the second try", retried([]float64{0.01, 0.02}, true, nil), nil, []bool{true, false}, 0.03},
		{"gave up after paying", retried([]float64{0.01, 0.01, 0.01}, false, errGaveUp), errGaveUp, []bool{true, true, true}, 0.03},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := fsstore.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p := &Pipeline{Store: store, Runs: store, Clock: &fake.Clock{Step: time.Second}, MaxUSD: 1}
			proj := domain.Project{ID: "demo", Rights: domain.RightsOwn}
			run, err := p.startRun(ctx, newRun(t, 1).budget, proj, 1)
			if err != nil {
				t.Fatal(err)
			}

			_, key, err := p.cached(ctx, run, forChapter("demo-ch001"), "bible", "material", tc.gen)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}

			// Read before finishRun: what is on disk now is all a crash
			// right after the call would leave.
			recs, err := store.Runs(ctx, proj.ID)
			if err != nil || len(recs) != 1 {
				t.Fatalf("want one record, got %d, %v", len(recs), err)
			}
			if strings.Contains(string(recs[0].Ledger), "shot_id") {
				t.Errorf("a chapter step must not carry a shot id: %s", recs[0].Ledger)
			}
			var l Ledger
			if err := json.Unmarshal(recs[0].Ledger, &l); err != nil {
				t.Fatal(err)
			}
			if len(l.Entries) != len(tc.wantRej) {
				t.Fatalf("want %d attempts on record, got %+v", len(tc.wantRej), l.Entries)
			}
			for i, e := range l.Entries {
				if e.Attempt != i+1 || e.Rejected != tc.wantRej[i] || e.ChapterID != "demo-ch001" || e.ShotID != "" || e.Key == "" {
					t.Errorf("entry %d: %+v", i, e)
				}
				if key != "" && e.Key != key {
					t.Errorf("entry %d key %q, asset key %q", i, e.Key, key)
				}
			}
			if d := recs[0].SpentUSD - tc.wantCost; d > 1e-12 || d < -1e-12 {
				t.Errorf("record spent $%v, want $%v", recs[0].SpentUSD, tc.wantCost)
			}
		})
	}
}

// Ledgers written before shot_id became optional still read, and
// rejected attempts count toward the price of their asset.
func TestLedgerReadsOlderEntries(t *testing.T) {
	raw := `{"entries":[
		{"shot_id":"","chapter_id":"ch1","step":"bible","cost_usd":0.01,"cached":false,"attempt":1,"rejected":true,"key":"bible/x"},
		{"shot_id":"","chapter_id":"ch1","step":"bible","cost_usd":0.02,"cached":false,"attempt":2,"key":"bible/x"},
		{"shot_id":"sh1","step":"keyframe","cost_usd":0.04,"cached":false}
	]}`
	var l Ledger
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatal(err)
	}
	paid := map[string]float64{}
	l.addPaid(paid)
	if d := paid["bible/x"] - 0.03; len(paid) != 1 || d > 1e-12 || d < -1e-12 {
		t.Errorf("paid by key %v, want bible/x = 0.03 and nothing for the entry without a key", paid)
	}
}
