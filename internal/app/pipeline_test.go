package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const chapterText = `Утро было тихим.
Когда Аки вышла из дома, её уже ждал Рен.
— Ты опять опоздала, Аки, — сказал Рен.
Они пошли к школе, и Рен молчал всю дорогу.
Аки думала о вчерашнем сне.`

func newPipeline(t *testing.T, root string) *app.Pipeline {
	t.Helper()
	store, err := fsstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	return &app.Pipeline{
		Analyzer:  fake.Analyzer{},
		Writer:    fake.Screenwriter{},
		Images:    fake.Images{},
		Video:     app.NewVideoRouter(fake.Video{}),
		Speech:    fake.Speech{},
		Assembler: fake.Assembler{},
		Store:     store,
		Repo:      store,
		Style:     "modern seinen anime",
		MaxUSD:    10, // far above a fake chapter; budget_test.go tests the limit
		Runs:      store,
		Clock:     &fake.Clock{Start: testStart, Step: time.Second},
	}
}

// forgetSaved deletes the saved project and scenes but keeps the assets and
// the run journal, so the next run plans the chapter again through the cache
// instead of continuing it.
func forgetSaved(t *testing.T, root string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, "projects", "demo", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
}

// testStart is when the first run of a test starts by the fake clock.
var testStart = time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

func project() domain.Project {
	return domain.Project{
		ID: "demo", Title: "Demo", Source: domain.SourceRanobe, Mode: domain.ModeDramatization,
		Rights:   domain.RightsOwn, // chapterText is our own demo text
		Aspect:   domain.AspectVertical,
		Chapters: []domain.Chapter{{ID: "demo-ch001", Index: 1, Text: chapterText}},
	}
}

// spyAnalyzer records whether the first provider of the pipeline was reached.
type spyAnalyzer struct {
	fake.Analyzer
	called *bool
}

func (a spyAnalyzer) ExtractBible(ctx context.Context, chs []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	*a.called = true
	return a.Analyzer.ExtractBible(ctx, chs, prev)
}

// Without a declared rights basis nothing may reach a provider: not the
// source text to the LLM, and no paid generation.
func TestRunChapterRefusesProjectWithoutRights(t *testing.T) {
	tests := []struct {
		name         string
		rights       domain.RightsBasis
		wantRequired bool
	}{
		{"not declared", "", true},
		{"unknown basis", "fair_use", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), 10)
			analyzed := false
			p.Analyzer = spyAnalyzer{called: &analyzed}
			proj := project()
			proj.Rights = tc.rights

			res, err := p.RunChapter(context.Background(), proj, 1)
			if !errors.Is(err, domain.ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
			if got := errors.Is(err, domain.ErrRightsRequired); got != tc.wantRequired {
				t.Fatalf("ErrRightsRequired: want %v, got error %v", tc.wantRequired, err)
			}
			if analyzed {
				t.Error("source text reached the story analyzer")
			}
			if m.calls != 0 || len(res.Ledger.Entries) != 0 {
				t.Errorf("want no provider calls, got %d calls and %d ledger entries", m.calls, len(res.Ledger.Entries))
			}
			if recs := records(t, p); len(recs) != 0 || res.RunID != "" {
				t.Errorf("a refused project must leave no run record, got %+v", recs)
			}
		})
	}
}

func TestRunChapterRendersEveryShot(t *testing.T) {
	res, err := newPipeline(t, t.TempDir()).RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Project.Bible.Characters) != 2 {
		t.Fatalf("want Аки and Рен in the bible, got %+v", res.Project.Bible.Characters)
	}
	var shots, clips int
	for _, sc := range res.Scenes {
		for _, s := range sc.Shots {
			shots++
			if !s.Rendered() {
				t.Errorf("shot %s (%s) ended in %s", s.ID, s.Tier, s.Status)
			}
			for _, a := range s.Assets {
				if a.Kind == domain.AssetClip {
					clips++
				}
			}
		}
	}
	if shots != 5 || clips != 1 {
		t.Fatalf("want 5 shots and 1 T2 clip, got %d shots, %d clips", shots, clips)
	}
	if res.Ledger.Total() <= 0 {
		t.Fatal("first run must record spend")
	}
	// Every cent booked against a shot is also on that shot.
	var onShots, booked float64
	for _, sc := range res.Scenes {
		for _, s := range sc.Shots {
			onShots += s.CostUSD
		}
	}
	for _, e := range res.Ledger.Entries {
		if e.ShotID != "" {
			booked += e.CostUSD
		}
	}
	if math.Abs(onShots-booked) > 1e-12 || booked == 0 {
		t.Errorf("Shot.CostUSD adds up to $%v, ledger has $%v for shots", onShots, booked)
	}
}

// A target length that is not a number of seconds is refused before any
// provider is called: NaN would otherwise fail only after the bible is paid.
func TestRunChapterRejectsInvalidTarget(t *testing.T) {
	for _, target := range []float64{-1, math.NaN(), math.Inf(1)} {
		p, m := meteredPipeline(t, t.TempDir(), 10)
		analyzed := false
		p.Analyzer = spyAnalyzer{called: &analyzed}
		p.TargetSec = target
		_, err := p.RunChapter(context.Background(), project(), 1)
		if !errors.Is(err, app.ErrInvalidTarget) {
			t.Errorf("TargetSec=%v: want ErrInvalidTarget, got %v", target, err)
		}
		if analyzed || m.calls != 0 {
			t.Errorf("TargetSec=%v: a provider was called", target)
		}
	}
}

// A second run spends nothing, whether it continues the saved scenes or, with
// those gone, plans the chapter again from the cache.
func TestRunChapterIsIdempotent(t *testing.T) {
	for _, planned := range []bool{false, true} {
		t.Run(fmt.Sprintf("planned again %v", planned), func(t *testing.T) { testRerunIsFree(t, planned) })
	}
}

func testRerunIsFree(t *testing.T, planned bool) {
	root := t.TempDir()
	ctx := context.Background()
	if _, err := newPipeline(t, root).RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
	}
	if planned {
		forgetSaved(t, root)
	}
	res, err := newPipeline(t, root).RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Ledger.Total(); got != 0 {
		t.Fatalf("second run must be served from cache, spent $%.4f", got)
	}
	if res.Ledger.CacheHits() != len(res.Ledger.Entries) {
		t.Fatalf("want every step cached, got %d of %d", res.Ledger.CacheHits(), len(res.Ledger.Entries))
	}
	// The LLM steps are generations too: a rerun must not pay for them. A
	// continued chapter does not even look them up.
	for _, step := range []string{app.StepBible, app.StepScenes} {
		if got := hasChapterStep(res.Ledger, step, "demo-ch001"); got != planned {
			t.Errorf("rerun ledger has a %s entry: %v, want %v", step, got, planned)
		}
	}
	if _, calls := res.Ledger.FirstTry(app.StepBible, app.StepScenes); calls != 0 {
		t.Errorf("rerun made %d LLM calls, want 0", calls)
	}
}

func hasChapterStep(l app.Ledger, step, chapterID string) bool {
	for _, e := range l.Entries {
		if e.Step == step && e.ChapterID == chapterID && e.ShotID == "" {
			return true
		}
	}
	return false
}

// The declared basis is stored with the project: a finished run keeps a
// record of what it was started on.
func TestRunChapterPersistsDeclaredRights(t *testing.T) {
	root := t.TempDir()
	proj := project()
	proj.Rights = domain.RightsLicensed
	if _, err := newPipeline(t, root).RunChapter(context.Background(), proj, 1); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "projects", proj.ID, "project.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved domain.Project
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Rights != domain.RightsLicensed {
		t.Fatalf("want rights %q in project.json, got %q", domain.RightsLicensed, saved.Rights)
	}
}

type noVideo struct{}

func (noVideo) Name() string                    { return "none" }
func (noVideo) Supports(domain.RenderTier) bool { return false }
func (noVideo) EstimateAnimate(context.Context, ports.AnimateRequest) (float64, error) {
	return 0, nil
}
func (noVideo) Animate(context.Context, ports.AnimateRequest) (ports.Generated, error) {
	return ports.Generated{}, nil
}

func TestRunChapterFailsWithoutVideoProvider(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Video = app.NewVideoRouter(noVideo{})
	_, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, app.ErrNoProvider) {
		t.Fatalf("want ErrNoProvider, got %v", err)
	}
}

type panelWriter struct{ fake.Screenwriter }

func (panelWriter) Name() string { return "panel-writer" }

func (panelWriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	return []domain.Scene{{ID: "sc", ChapterID: req.Chapter.ID, Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierMotionComic, Status: domain.ShotPlanned,
	}}}}, ports.LLMCall{Provider: "panel-writer"}, nil
}

func TestMotionComicShotNeedsPanel(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = panelWriter{}
	_, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, app.ErrPanelRequired) {
		t.Fatalf("want ErrPanelRequired, got %v", err)
	}
}

type takeWriter struct {
	fake.Screenwriter
	take int
}

// Name includes the take: the writer's output depends on it, and the name
// is part of the scenes cache key.
func (w takeWriter) Name() string { return fmt.Sprintf("take-writer-%d", w.take) }

func (w takeWriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	return []domain.Scene{{ID: "sc", ChapterID: req.Chapter.ID, Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierStillMotion,
		Status: domain.ShotPlanned, Take: w.take,
	}}}}, ports.LLMCall{Provider: w.Name()}, nil
}

// A reviewer rejecting a shot must get a new generation, not the cached one.
func TestNewTakeBypassesCache(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	run := func(take int) app.Ledger {
		p := newPipeline(t, root)
		p.Writer = takeWriter{take: take}
		forgetSaved(t, root) // or the saved take would be continued
		res, err := p.RunChapter(ctx, project(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return res.Ledger
	}
	run(0)
	if again := run(0); again.Total() != 0 {
		t.Fatalf("same take must be cached, spent $%.4f", again.Total())
	}
	if retake := run(1); retake.Total() == 0 {
		t.Fatal("a new take must call the provider again")
	}
}
