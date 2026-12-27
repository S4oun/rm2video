package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func records(t *testing.T, p *app.Pipeline) []ports.RunRecord {
	t.Helper()
	recs, err := p.Runs.Runs(context.Background(), project().ID)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func ledgerOf(t *testing.T, rec ports.RunRecord) app.Ledger {
	t.Helper()
	var l app.Ledger
	if err := json.Unmarshal(rec.Ledger, &l); err != nil {
		t.Fatalf("run %s: decode ledger: %v", rec.ID, err)
	}
	return l
}

// failingImages fails every keyframe call with err after counting it.
type failingImages struct {
	fake.Images
	m   *meter
	err error
}

func (i failingImages) Keyframe(context.Context, ports.KeyframeRequest) (ports.Generated, error) {
	i.m.calls++
	return ports.Generated{}, i.err
}

// Every run that got past validation leaves a record with the declared
// rights, the limit, the outcome and the spend, and its ledger on disk is
// the one the caller got back.
func TestRunJournalRecordsOutcome(t *testing.T) {
	errProvider := errors.New("provider is down")
	tests := []struct {
		name        string
		maxUSD      float64
		imagesErr   error // if set, every keyframe call fails with it
		wantOutcome ports.RunOutcome
		wantErr     error
		wantSpent   bool
	}{
		{name: "success", maxUSD: 1, wantOutcome: ports.RunSucceeded, wantSpent: true},
		{name: "budget stop", maxUSD: 0.5, wantOutcome: ports.RunBudgetExceeded, wantErr: app.ErrBudgetExceeded, wantSpent: true},
		// The chapter is voiced before the first keyframe fails (ADR-0009),
		// so a run stopped there has paid for its speech.
		{name: "provider error", maxUSD: 1, imagesErr: errProvider, wantOutcome: ports.RunFailed, wantErr: errProvider, wantSpent: true},
		{
			name: "canceled", maxUSD: 1, imagesErr: fmt.Errorf("request: %w", context.Canceled),
			wantOutcome: ports.RunCanceled, wantErr: context.Canceled, wantSpent: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			p, m := meteredPipeline(t, root, tc.maxUSD)
			if tc.imagesErr != nil {
				p.Images = failingImages{m: m, err: tc.imagesErr}
			}
			proj := project()
			proj.Rights = domain.RightsLicensed

			res, err := p.RunChapter(context.Background(), proj, 1)
			if (tc.wantErr == nil && err != nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("want error %v, got %v", tc.wantErr, err)
			}

			recs := records(t, p)
			if len(recs) != 1 {
				t.Fatalf("want one run record, got %d", len(recs))
			}
			rec := recs[0]
			if rec.ID == "" || rec.ID != res.RunID {
				t.Errorf("record id %q, result run id %q", rec.ID, res.RunID)
			}
			if rec.ProjectID != proj.ID || rec.Chapter != 1 || rec.Rights != domain.RightsLicensed || rec.MaxUSD != tc.maxUSD {
				t.Errorf("record does not say what was run: %+v", rec)
			}
			if rec.Outcome != tc.wantOutcome {
				t.Errorf("outcome %q, want %q", rec.Outcome, tc.wantOutcome)
			}
			if (rec.Error != "") != (err != nil) {
				t.Errorf("record error %q for run error %v", rec.Error, err)
			}
			if !rec.StartedAt.Equal(testStart) || !rec.FinishedAt.After(rec.StartedAt) {
				t.Errorf("started %v, finished %v", rec.StartedAt, rec.FinishedAt)
			}
			if rec.SpentUSD != res.Ledger.Total() || (rec.SpentUSD > 0) != tc.wantSpent {
				t.Errorf("record spent $%.4f, ledger $%.4f", rec.SpentUSD, res.Ledger.Total())
			}
			if got := ledgerOf(t, rec); !reflect.DeepEqual(got, res.Ledger) {
				t.Errorf("ledger on disk differs from Result.Ledger:\n disk %+v\n run  %+v", got, res.Ledger)
			}

			// Only a finished run saves the project; a stopped one must
			// not overwrite it.
			_, statErr := os.Stat(filepath.Join(root, "projects", proj.ID, "project.json"))
			if saved := statErr == nil; saved != (err == nil) {
				t.Errorf("project.json saved = %v after run error %v", saved, err)
			}
		})
	}
}

// journalSpy checks the journal at the moment the first provider is called.
type journalSpy struct {
	fake.Analyzer
	t       *testing.T
	journal ports.RunJournal
	seen    *[]ports.RunRecord
}

func (a journalSpy) ExtractBible(ctx context.Context, chs []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	recs, err := a.journal.Runs(ctx, project().ID)
	if err != nil {
		a.t.Error(err)
	}
	*a.seen = recs
	return a.Analyzer.ExtractBible(ctx, chs, prev)
}

// The record exists before the chapter text reaches the first provider:
// a run that dies in the LLM call still says it sent the text, and on
// which rights.
func TestRunIsRecordedBeforeFirstProviderCall(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	var seen []ports.RunRecord
	p.Analyzer = journalSpy{t: t, journal: p.Runs, seen: &seen}
	if _, err := p.RunChapter(context.Background(), project(), 1); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 {
		t.Fatalf("want the run on record before the analyzer call, journal had %d records", len(seen))
	}
	rec := seen[0]
	if rec.Outcome != ports.RunUnfinished || !rec.FinishedAt.IsZero() {
		t.Errorf("want an unfinished record, got outcome %q finished %v", rec.Outcome, rec.FinishedAt)
	}
	if rec.Rights != domain.RightsOwn || rec.MaxUSD != p.MaxUSD || !rec.StartedAt.Equal(testStart) {
		t.Errorf("start record is incomplete: %+v", rec)
	}
}

// crashingImages panics on keyframe call number crashAt, like a process
// killed mid-run: no deferred code of the pipeline gets to record an end.
type crashingImages struct {
	fake.Images
	m       *meter
	crashAt int
}

func (i crashingImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	i.m.calls++
	if i.m.calls == i.crashAt {
		panic("provider crashed")
	}
	return i.Images.Keyframe(ctx, req)
}

// A run that dies mid-way stays on record as unfinished, with every call it
// paid for before dying.
func TestCrashedRunKeepsWhatItPaid(t *testing.T) {
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	p.Images = crashingImages{m: &meter{}, crashAt: 3}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("want the provider panic to propagate")
			}
		}()
		_, _ = p.RunChapter(context.Background(), project(), 1)
	}()

	recs := records(t, p)
	if len(recs) != 1 {
		t.Fatalf("want one run record, got %d", len(recs))
	}
	rec := recs[0]
	if rec.Outcome != ports.RunUnfinished {
		t.Errorf("outcome %q, want %q", rec.Outcome, ports.RunUnfinished)
	}
	l := ledgerOf(t, rec)
	// The free fake LLM steps come first and are on record too; the paid
	// render calls are the speech of the chapter (ADR-0009), the two
	// character sheets, a project step (ADR-0014), and the two keyframes
	// before the crash.
	if paid := paidShotEntries(l); paid != 3 {
		t.Errorf("want the speech and 2 keyframes paid before the crash on disk, got %d paid shot entries", paid)
	}
	if got := stepSpend(l, "charsheet"); got != 2*fake.CharacterSheetUSD {
		t.Errorf("want both character sheets on record, got $%.4f", got)
	}
	if want := 2*fake.KeyframeUSD + 2*fake.CharacterSheetUSD + stepSpend(l, "speech"); math.Abs(rec.SpentUSD-want) > 1e-9 || math.Abs(l.Total()-want) > 1e-9 {
		t.Errorf("record spent $%.4f, ledger $%.4f, want $%.4f", rec.SpentUSD, l.Total(), want)
	}
}

// Runs are appended: a rerun gets its own record and leaves earlier ones
// as they were.
func TestRunJournalIsAppendOnly(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	first := newPipeline(t, root)
	if _, err := first.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	before := records(t, first)

	second := newPipeline(t, root)
	if _, err := second.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	after := records(t, second)
	if len(before) != 1 || len(after) != 2 {
		t.Fatalf("want 1 then 2 records, got %d then %d", len(before), len(after))
	}
	if !reflect.DeepEqual(after[0], before[0]) {
		t.Errorf("the rerun changed the first record:\n before %+v\n after  %+v", before[0], after[0])
	}
	if after[1].ID == after[0].ID || after[1].SpentUSD != 0 {
		t.Errorf("want a new free record for the cached rerun, got %+v", after[1])
	}
}

func savedShotCosts(t *testing.T, root string) map[string]float64 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "projects", project().ID, "chapter-001.scenes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scenes []domain.Scene
	if err := json.Unmarshal(raw, &scenes); err != nil {
		t.Fatal(err)
	}
	costs := map[string]float64{}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			costs[s.ID] = s.CostUSD
		}
	}
	return costs
}

// A shot keeps what its assets cost even when a later run takes them from
// the cache for free, and when they were paid for by a run that stopped.
func TestShotCostsSurviveReruns(t *testing.T) {
	ctx := context.Background()
	refRoot := t.TempDir()
	full, err := newPipeline(t, refRoot).RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := savedShotCosts(t, refRoot)
	var total float64
	for _, c := range want {
		total += c
	}
	// Character sheets are a project step and belong to no shot (ADR-0014).
	if shots := full.Ledger.Total() - stepSpend(full.Ledger, "charsheet"); math.Abs(total-shots) > 1e-9 {
		t.Fatalf("shot costs add up to $%.6f, the run paid $%.6f for shots", total, shots)
	}

	tests := []struct {
		name  string
		first float64 // limit of the first run; it stops if below the chapter
	}{
		{"cached rerun", 1},
		{"rerun after a budget stop", 0.5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			first, _ := meteredPipeline(t, root, tc.first)
			_, _ = first.RunChapter(ctx, project(), 1) // may stop on the budget

			again, m := meteredPipeline(t, root, 1)
			if _, err := again.RunChapter(ctx, project(), 1); err != nil {
				t.Fatal(err)
			}
			if tc.first >= 1 && m.calls != 0 {
				t.Errorf("cached rerun made %d provider calls", m.calls)
			}
			if got := savedShotCosts(t, root); !reflect.DeepEqual(got, want) {
				t.Errorf("saved shot costs\n got  %v\n want %v", got, want)
			}
		})
	}
}

// failingJournal is a journal whose writes fail, like a full disk.
type failingJournal struct {
	ports.RunJournal
	startErr, updateErr error
}

func (j failingJournal) StartRun(ctx context.Context, rec ports.RunRecord) (string, error) {
	if j.startErr != nil {
		return "", j.startErr
	}
	return j.RunJournal.StartRun(ctx, rec)
}

func (j failingJournal) UpdateRun(ctx context.Context, rec ports.RunRecord) error {
	if j.updateErr != nil {
		return j.updateErr
	}
	return j.RunJournal.UpdateRun(ctx, rec)
}

// Money is not spent without a record of it: a run that cannot be recorded
// does not start, and one that cannot record a payment stops.
func TestRunStopsWhenJournalFails(t *testing.T) {
	errDisk := errors.New("disk full")
	// With "update fails" the first booked call is the LLM bible step, so
	// the run stops right after it: no render call is made.
	tests := []struct {
		name         string
		journal      func(ports.RunJournal) ports.RunJournal
		wantErr      error
		wantAnalyzed bool
	}{
		{"no journal", func(ports.RunJournal) ports.RunJournal { return nil }, app.ErrNoRunJournal, false},
		{"start fails", func(j ports.RunJournal) ports.RunJournal { return failingJournal{RunJournal: j, startErr: errDisk} }, errDisk, false},
		{"update fails", func(j ports.RunJournal) ports.RunJournal { return failingJournal{RunJournal: j, updateErr: errDisk} }, errDisk, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), 1)
			analyzed := false
			p.Analyzer = spyAnalyzer{called: &analyzed}
			p.Runs = tc.journal(p.Runs)

			_, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
			if m.calls != 0 {
				t.Errorf("render calls = %d, want 0", m.calls)
			}
			if analyzed != tc.wantAnalyzed {
				t.Errorf("analyzer called = %v, want %v", analyzed, tc.wantAnalyzed)
			}
		})
	}
}

// crashingPut is a store that dies while writing a keyframe. The free fake
// LLM steps before it are stored normally.
type crashingPut struct{ ports.AssetStore }

func (c crashingPut) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if strings.HasPrefix(key, "keyframe/") {
		panic("killed while storing")
	}
	return c.AssetStore.Put(ctx, key, data, contentType)
}

// The payment is on disk before the asset: a process killed while storing
// it must not leave a paid asset that later runs treat as free.
func TestPaymentIsRecordedBeforeAssetIsStored(t *testing.T) {
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	images := &meter{}
	p.Images = meteredImages{m: images}
	p.Store = crashingPut{p.Store}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("want the store panic to propagate")
			}
		}()
		_, _ = p.RunChapter(context.Background(), project(), 1)
	}()
	if images.calls != 3 {
		t.Fatalf("image calls = %d, want 3 (two character sheets, then the keyframe)", images.calls)
	}
	recs := records(t, p)
	if len(recs) != 1 {
		t.Fatalf("want one run record, got %+v", recs)
	}
	l := ledgerOf(t, recs[0])
	// The speech of the chapter (ADR-0009) and the character sheets
	// (ADR-0014) are paid and stored first.
	if want := fake.KeyframeUSD + 2*fake.CharacterSheetUSD + stepSpend(l, "speech"); math.Abs(recs[0].SpentUSD-want) > 1e-12 {
		t.Fatalf("record spent $%.6f, want the paid keyframe, sheets and speech $%.6f", recs[0].SpentUSD, want)
	}
	var keyframes []app.LedgerEntry
	for _, e := range l.Entries {
		if e.Step == "keyframe" {
			keyframes = append(keyframes, e)
		}
	}
	if len(keyframes) != 1 || keyframes[0].Key == "" || keyframes[0].Cached {
		t.Errorf("want one paid keyframe entry with its asset key, got %+v", l.Entries)
	}
}

// ctxJournal fails writes once ctx is canceled, like a database client.
type ctxJournal struct{ ports.RunJournal }

func (j ctxJournal) UpdateRun(ctx context.Context, rec ports.RunRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return j.RunJournal.UpdateRun(ctx, rec)
}

// cancelingImages cancels the run, like Ctrl-C during a provider call.
type cancelingImages struct {
	fake.Images
	m      *meter
	cancel context.CancelFunc
}

func (i cancelingImages) Keyframe(ctx context.Context, _ ports.KeyframeRequest) (ports.Generated, error) {
	i.m.calls++
	i.cancel()
	return ports.Generated{}, ctx.Err()
}

// A run stopped with Ctrl-C still records how it ended, even with a
// journal that honors the canceled context.
func TestCanceledRunRecordsOutcome(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, m := meteredPipeline(t, t.TempDir(), 1)
	p.Images = cancelingImages{m: m, cancel: cancel}
	p.Runs = ctxJournal{p.Runs}

	_, err := p.RunChapter(ctx, project(), 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	recs := records(t, p)
	if len(recs) != 1 || recs[0].Outcome != ports.RunCanceled || recs[0].FinishedAt.IsZero() {
		t.Fatalf("want a finished canceled record, got %+v", recs)
	}
}

// A journal record whose ledger cannot be read stops the run before any
// provider: shot costs computed without it would be wrong.
func TestUnreadableLedgerStopsTheRun(t *testing.T) {
	p, m := meteredPipeline(t, t.TempDir(), 1)
	analyzed := false
	p.Analyzer = spyAnalyzer{called: &analyzed}
	bad := ports.RunRecord{
		ProjectID: project().ID, Chapter: 1, Rights: domain.RightsOwn, MaxUSD: 1,
		Outcome: ports.RunFailed, Ledger: json.RawMessage(`{"entries":"not a list"}`),
	}
	if _, err := p.Runs.StartRun(context.Background(), bad); err != nil {
		t.Fatal(err)
	}

	_, err := p.RunChapter(context.Background(), project(), 1)
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) {
		t.Fatalf("want a ledger decode error, got %v", err)
	}
	if analyzed || m.calls != 0 {
		t.Errorf("analyzer called = %v, provider calls = %d", analyzed, m.calls)
	}
	if recs := records(t, p); len(recs) != 1 {
		t.Errorf("want no new record, got %d records", len(recs))
	}
}

// 0.4 on top of 0.12: the LLM steps of a run land in its saved record with
// every attempt numbered and booked to the chapter, and a rerun from the
// cache pays nothing for them.
func TestLLMAttemptsReachTheSavedRunRecord(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	llm := func(p *app.Pipeline) *meter {
		m := &meter{}
		p.Analyzer = meteredAnalyzer{m: m, quoteUSD: 0.05, bills: []float64{0.01, 0.02}}
		p.Writer = meteredWriter{m: m, quoteUSD: 0.05, bills: []float64{0.03}}
		return m
	}

	first := newPipeline(t, root)
	llm(first)
	if _, err := first.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	recs := records(t, first)
	if len(recs) != 1 {
		t.Fatalf("want one run record, got %d", len(recs))
	}
	type row struct {
		step     string
		attempt  int
		cost     float64
		rejected bool
	}
	want := []row{{app.StepBible, 1, 0.01, true}, {app.StepBible, 2, 0.02, false}, {app.StepScenes, 1, 0.03, false}}
	var got []row
	for _, e := range ledgerOf(t, recs[0]).Entries {
		if e.Step != app.StepBible && e.Step != app.StepScenes {
			continue
		}
		if e.ChapterID == "" || e.ShotID != "" || e.Key == "" || e.Cached {
			t.Errorf("LLM entry on record %+v, want a paid chapter entry with its asset key", e)
		}
		got = append(got, row{e.Step, e.Attempt, e.CostUSD, e.Rejected})
	}
	if len(got) != len(want) {
		t.Fatalf("LLM entries on record %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].step != want[i].step || got[i].attempt != want[i].attempt ||
			got[i].rejected != want[i].rejected || math.Abs(got[i].cost-want[i].cost) > 1e-12 {
			t.Errorf("record entry %d: %+v, want %+v", i, got[i], want[i])
		}
	}

	forgetSaved(t, root) // plan again, from the cache
	again := newPipeline(t, root)
	m := llm(again)
	res, err := again.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.calls != 0 || res.Ledger.Total() != 0 {
		t.Fatalf("rerun made %d LLM calls and spent $%v, want neither", m.calls, res.Ledger.Total())
	}
	recs = records(t, again)
	if len(recs) != 2 || recs[1].SpentUSD != 0 {
		t.Fatalf("want a second, free run on record, got %+v", recs)
	}
	for _, step := range []string{app.StepBible, app.StepScenes} {
		if !hasChapterStep(ledgerOf(t, recs[1]), step, "demo-ch001") {
			t.Errorf("second record has no cached %s entry", step)
		}
	}
	if _, calls := ledgerOf(t, recs[1]).FirstTry(app.StepBible, app.StepScenes); calls != 0 {
		t.Errorf("second record counts %d LLM calls, want 0", calls)
	}
}

// An empty chapter, e.g. a heading with no text after it, is refused before
// the run starts: no provider is called, nothing is billed, no record.
func TestEmptyChapterReachesNoProvider(t *testing.T) {
	for _, text := range []string{"", "  \n\n "} {
		p, m := meteredPipeline(t, t.TempDir(), 10)
		analyzed := false
		p.Analyzer = spyAnalyzer{called: &analyzed}
		proj := project()
		proj.Chapters[0].Text = text
		res, err := p.RunChapter(context.Background(), proj, 1)
		if !errors.Is(err, domain.ErrEmptyChapter) {
			t.Errorf("text %q: want ErrEmptyChapter, got %v", text, err)
		}
		if analyzed || m.calls != 0 || len(res.Ledger.Entries) != 0 {
			t.Errorf("text %q: a provider was reached", text)
		}
		if recs := records(t, p); len(recs) != 0 || res.RunID != "" {
			t.Errorf("text %q: an empty chapter must leave no run record, got %+v", text, recs)
		}
	}
}
