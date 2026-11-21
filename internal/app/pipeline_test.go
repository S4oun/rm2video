package app_test

import (
	"context"
	"errors"
	"testing"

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
		Analyzer: fake.Analyzer{},
		Writer:   fake.Screenwriter{},
		Images:   fake.Images{},
		Video:    app.NewVideoRouter(fake.Video{}),
		Speech:   fake.Speech{},
		Store:    store,
		Repo:     store,
		Style:    "modern seinen anime",
		MaxUSD:   10, // far above a fake chapter; budget_test.go tests the limit
	}
}

func project() domain.Project {
	return domain.Project{
		ID: "demo", Title: "Demo", Source: domain.SourceRanobe, Mode: domain.ModeDramatization,
		Chapters: []domain.Chapter{{ID: "demo-ch001", Index: 1, Text: chapterText}},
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
			if s.Status != domain.ShotVoiced {
				t.Errorf("shot %s ended in %s", s.ID, s.Status)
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
}

func TestRunChapterIsIdempotent(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	if _, err := newPipeline(t, root).RunChapter(ctx, project(), 1); err != nil {
		t.Fatal(err)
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

type panelWriter struct{}

func (panelWriter) WriteScenes(_ context.Context, ch domain.Chapter, _ domain.StoryBible, _ domain.AdaptationMode) ([]domain.Scene, error) {
	return []domain.Scene{{ID: "sc", ChapterID: ch.ID, Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierMotionComic, Status: domain.ShotPlanned,
	}}}}, nil
}

func TestMotionComicShotNeedsPanel(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = panelWriter{}
	_, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, app.ErrPanelRequired) {
		t.Fatalf("want ErrPanelRequired, got %v", err)
	}
}

type takeWriter struct{ take int }

func (w takeWriter) WriteScenes(_ context.Context, ch domain.Chapter, _ domain.StoryBible, _ domain.AdaptationMode) ([]domain.Scene, error) {
	return []domain.Scene{{ID: "sc", ChapterID: ch.ID, Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierStillMotion,
		Status: domain.ShotPlanned, Take: w.take,
	}}}}, nil
}

// A reviewer rejecting a shot must get a new generation, not the cached one.
func TestNewTakeBypassesCache(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	run := func(take int) app.Ledger {
		p := newPipeline(t, root)
		p.Writer = takeWriter{take: take}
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
