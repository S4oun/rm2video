package app_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// The LLM steps go through Pipeline.cached like any other generation
// (docs/adr/0008-llm-adapters.md): estimated before the call, refused past
// MaxUSD, every billed attempt in the ledger, cached for reruns.

func TestLLMCallOverBudgetIsNotMade(t *testing.T) {
	tests := []struct {
		name          string
		analyzerQuote float64
		writerQuote   float64
		wantStep      string
		wantAnalyzer  int // calls that reached the analyzer
	}{
		{name: "bible does not fit", analyzerQuote: 0.5, wantStep: app.StepBible, wantAnalyzer: 0},
		{name: "scenes do not fit", writerQuote: 0.5, wantStep: app.StepScenes, wantAnalyzer: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, render := meteredPipeline(t, t.TempDir(), 0.1)
			analyzer, writer := &meter{}, &meter{}
			p.Analyzer = meteredAnalyzer{m: analyzer, quoteUSD: tc.analyzerQuote}
			p.Writer = meteredWriter{m: writer, quoteUSD: tc.writerQuote}

			res, err := p.RunChapter(context.Background(), project(), 1)
			var be *app.BudgetError
			if !errors.As(err, &be) || !errors.Is(err, app.ErrBudgetExceeded) {
				t.Fatalf("want BudgetError, got %v", err)
			}
			if be.Step != tc.wantStep || be.ChapterID != "demo-ch001" || be.ShotID != "" {
				t.Errorf("refused %+v, want step %s of chapter demo-ch001", be, tc.wantStep)
			}
			if analyzer.calls != tc.wantAnalyzer || writer.calls != 0 || render.calls != 0 {
				t.Errorf("calls: analyzer %d (want %d), writer %d, render %d; want no refused call made",
					analyzer.calls, tc.wantAnalyzer, writer.calls, render.calls)
			}
			if got := res.Ledger.Total(); got > 0.1 {
				t.Errorf("spent $%.4f past the $0.10 limit", got)
			}
		})
	}
}

// Every attempt of an LLM call is its own paid ledger entry; the share of
// calls accepted on the first try is computed from the ledger.
func TestLLMAttemptsAreBookedOneByOne(t *testing.T) {
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	m := &meter{}
	var got ports.ScenesRequest
	p.TargetSec = 60
	p.Analyzer = meteredAnalyzer{m: m, quoteUSD: 0.05, bills: []float64{0.01, 0.02}}
	p.Writer = meteredWriter{m: m, quoteUSD: 0.05, bills: []float64{0.03}, got: &got}

	res, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		step     string
		attempt  int
		cost     float64
		rejected bool
	}
	want := []row{{app.StepBible, 1, 0.01, true}, {app.StepBible, 2, 0.02, false}, {app.StepScenes, 1, 0.03, false}}
	var llm []row
	for _, e := range res.Ledger.Entries {
		if e.Step != app.StepBible && e.Step != app.StepScenes {
			continue
		}
		if e.ChapterID == "" || e.ShotID != "" || e.Cached || e.Provider != fake.LLMProvider {
			t.Errorf("entry %+v, want a paid chapter-level entry by %s", e, fake.LLMProvider)
		}
		llm = append(llm, row{e.Step, e.Attempt, e.CostUSD, e.Rejected})
	}
	if len(llm) != len(want) {
		t.Fatalf("LLM entries %+v, want %+v", llm, want)
	}
	for i := range want {
		if llm[i].step != want[i].step || llm[i].attempt != want[i].attempt ||
			llm[i].rejected != want[i].rejected || math.Abs(llm[i].cost-want[i].cost) > 1e-12 {
			t.Errorf("entry %d: %+v, want %+v", i, llm[i], want[i])
		}
	}
	if first, calls := res.Ledger.FirstTry(app.StepBible, app.StepScenes); first != 1 || calls != 2 {
		t.Errorf("first-try %d/%d, want 1/2", first, calls)
	}
	if got.TargetSec != 60 || got.Chapter.ID != "demo-ch001" || len(got.Bible.Characters) != 2 {
		t.Errorf("screenwriter got %+v, want the chapter, the new bible and a 60 s target", got)
	}
}

// An LLM call that paid for invalid answers and gave up still cost money.
// It must be in the ledger and count against the budget.
func TestFailedLLMCallIsBookedOnlyIfBilled(t *testing.T) {
	errSchema := errors.New("no valid response")
	tests := []struct {
		name      string
		bills     []float64
		wantTotal float64
	}{
		{name: "billed attempts", bills: []float64{0.01, 0.02, 0.02}, wantTotal: 0.05},
		{name: "nothing billed", bills: []float64{}, wantTotal: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, render := meteredPipeline(t, t.TempDir(), 1)
			analyzer := &meter{}
			p.Analyzer = meteredAnalyzer{m: analyzer, quoteUSD: 0.1, bills: tc.bills, err: errSchema}

			res, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, errSchema) {
				t.Fatalf("want the analyzer error, got %v", err)
			}
			if analyzer.calls != 1 || render.calls != 0 {
				t.Errorf("calls: analyzer %d, rest %d; want 1 and 0", analyzer.calls, render.calls)
			}
			if got := res.Ledger.Total(); math.Abs(got-tc.wantTotal) > 1e-12 {
				t.Errorf("ledger total $%v, want $%v", got, tc.wantTotal)
			}
			if len(res.Ledger.Entries) != len(tc.bills) {
				t.Fatalf("want one entry per billed attempt, got %+v", res.Ledger.Entries)
			}
			for _, e := range res.Ledger.Entries {
				if !e.Rejected {
					t.Errorf("attempt of a failed call not marked rejected: %+v", e)
				}
			}
		})
	}
}

// Like the provider name in the animate key (ADR-0003), the analyzer's name
// is in the bible key: switching from the fake to a real LLM must not serve
// the fake's cached bible.
func TestOtherAnalyzerDoesNotReuseCachedBible(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	if _, err := newPipeline(t, root).RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	forgetSaved(t, root)
	p, _ := meteredPipeline(t, root, 1)
	m := &meter{}
	p.Analyzer = meteredAnalyzer{m: m, name: "another-llm"}
	if _, err := p.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	if m.calls != 1 {
		t.Fatalf("analyzer calls = %d, want 1: its bible is not in the cache", m.calls)
	}
}

// droppingAnalyzer forgets the previous bible, as an LLM might.
type droppingAnalyzer struct{ fake.Analyzer }

func (droppingAnalyzer) ExtractBible(ctx context.Context, chs []domain.Chapter, _ domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	return fake.Analyzer{}.ExtractBible(ctx, chs, domain.StoryBible{Version: 1})
}

// A bible that drops what the previous one had is rejected before it is
// used: saved scenes and voices refer to those ids.
func TestBibleMustExtendThePreviousOne(t *testing.T) {
	p, render := meteredPipeline(t, t.TempDir(), 1)
	p.Analyzer = droppingAnalyzer{}
	proj := project()
	proj.Bible = domain.StoryBible{Version: 1, Characters: []domain.Character{{ID: "char-9", Name: "Юки"}}}
	_, err := p.RunChapter(context.Background(), proj, 1)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	if render.calls != 0 {
		t.Errorf("%d render calls after an invalid bible", render.calls)
	}
}

// dupWriter is a screenwriter without its own checks that returns two
// shots with the same id.
type dupWriter struct {
	fake.Screenwriter
	m *meter
}

func (dupWriter) Name() string { return "dup-writer" }

func (w dupWriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	w.m.calls++
	shot := domain.Shot{ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierStillMotion, Status: domain.ShotPlanned}
	return []domain.Scene{{ID: "sc", ChapterID: req.Chapter.ID, Shots: []domain.Shot{shot, shot}}},
		ports.LLMCall{Provider: "dup-writer", Attempts: []ports.LLMAttempt{{CostUSD: 0.03}}}, nil
}

// An invalid shot list is paid for but not cached: a rerun asks the
// screenwriter again instead of failing on the cached blob forever.
func TestInvalidSceneListIsNotCached(t *testing.T) {
	root := t.TempDir()
	for run := 1; run <= 2; run++ {
		p, render := meteredPipeline(t, root, 1)
		m := &meter{}
		p.Writer = dupWriter{m: m}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("run %d: want ErrInvalid, got %v", run, err)
		}
		if m.calls != 1 || render.calls != 0 {
			t.Errorf("run %d: writer calls %d, render calls %d; want 1 and 0", run, m.calls, render.calls)
		}
		if got := res.Ledger.Total(); math.Abs(got-0.03) > 1e-12 {
			t.Errorf("run %d: booked $%v, want the paid $0.03", run, got)
		}
		for _, e := range res.Ledger.Entries {
			if e.Step == app.StepScenes && !e.Rejected {
				t.Errorf("run %d: unused shot list not marked rejected: %+v", run, e)
			}
		}
	}
}

// estimatingAnalyzer reports an attempt whose bill is unknown, like a paid
// answer that could not be read.
type estimatingAnalyzer struct{ fake.Analyzer }

func (estimatingAnalyzer) EstimateBible(context.Context, []domain.Chapter, domain.StoryBible) (float64, error) {
	return 0.5, nil
}

func (estimatingAnalyzer) ExtractBible(context.Context, []domain.Chapter, domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	return domain.StoryBible{}, ports.LLMCall{Provider: "llm", Attempts: []ports.LLMAttempt{
		{CostUSD: 0.01, Rejected: true}, {CostUSD: 0.2, Rejected: true, Estimated: true},
	}}, errors.New("response could not be read")
}

func TestEstimatedAttemptReachesTheLedger(t *testing.T) {
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	p.Analyzer = estimatingAnalyzer{}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if err == nil {
		t.Fatal("want the analyzer error")
	}
	e := res.Ledger.Entries
	if len(e) != 2 || e[0].Estimated || !e[1].Estimated || e[1].Attempt != 2 || math.Abs(res.Ledger.Total()-0.21) > 1e-12 {
		t.Fatalf("want attempt 2 booked at its $0.20 bound and marked estimated, got %+v", e)
	}
}
