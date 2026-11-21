package app_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// The fake chapter in pipeline_test.go makes 9 paid provider calls, in
// order. Every shot is voiced before any is drawn (ADR-0009), and only
// sc1-sh3 has a line: speech sc1-sh3 (~$0.00074), then the character
// sheets of char-1 (Аки) and char-2 (Рен), a project step ($0.08 each,
// ADR-0014), keyframes sc1-sh1..sh4 ($0.04 each), animate sc1-sh4 (a silent
// shot keeps the planned 4s: 4s × $0.11 = $0.44), keyframe sc2-sh1. About
// $0.801 in total.
// Before them come the fake LLM steps bible and scenes, which are free;
// llm_steps_test.go prices them.

// meter counts real provider calls, so a test can prove that a refused call
// never reached the provider.
type meter struct{ calls int }

// meteredImages applies its overrides to keyframes and character sheets
// alike.
type meteredImages struct {
	fake.Images
	m           *meter
	estimateErr error
	quoteUSD    float64  // if set, estimate this instead of the fake price
	billUSD     *float64 // if set, bill this instead of the fake price
}

func usd(v float64) *float64 { return &v }

func (i meteredImages) quote(price float64) (float64, error) {
	if i.estimateErr != nil {
		return 0, i.estimateErr
	}
	if i.quoteUSD > 0 {
		return i.quoteUSD, nil
	}
	return price, nil
}

func (i meteredImages) bill(out ports.Generated, err error) (ports.Generated, error) {
	i.m.calls++
	if i.billUSD != nil {
		out.CostUSD = *i.billUSD
	}
	return out, err
}

func (i meteredImages) EstimateKeyframe(context.Context, ports.KeyframeRequest) (float64, error) {
	return i.quote(fake.KeyframeUSD)
}

func (i meteredImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	return i.bill(i.Images.Keyframe(ctx, req))
}

func (i meteredImages) EstimateCharacterSheet(context.Context, ports.CharacterSheetRequest) (float64, error) {
	return i.quote(fake.CharacterSheetUSD)
}

func (i meteredImages) CharacterSheet(ctx context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	return i.bill(i.Images.CharacterSheet(ctx, req))
}

// meteredAnalyzer and meteredWriter wrap the fake LLM steps. By default
// they are free like the fakes; quoteUSD and bills give them a price, one
// bill per attempt, the last one accepted unless err is set.
type meteredAnalyzer struct {
	fake.Analyzer
	m        *meter
	name     string // overrides Name, i.e. the analyzer's cache identity
	quoteUSD float64
	bills    []float64
	err      error // returned together with the billed attempts
}

func attempts(bills []float64, failed bool) []ports.LLMAttempt {
	out := make([]ports.LLMAttempt, len(bills))
	for i, b := range bills {
		out[i] = ports.LLMAttempt{CostUSD: b, Rejected: failed || i < len(bills)-1}
	}
	return out
}

func (a meteredAnalyzer) Name() string {
	if a.name != "" {
		return a.name
	}
	return a.Analyzer.Name()
}

func (a meteredAnalyzer) EstimateBible(context.Context, []domain.Chapter, domain.StoryBible) (float64, error) {
	return a.quoteUSD, nil
}

func (a meteredAnalyzer) ExtractBible(ctx context.Context, chs []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	a.m.calls++
	bible, call, err := a.Analyzer.ExtractBible(ctx, chs, prev)
	if a.bills != nil {
		call.Attempts = attempts(a.bills, a.err != nil)
	}
	if a.err != nil {
		return domain.StoryBible{}, call, a.err
	}
	return bible, call, err
}

type meteredWriter struct {
	fake.Screenwriter
	m        *meter
	quoteUSD float64
	bills    []float64
	got      *ports.ScenesRequest // if set, records the last request
}

func (w meteredWriter) EstimateScenes(context.Context, ports.ScenesRequest) (float64, error) {
	return w.quoteUSD, nil
}

func (w meteredWriter) WriteScenes(ctx context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	w.m.calls++
	if w.got != nil {
		*w.got = req
	}
	scenes, call, err := w.Screenwriter.WriteScenes(ctx, req)
	if w.bills != nil {
		call.Attempts = attempts(w.bills, false)
	}
	return scenes, call, err
}

type meteredVideo struct {
	fake.Video
	m *meter
}

func (v meteredVideo) Animate(ctx context.Context, req ports.AnimateRequest) (ports.Generated, error) {
	v.m.calls++
	return v.Video.Animate(ctx, req)
}

type meteredSpeech struct {
	ports.SpeechSynth
	m *meter
}

func (s meteredSpeech) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	s.m.calls++
	return s.SpeechSynth.Speak(ctx, req)
}

func meteredPipeline(t *testing.T, root string, maxUSD float64) (*app.Pipeline, *meter) {
	t.Helper()
	m := &meter{}
	p := newPipeline(t, root)
	p.Images = meteredImages{m: m}
	p.Video = app.NewVideoRouter(meteredVideo{m: m})
	p.Speech = meteredSpeech{SpeechSynth: fake.Speech{}, m: m}
	p.MaxUSD = maxUSD
	return p, m
}

func TestRunChapterStopsBeforeExceedingBudget(t *testing.T) {
	tests := []struct {
		name        string
		maxUSD      float64
		wantCalls   int
		wantShot    string // refused shot
		wantProject string // refused project step; both empty means the run succeeds
		wantStep    string
	}{
		{name: "below the first paid call", maxUSD: 0.0001, wantCalls: 0, wantShot: "demo-ch001-sc1-sh3", wantStep: "speech"},
		{name: "enough for speech, not a sheet", maxUSD: 0.01, wantCalls: 1, wantProject: "demo", wantStep: "charsheet"},
		{name: "one sheet, not the second", maxUSD: 0.1, wantCalls: 2, wantProject: "demo", wantStep: "charsheet"},
		{name: "sheets, not a keyframe", maxUSD: 0.2, wantCalls: 3, wantShot: "demo-ch001-sc1-sh1", wantStep: "keyframe"},
		{name: "enough for keyframes, not the clip", maxUSD: 0.5, wantCalls: 7, wantShot: "demo-ch001-sc1-sh4", wantStep: "animate"},
		{name: "enough for the chapter", maxUSD: 1, wantCalls: 9},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), tc.maxUSD)
			res, err := p.RunChapter(context.Background(), project(), 1)

			if tc.wantShot == "" && tc.wantProject == "" {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
			} else {
				var be *app.BudgetError
				if !errors.As(err, &be) || !errors.Is(err, app.ErrBudgetExceeded) {
					t.Fatalf("want BudgetError matching ErrBudgetExceeded, got %v", err)
				}
				if be.ShotID != tc.wantShot || be.ProjectID != tc.wantProject || be.Step != tc.wantStep {
					t.Errorf("refused shot %q project %q step %s, want %q %q %s",
						be.ShotID, be.ProjectID, be.Step, tc.wantShot, tc.wantProject, tc.wantStep)
				}
				if be.LimitUSD != tc.maxUSD || be.SpentUSD+be.EstimateUSD <= tc.maxUSD {
					t.Errorf("error details do not explain the refusal: %+v", be)
				}
			}
			if m.calls != tc.wantCalls {
				t.Errorf("provider calls = %d, want %d", m.calls, tc.wantCalls)
			}
			if got := res.Ledger.Total(); got > tc.maxUSD {
				t.Errorf("spent $%.4f, limit $%.4f", got, tc.maxUSD)
			}
			if paid := paidRenderEntries(res.Ledger); paid != tc.wantCalls {
				t.Errorf("ledger has %d paid render entries, want one per call (%d)", paid, tc.wantCalls)
			}
		})
	}
}

// paidShotEntries counts render calls booked against a shot.
func paidShotEntries(l app.Ledger) int {
	n := 0
	for _, e := range l.Entries {
		if !e.Cached && e.ShotID != "" {
			n++
		}
	}
	return n
}

// paidRenderEntries counts render calls in the ledger: not cached, and
// booked against a shot or, for character sheets, the project, rather than
// the chapter like the LLM steps.
func paidRenderEntries(l app.Ledger) int {
	n := 0
	for _, e := range l.Entries {
		if !e.Cached && e.ChapterID == "" {
			n++
		}
	}
	return n
}

func TestRunChapterRequiresPositiveBudget(t *testing.T) {
	for _, maxUSD := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		p, m := meteredPipeline(t, t.TempDir(), maxUSD)
		_, err := p.RunChapter(context.Background(), project(), 1)
		if !errors.Is(err, app.ErrNoBudget) {
			t.Errorf("MaxUSD=%v: want ErrNoBudget, got %v", maxUSD, err)
		}
		if m.calls != 0 {
			t.Errorf("MaxUSD=%v: %d provider calls without a budget", maxUSD, m.calls)
		}
	}
}

// Cache hits are free, so an idempotent rerun must never hit the limit.
func TestCachedRerunIgnoresBudget(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	first, _ := meteredPipeline(t, root, 1)
	if _, err := first.RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	again, m := meteredPipeline(t, root, 0.000001)
	if _, err := again.RunChapter(ctx, project(), 1); err != nil {
		t.Fatalf("cached rerun must pass any positive budget, got %v", err)
	}
	if m.calls != 0 {
		t.Fatalf("cached rerun made %d provider calls", m.calls)
	}
}

// A run stopped by the budget keeps what it paid for: the rerun with a
// higher limit pays only for the rest, and nothing is paid twice.
func TestRerunAfterBudgetStopPaysOnlyForTheRest(t *testing.T) {
	ctx := context.Background()
	full, err := newPipeline(t, t.TempDir()).RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	stopped, _ := meteredPipeline(t, root, 0.5)
	partial, err := stopped.RunChapter(ctx, project(), 1)
	if !errors.Is(err, app.ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	if partial.Ledger.Total() == 0 {
		t.Fatal("a stopped run must still report what it spent")
	}

	resumed, m := meteredPipeline(t, root, 1)
	rest, err := resumed.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.calls != 2 {
		t.Errorf("resume made %d provider calls, want 2 (clip and last keyframe)", m.calls)
	}
	if got, want := partial.Ledger.Total()+rest.Ledger.Total(), full.Ledger.Total(); math.Abs(got-want) > 1e-9 {
		t.Errorf("stopped + resumed spent $%.6f, one full run spends $%.6f", got, want)
	}
}

func TestEstimateErrorStopsTheCall(t *testing.T) {
	errQuote := errors.New("price list unavailable")
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	images := &meter{}
	p.Images = meteredImages{m: images, estimateErr: errQuote}
	_, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, errQuote) {
		t.Fatalf("want the estimate error, got %v", err)
	}
	if images.calls != 0 {
		t.Fatalf("%d image calls without an estimate", images.calls)
	}
}

// keyframeSpend sums what the keyframes cost, leaving out the speech that
// runs first.
func keyframeSpend(l app.Ledger) float64 { return stepSpend(l, "keyframe") }

// imageSpend sums character sheets and keyframes.
func imageSpend(l app.Ledger) float64 { return stepSpend(l, "charsheet") + keyframeSpend(l) }

func stepSpend(l app.Ledger, step string) float64 {
	var total float64
	for _, e := range l.Entries {
		if e.Step == step {
			total += e.CostUSD
		}
	}
	return total
}

// A provider that bills more than it estimated can overshoot the limit, but
// only until the next reservation, which sees the real spend and is refused.
func TestUnderestimatingProviderIsStoppedOnNextCall(t *testing.T) {
	p, _ := meteredPipeline(t, t.TempDir(), 0.051)
	images := &meter{}
	p.Images = meteredImages{m: images, quoteUSD: 0.01, billUSD: usd(0.04)}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, app.ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	// After ~$0.0007 of speech, images quote $0.01 and bill $0.04: the
	// first sheet sees ~$0.0007 spent, the second ~$0.0407 (+0.01 fits
	// $0.051), the first keyframe ~$0.0807 and is refused.
	if images.calls != 2 {
		t.Errorf("image calls = %d, want 2", images.calls)
	}
	if got := imageSpend(res.Ledger); math.Abs(got-0.08) > 1e-9 {
		t.Errorf("images booked at $%.4f, want the real $0.08", got)
	}
}

// A reported cost that is not a real amount would poison the budget: NaN
// passes every comparison, a negative cost gives money back. The run stops
// and the call is booked at its estimate.
func TestInvalidReportedCostStopsTheRun(t *testing.T) {
	for _, bill := range []float64{math.NaN(), -0.04, math.Inf(1)} {
		p, _ := meteredPipeline(t, t.TempDir(), 1)
		images := &meter{}
		p.Images = meteredImages{m: images, billUSD: usd(bill)}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if !errors.Is(err, app.ErrInvalidCost) {
			t.Errorf("bill %v: want ErrInvalidCost, got %v", bill, err)
		}
		if images.calls != 1 {
			t.Errorf("bill %v: image calls = %d, want 1", bill, images.calls)
		}
		// The first image call is the sheet of char-1.
		if got := imageSpend(res.Ledger); got != fake.CharacterSheetUSD {
			t.Errorf("bill %v: images booked at %v, want the sheet's estimate %v", bill, got, fake.CharacterSheetUSD)
		}
	}
}

// failingPut is a store whose writes fail, like a full disk. Only keys with
// the given prefix fail, so the free LLM steps before the first paid call
// still get stored.
type failingPut struct {
	ports.AssetStore
	prefix string
	err    error
}

func (f failingPut) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if strings.HasPrefix(key, f.prefix) {
		return f.err
	}
	return f.AssetStore.Put(ctx, key, data, contentType)
}

// A paid call must show up in the ledger even if saving its result fails,
// otherwise the money spent becomes invisible.
func TestPaidCallIsRecordedWhenStoreFails(t *testing.T) {
	errDisk := errors.New("disk full")
	p, _ := meteredPipeline(t, t.TempDir(), 1)
	images := &meter{}
	p.Images = meteredImages{m: images}
	p.Store = failingPut{AssetStore: p.Store, prefix: "keyframe/", err: errDisk}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, errDisk) {
		t.Fatalf("want the store error, got %v", err)
	}
	if images.calls != 3 {
		t.Errorf("image calls = %d, want 3 (two sheets, then the keyframe)", images.calls)
	}
	// The speech and the sheets before it are paid and stored too.
	if got := keyframeSpend(res.Ledger); got != fake.KeyframeUSD {
		t.Errorf("keyframe booked at $%.4f, want the paid $%.4f", got, fake.KeyframeUSD)
	}
	want := fake.KeyframeUSD + 2*fake.CharacterSheetUSD + stepSpend(res.Ledger, "speech")
	if got := res.Ledger.Total(); math.Abs(got-want) > 1e-12 {
		t.Errorf("ledger total $%.6f, want $%.6f", got, want)
	}
}
