package fsstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func newStore(t *testing.T) (*fsstore.Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := fsstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

func started(projectID string) ports.RunRecord {
	return ports.RunRecord{
		ProjectID: projectID,
		Chapter:   1,
		Rights:    domain.RightsPublicDomain,
		MaxUSD:    2.5,
		StartedAt: time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC),
		Outcome:   ports.RunUnfinished,
	}
}

// What the app writes is what it reads back, at start and after an update.
func TestRunRecordRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)

	rec := started("demo")
	id, err := s.StartRun(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	rec.ID = id
	assertRuns(t, s, "demo", []ports.RunRecord{rec})

	rec.Outcome = ports.RunBudgetExceeded
	rec.FinishedAt = rec.StartedAt.Add(90 * time.Second)
	rec.SpentUSD = 0.48
	rec.Error = "run budget exceeded"
	rec.Ledger = json.RawMessage(`{"entries":[{"shot_id":"sh1","step":"keyframe","cost_usd":0.04,"cached":false,"key":"keyframe/ab"}]}`)
	if err := s.UpdateRun(ctx, rec); err != nil {
		t.Fatal(err)
	}
	got := assertRuns(t, s, "demo", nil)
	var want, have any
	if err := json.Unmarshal(rec.Ledger, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got[0].Ledger, &have); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("ledger on disk %s, want %s", got[0].Ledger, rec.Ledger)
	}
	got[0].Ledger, rec.Ledger = nil, nil
	if !reflect.DeepEqual(got[0], rec) {
		t.Errorf("record on disk\n got  %+v\n want %+v", got[0], rec)
	}
}

// assertRuns reads the project's runs and, if want is not nil, compares.
func assertRuns(t *testing.T, s *fsstore.Store, projectID string, want []ports.RunRecord) []ports.RunRecord {
	t.Helper()
	got, err := s.Runs(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	if want != nil && !reflect.DeepEqual(got, want) {
		t.Errorf("runs of %s\n got  %+v\n want %+v", projectID, got, want)
	}
	return got
}

// A new run never replaces an earlier one, also across store instances,
// and runs are listed in the order they started.
func TestStartRunAppends(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	var ids []string
	for i := 0; i < 11; i++ {
		if i == 5 { // a new process opening the same store
			var err error
			if s, err = fsstore.New(root); err != nil {
				t.Fatal(err)
			}
		}
		rec := started("demo")
		rec.Chapter = i
		id, err := s.StartRun(ctx, rec)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	runs := assertRuns(t, s, "demo", nil)
	if len(runs) != len(ids) {
		t.Fatalf("want %d runs, got %d", len(ids), len(runs))
	}
	for i, r := range runs {
		if r.ID != ids[i] || r.Chapter != i {
			t.Errorf("run %d is %s chapter %d, want %s chapter %d", i, r.ID, r.Chapter, ids[i], i)
		}
	}
	if other := assertRuns(t, s, "other", nil); len(other) != 0 {
		t.Errorf("a project that never ran has %d runs", len(other))
	}
}

func TestUpdateRunRejectsUnknownRun(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	id, err := s.StartRun(ctx, started("demo"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, project, id string
	}{
		{"never started", "demo", "run-999999"},
		{"other project", "other", id},
		{"not a run id", "demo", "../project"},
		{"empty id", "demo", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := started(tc.project)
			rec.ID = tc.id
			if err := s.UpdateRun(ctx, rec); !errors.Is(err, fsstore.ErrUnknownRun) {
				t.Errorf("want ErrUnknownRun, got %v", err)
			}
		})
	}
}

// A project id becomes one directory under the root and nothing else.
func TestRunJournalStaysInsideRoot(t *testing.T) {
	ctx := context.Background()
	s, root := newStore(t)
	for _, id := range []string{"", ".", "..", "../escape", "a/b", `a\b`, filepath.Join(root, "abs")} {
		if _, err := s.StartRun(ctx, started(id)); err == nil {
			t.Errorf("StartRun accepted project id %q", id)
		}
		if _, err := s.Runs(ctx, id); err == nil {
			t.Errorf("Runs accepted project id %q", id)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a run escaped the store root: %v", err)
	}
}

// Runs that start at the same moment get distinct records; none is lost.
func TestConcurrentStartRunsGetDistinctRecords(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	const n = 16
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = s.StartRun(ctx, started("demo"))
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, id := range ids {
		if errs[i] != nil {
			t.Fatalf("start %d: %v", i, errs[i])
		}
		if seen[id] {
			t.Errorf("run id %s given twice", id)
		}
		seen[id] = true
	}
	if runs := assertRuns(t, s, "demo", nil); len(runs) != n {
		t.Errorf("want %d records, got %d", n, len(runs))
	}
}
