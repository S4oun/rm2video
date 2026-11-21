package app_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/ports"
)

// The fake chapter in pipeline_test.go makes 9 provider calls, in order:
// character sheets for char-1 (Аки) and char-2 (Рен) ($0.08 each),
// keyframe sc1-sh1..sh3 ($0.04 each), speech for sc1-sh3 (~$0.00074),
// keyframe sc1-sh4, animate sc1-sh4 (4s × $0.11 = $0.44), keyframe sc2-sh1.
// About $0.801 in total.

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

type meteredVideo struct {
	fake.Video
	m *meter
}

func (v meteredVideo) Animate(ctx context.Context, req ports.AnimateRequest) (ports.Generated, error) {
	v.m.calls++
	return v.Video.Animate(ctx, req)
}

type meteredSpeech struct {
	fake.Speech
	m *meter
}

func (s meteredSpeech) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	s.m.calls++
	return s.Speech.Speak(ctx, req)
}

func meteredPipeline(t *testing.T, root string, maxUSD float64) (*app.Pipeline, *meter) {
	t.Helper()
	m := &meter{}
	p := newPipeline(t, root)
	p.Images = meteredImages{m: m}
	p.Video = app.NewVideoRouter(meteredVideo{m: m})
	p.Speech = meteredSpeech{m: m}
	p.MaxUSD = maxUSD
	return p, m
}

func TestRunChapterStopsBeforeExceedingBudget(t *testing.T) {
	tests := []struct {
		name      string
		maxUSD    float64
		wantCalls int
		wantShot  string // refused shot
		wantChar  string // refused character; both empty means the run succeeds
		wantStep  string
	}{
		{name: "below the first call", maxUSD: 0.01, wantCalls: 0, wantChar: "char-1", wantStep: "charsheet"},
		{name: "one sheet, not the second", maxUSD: 0.1, wantCalls: 1, wantChar: "char-2", wantStep: "charsheet"},
		{name: "sheets, not the first keyframe", maxUSD: 0.18, wantCalls: 2, wantShot: "demo-ch001-sc1-sh1", wantStep: "keyframe"},
		{name: "enough for keyframes, not the clip", maxUSD: 0.5, wantCalls: 7, wantShot: "demo-ch001-sc1-sh4", wantStep: "animate"},
		{name: "enough for the chapter", maxUSD: 1, wantCalls: 9},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), tc.maxUSD)
			res, err := p.RunChapter(context.Background(), project(), 1)

			if tc.wantShot == "" && tc.wantChar == "" {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
			} else {
				var be *app.BudgetError
				if !errors.As(err, &be) || !errors.Is(err, app.ErrBudgetExceeded) {
					t.Fatalf("want BudgetError matching ErrBudgetExceeded, got %v", err)
				}
				if be.ShotID != tc.wantShot || be.CharacterID != tc.wantChar || be.Step != tc.wantStep {
					t.Errorf("refused shot %q character %q step %s, want %q %q %s",
						be.ShotID, be.CharacterID, be.Step, tc.wantShot, tc.wantChar, tc.wantStep)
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
			if paid := len(res.Ledger.Entries) - res.Ledger.CacheHits(); paid != tc.wantCalls {
				t.Errorf("ledger has %d paid entries, want one per call (%d)", paid, tc.wantCalls)
			}
		})
	}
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
	p, m := meteredPipeline(t, t.TempDir(), 1)
	p.Images = meteredImages{m: m, estimateErr: errQuote}
	_, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, errQuote) {
		t.Fatalf("want the estimate error, got %v", err)
	}
	if m.calls != 0 {
		t.Fatalf("%d provider calls without an estimate", m.calls)
	}
}

// A provider that bills more than it estimated can overshoot the limit, but
// only until the next reservation, which sees the real spend and is refused.
func TestUnderestimatingProviderIsStoppedOnNextCall(t *testing.T) {
	p, m := meteredPipeline(t, t.TempDir(), 0.05)
	p.Images = meteredImages{m: m, quoteUSD: 0.01, billUSD: usd(0.04)}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, app.ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	// Quotes $0.01, bills $0.04: the first call sees $0 spent, the second
	// $0.04 (+0.01 = limit), the third $0.08 and is refused.
	if m.calls != 2 {
		t.Errorf("provider calls = %d, want 2", m.calls)
	}
	if got := res.Ledger.Total(); math.Abs(got-0.08) > 1e-9 {
		t.Errorf("ledger total $%.4f, want the real $0.08", got)
	}
}

// A reported cost that is not a real amount would poison the budget: NaN
// passes every comparison, a negative cost gives money back. The run stops
// and the call is booked at its estimate.
func TestInvalidReportedCostStopsTheRun(t *testing.T) {
	for _, bill := range []float64{math.NaN(), -0.04, math.Inf(1)} {
		p, m := meteredPipeline(t, t.TempDir(), 1)
		p.Images = meteredImages{m: m, billUSD: usd(bill)}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if !errors.Is(err, app.ErrInvalidCost) {
			t.Errorf("bill %v: want ErrInvalidCost, got %v", bill, err)
		}
		if m.calls != 1 {
			t.Errorf("bill %v: provider calls = %d, want 1", bill, m.calls)
		}
		if got := res.Ledger.Total(); got != fake.CharacterSheetUSD {
			t.Errorf("bill %v: ledger total %v, want the estimate %v", bill, got, fake.CharacterSheetUSD)
		}
	}
}

// failingPut is a store whose writes fail, like a full disk.
type failingPut struct {
	ports.AssetStore
	err error
}

func (f failingPut) Put(context.Context, string, []byte, string) error { return f.err }

// A paid call must show up in the ledger even if saving its result fails,
// otherwise the money spent becomes invisible.
func TestPaidCallIsRecordedWhenStoreFails(t *testing.T) {
	errDisk := errors.New("disk full")
	p, m := meteredPipeline(t, t.TempDir(), 1)
	p.Store = failingPut{AssetStore: p.Store, err: errDisk}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, errDisk) {
		t.Fatalf("want the store error, got %v", err)
	}
	if m.calls != 1 {
		t.Errorf("provider calls = %d, want 1", m.calls)
	}
	if got := res.Ledger.Total(); got != fake.CharacterSheetUSD {
		t.Errorf("ledger total $%.4f, want the paid $%.4f", got, fake.CharacterSheetUSD)
	}
}
