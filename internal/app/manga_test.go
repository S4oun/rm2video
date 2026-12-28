package app_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// tinyImages draws 4×4 pictures and records what it was asked for. It costs
// what fake.Images does.
type tinyImages struct {
	fake.Images
	panels []ports.KeyframeRequest
	sheets []ports.CharacterSheetRequest
}

func tinyPNG(seed string) []byte {
	img := image.NewGray(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = seed[i%len(seed)]
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func (i *tinyImages) Keyframe(_ context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	i.panels = append(i.panels, req)
	return ports.Generated{Data: tinyPNG(req.Shot.ID), ContentType: "image/png", Provider: i.Name(), CostUSD: fake.KeyframeUSD}, nil
}

func (i *tinyImages) CharacterSheet(_ context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	i.sheets = append(i.sheets, req)
	return ports.Generated{Data: tinyPNG(req.Appearance), ContentType: "image/png", Provider: i.Name(), CostUSD: fake.CharacterSheetUSD}, nil
}

// boards is a fake storyboarder whose layouts can be spoiled and billed.
type boards struct {
	fake.Storyboarder
	quoteUSD, billUSD float64
	// spoil edits the answer to the n-th layout call, from 0.
	spoil   func(n int, ch *domain.MangaChapter)
	cast    func(b *domain.CharacterBible)
	layouts []ports.LayoutRequest
	casts   []ports.CharacterBibleRequest
}

func (b *boards) call() ports.LLMCall {
	return ports.LLMCall{Provider: b.Name(), Attempts: []ports.LLMAttempt{{CostUSD: b.billUSD}}}
}

func (b *boards) EstimateLayout(context.Context, ports.LayoutRequest) (float64, error) {
	return b.quoteUSD, nil
}

func (b *boards) ExtractCharacterBible(ctx context.Context, req ports.CharacterBibleRequest) (domain.CharacterBible, ports.LLMCall, error) {
	b.casts = append(b.casts, req)
	out, call, err := b.Storyboarder.ExtractCharacterBible(ctx, req)
	if b.cast != nil {
		b.cast(&out)
	}
	return out, call, err
}

func (b *boards) WriteLayout(ctx context.Context, req ports.LayoutRequest) (domain.MangaChapter, ports.LLMCall, error) {
	n := len(b.layouts)
	b.layouts = append(b.layouts, req)
	out, _, err := b.Storyboarder.WriteLayout(ctx, req)
	if b.spoil != nil {
		b.spoil(n, &out)
	}
	return out, b.call(), err
}

func mangaPipeline(t *testing.T, root string) (*app.Pipeline, *boards, *tinyImages) {
	t.Helper()
	store, err := fsstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	b, images := &boards{}, &tinyImages{}
	return &app.Pipeline{
		Storyboarder: b, Images: images, Composer: fake.Composer{}, Manga: store,
		Store: store, Repo: store, Runs: store, Clock: &fake.Clock{Start: testStart, Step: time.Second},
		MaxUSD: 10,
	}, b, images
}

func mangaRequest() app.MangaRequest {
	return app.MangaRequest{Chapter: 1, ReadingDir: domain.ReadRTL, Style: domain.StyleBWManga}
}

func TestRunMangaIsIdempotent(t *testing.T) {
	p, b, images := mangaPipeline(t, t.TempDir())
	first, err := p.RunManga(context.Background(), project(), mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Pages) != 1 || len(first.PanelAssets) != 5 || len(images.panels) != 5 || len(images.sheets) != 2 {
		t.Fatalf("pages %d, panel assets %d, panels drawn %d, sheets %d",
			len(first.Pages), len(first.PanelAssets), len(images.panels), len(images.sheets))
	}
	if want := 5*fake.KeyframeUSD + 2*fake.CharacterSheetUSD; math.Abs(first.Ledger.Total()-want) > 1e-9 {
		t.Errorf("spent %v, want %v", first.Ledger.Total(), want)
	}
	steps := map[string]int{}
	for _, e := range first.Ledger.Entries {
		steps[e.Step]++
	}
	if want := map[string]int{app.StepCharacterBible: 1, app.StepLayout: 1, app.StepCharacterSheet: 2, app.StepPanel: 5, app.StepPage: 1}; !reflect.DeepEqual(steps, want) {
		t.Errorf("ledger steps %v, want %v", steps, want)
	}

	second, err := p.RunManga(context.Background(), project(), mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	if second.Ledger.Total() != 0 || second.Ledger.CacheHits() != len(second.Ledger.Entries) {
		t.Errorf("rerun spent %v, %d hits of %d", second.Ledger.Total(), second.Ledger.CacheHits(), len(second.Ledger.Entries))
	}
	if len(b.casts) != 1 || len(b.layouts) != 1 || len(images.panels) != 5 {
		t.Error("rerun called a provider")
	}
	if !reflect.DeepEqual(first.MangaAdaptation, second.MangaAdaptation) {
		t.Error("rerun made a different chapter")
	}
}

// The fixed traits reach the image model word for word in every panel the
// character is in, whatever the layout says; lettering never does.
func TestPanelRequestsCarryFixedTraits(t *testing.T) {
	p, b, images := mangaPipeline(t, t.TempDir())
	p.Style = "thick outlines"
	b.cast = func(c *domain.CharacterBible) { c.Characters[0].ArcState = "bandaged arm" }
	b.spoil = func(_ int, ch *domain.MangaChapter) { ch.Pages[0].Panels[2].AspectSlot = domain.SlotTall }
	res, err := p.RunManga(context.Background(), project(), mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	for i, panel := range res.Chapter.Panels() {
		req := images.panels[i]
		if len(req.Characters) != len(panel.Characters) || len(req.References) != len(panel.Characters) {
			t.Fatalf("panel %s: %d characters, %d references for %d", panel.PanelID, len(req.Characters), len(req.References), len(panel.Characters))
		}
		for j, c := range panel.Characters {
			known, _ := res.Bible.Character(c.ID)
			if traits := known.FixedTraits.Prompt(); traits == "" || req.Characters[j].Appearance != traits {
				t.Errorf("panel %s: appearance %q, want %q", panel.PanelID, req.Characters[j].Appearance, traits)
			}
			if state := strings.Contains(req.Shot.Action, "bandaged arm"); c.ID == "char-1" && !state {
				t.Errorf("panel %s: no arc state in %q", panel.PanelID, req.Shot.Action)
			}
		}
		if !strings.HasPrefix(req.Style, domain.StyleBWManga.Prompt()) || !strings.HasSuffix(req.Style, ", thick outlines") {
			t.Errorf("style %q", req.Style)
		}
		if len(req.Shot.Dialogue) != 0 {
			t.Errorf("panel %s: lettering went to the image model", panel.PanelID)
		}
	}
	if got := images.panels[2].Aspect; got != domain.AspectVertical {
		t.Errorf("a tall panel is drawn in %s", got)
	}
	for _, s := range images.sheets {
		if strings.Contains(s.Appearance, "bandaged") {
			t.Error("the arc state went into a character sheet")
		}
	}
}

func breakR9(ch *domain.MangaChapter) {
	ch.Pages[0].Panels[1].Action = "Аки входит, затем садится"
}

func TestLayoutIsRevisedBeforeDrawing(t *testing.T) {
	tests := []struct {
		name      string
		bad       int // how many first answers break a rule
		wantCalls int
		wantErr   bool
	}{
		{"clean at once", 0, 1, false},
		{"fixed by the first revision", 1, 2, false},
		{"fixed by the last revision", 2, 3, false},
		{"never fixed", 99, 3, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			p, b, images := mangaPipeline(t, root)
			b.quoteUSD, b.billUSD = 0.05, 0.03
			b.spoil = func(n int, ch *domain.MangaChapter) {
				if n < tc.bad {
					breakR9(ch)
				}
			}
			res, err := p.RunManga(context.Background(), project(), mangaRequest())
			if len(b.layouts) != tc.wantCalls {
				t.Fatalf("%d layout calls, want %d", len(b.layouts), tc.wantCalls)
			}
			for i, req := range b.layouts[1:] {
				r := req.Revision
				if r == nil || r.Attempt != i+1 || len(r.Violations) != 1 || r.Violations[0].Rule != domain.RuleOneAction ||
					r.Previous.Pages[0].Panels[1].Action == "" {
					t.Errorf("revision %d: %+v", i+1, r)
				}
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, app.ErrMangaLint) || !strings.Contains(err.Error(), "R9 (page 1, panel ") {
				t.Fatalf("want ErrMangaLint naming the rule, got %v", err)
			}
			if len(images.panels)+len(images.sheets) != 0 {
				t.Error("something was drawn from a layout that breaks the rules")
			}
			if got := res.Ledger.Total(); math.Abs(got-0.09) > 1e-9 {
				t.Errorf("booked $%v, want all three answers, $0.09", got)
			}
			recs, err := p.Runs.Runs(context.Background(), "demo")
			if err != nil || len(recs) != 1 || recs[0].Outcome != ports.RunFailed || recs[0].SpentUSD != res.Ledger.Total() {
				t.Errorf("journal %+v, %v", recs, err)
			}

			// A rerun pays only for asking the last revision again.
			b.spoil = nil
			res, err = p.RunManga(context.Background(), project(), mangaRequest())
			if err != nil {
				t.Fatal(err)
			}
			if len(b.layouts) != tc.wantCalls+1 || res.Ledger.CacheHits() != 3 {
				t.Errorf("rerun: %d layout calls, %d hits", len(b.layouts), res.Ledger.CacheHits())
			}
		})
	}
}

func TestMangaBudgetStopsBeforeTheCall(t *testing.T) {
	tests := []struct {
		name     string
		maxUSD   float64
		quote    float64
		wantStep string
	}{
		{"layout", 0.1, 0.5, app.StepLayout},
		{"character sheet", 0.05, 0, app.StepCharacterSheet},
		{"panel", 0.2, 0, app.StepPanel},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, b, _ := mangaPipeline(t, t.TempDir())
			p.MaxUSD, b.quoteUSD = tc.maxUSD, tc.quote
			res, err := p.RunManga(context.Background(), project(), mangaRequest())
			var be *app.BudgetError
			if !errors.As(err, &be) || be.Step != tc.wantStep {
				t.Fatalf("want a refused %s, got %v", tc.wantStep, err)
			}
			if res.Ledger.Total() > tc.maxUSD {
				t.Errorf("spent %v of %v", res.Ledger.Total(), tc.maxUSD)
			}
			recs, err := p.Runs.Runs(context.Background(), "demo")
			if err != nil || len(recs) != 1 || recs[0].Outcome != ports.RunBudgetExceeded {
				t.Errorf("journal %+v, %v", recs, err)
			}
		})
	}
}

func TestRunMangaRefusesBadInput(t *testing.T) {
	tests := []struct {
		name string
		edit func(p *app.Pipeline, proj *domain.Project, req *app.MangaRequest)
		want error
	}{
		{"no rights", func(_ *app.Pipeline, proj *domain.Project, _ *app.MangaRequest) { proj.Rights = "" }, domain.ErrRightsRequired},
		{"empty chapter", func(_ *app.Pipeline, proj *domain.Project, _ *app.MangaRequest) { proj.Chapters[0].Text = " " }, domain.ErrEmptyChapter},
		{"no such chapter", func(_ *app.Pipeline, _ *domain.Project, req *app.MangaRequest) { req.Chapter = 7 }, domain.ErrInvalid},
		{"direction", func(_ *app.Pipeline, _ *domain.Project, req *app.MangaRequest) { req.ReadingDir = "" }, domain.ErrInvalid},
		{"style", func(_ *app.Pipeline, _ *domain.Project, req *app.MangaRequest) { req.Style = "oil" }, domain.ErrInvalid},
		{"no budget", func(p *app.Pipeline, _ *domain.Project, _ *app.MangaRequest) { p.MaxUSD = 0 }, app.ErrNoBudget},
		{"no composer", func(p *app.Pipeline, _ *domain.Project, _ *app.MangaRequest) { p.Composer = nil }, app.ErrNoMangaSteps},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, b, _ := mangaPipeline(t, t.TempDir())
			proj, req := project(), mangaRequest()
			tc.edit(p, &proj, &req)
			if _, err := p.RunManga(context.Background(), proj, req); !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
			if len(b.casts) != 0 {
				t.Error("text was sent to the storyboarder")
			}
			if recs, err := p.Runs.Runs(context.Background(), "demo"); err != nil || len(recs) != 0 {
				t.Errorf("a refused run left a record: %v, %v", recs, err)
			}
		})
	}
}

// Illustrations of the source become references of the character the text
// next to them names; that character gets no generated sheet.
func TestIllustrationsBecomeReferences(t *testing.T) {
	p, _, images := mangaPipeline(t, t.TempDir())
	art := tinyPNG("art")
	req := mangaRequest()
	req.Illustrations = []domain.Illustration{
		{ID: "ill-001", ContentType: "image/png", Data: art, Anchors: []domain.IllustrationAnchor{{Near: "Рен стоит у ворот."}}},
		{ID: "ill-002", ContentType: "image/png", Data: tinyPNG("x"), Anchors: []domain.IllustrationAnchor{{Near: "Обложка"}}},
	}
	res, err := p.RunManga(context.Background(), project(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(images.sheets) != 1 {
		t.Errorf("%d sheets drawn, want one, for Аки", len(images.sheets))
	}
	ren, _ := res.Bible.Character("char-2")
	if len(ren.ReferenceImages) != 1 {
		t.Fatalf("references %+v", ren.ReferenceImages)
	}
	seen := 0
	for _, r := range images.panels {
		for _, ref := range r.References {
			if ref.CharacterID == "char-2" {
				seen++
				if !bytes.Equal(ref.Data, art) {
					t.Error("the reference is not the illustration")
				}
			}
		}
	}
	if seen == 0 {
		t.Error("no panel got the illustration")
	}

	// Without the illustrations the character falls back to a drawn sheet.
	if _, err := p.RunManga(context.Background(), project(), mangaRequest()); err != nil {
		t.Fatal(err)
	}
	if len(images.sheets) != 2 {
		t.Errorf("%d sheets drawn, want a second one, for Рен", len(images.sheets))
	}
}

func TestNextMangaChapterKeepsCharacters(t *testing.T) {
	p, b, images := mangaPipeline(t, t.TempDir())
	proj := project()
	proj.Chapters = append(proj.Chapters, domain.Chapter{
		ID: "demo-ch002", Index: 2, Text: "Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи.",
	})
	first, err := p.RunManga(context.Background(), proj, mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	b.cast = func(c *domain.CharacterBible) { c.Characters[1].FixedTraits.Hair = "pink hair" }
	req := mangaRequest()
	req.Chapter = 2
	second, err := p.RunManga(context.Background(), proj, req)
	if err != nil {
		t.Fatal(err)
	}
	was, _ := first.Bible.Character("char-2")
	now, _ := second.Bible.Character("char-2")
	if was.Name != "Рен" || !reflect.DeepEqual(was, now) {
		t.Errorf("Рен changed between chapters:\n%+v\n%+v", was, now)
	}
	for _, c := range b.casts[1].Prev.Characters {
		if c.ReferenceImages != nil {
			t.Error("the storyboarder was shown reference images")
		}
	}
	if len(images.sheets) != 3 { // Аки and Рен in chapter 1, Юна in chapter 2
		t.Errorf("%d sheets, want 3", len(images.sheets))
	}

	// Chapter 1 does not extend itself or a later chapter: still free.
	b.cast = nil
	again, err := p.RunManga(context.Background(), proj, mangaRequest())
	if err != nil || again.Ledger.Total() != 0 || again.Ledger.CacheHits() != len(again.Ledger.Entries) {
		t.Errorf("rerun of chapter 1: spent %v, %v", again.Ledger.Total(), err)
	}
}

// A project that already has a video starts from its Story Bible, so ids
// mean the same people in both.
func TestMangaStartsFromTheStoryBible(t *testing.T) {
	p, b, _ := mangaPipeline(t, t.TempDir())
	saved := project()
	saved.Bible = domain.StoryBible{Version: 1, Characters: []domain.Character{{ID: "char-7", Name: "Рен", Appearance: "a scar on the cheek"}}}
	if err := p.Repo.SaveProject(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	res, err := p.RunManga(context.Background(), project(), mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	ren, ok := res.Bible.Character("char-7")
	if !ok || ren.Name != "Рен" || !strings.Contains(ren.FixedTraits.Prompt(), "a scar on the cheek") {
		t.Errorf("got %+v", res.Bible)
	}
	if len(b.casts[0].Prev.Characters) != 1 {
		t.Errorf("the storyboarder started from %+v", b.casts[0].Prev)
	}
}

// A video run between two manga runs writes a Story Bible into project.json.
// It must not change what the storyboarder is asked about a chapter that was
// started without it.
func TestVideoBetweenMangaRunsKeepsTheRerunFree(t *testing.T) {
	for name, firstMaxUSD := range map[string]float64{
		"after a finished run": 10,
		"after a stopped run":  0.05, // the bible and the layout are paid for, nothing is saved yet
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			p, b, images := mangaPipeline(t, root)
			p.MaxUSD = firstMaxUSD
			first, err := p.RunManga(context.Background(), project(), mangaRequest())
			if stopped := errors.Is(err, app.ErrBudgetExceeded); err != nil && !stopped || stopped != (firstMaxUSD < 1) {
				t.Fatal(err)
			}
			if _, err := newPipeline(t, root).RunChapter(context.Background(), project(), 1); err != nil {
				t.Fatal(err)
			}
			if saved, err := p.Repo.LoadProject(context.Background(), "demo"); err != nil || len(saved.Bible.Characters) == 0 {
				t.Fatalf("the video run left no story bible: %v", err)
			}

			p.MaxUSD = 10
			again, err := p.RunManga(context.Background(), project(), mangaRequest())
			if err != nil {
				t.Fatal(err)
			}
			if len(b.casts) != 1 || len(b.layouts) != 1 {
				t.Errorf("the storyboarder was asked again: %d and %d calls", len(b.casts), len(b.layouts))
			}
			if firstMaxUSD < 1 {
				return
			}
			if again.Ledger.Total() != 0 || again.Ledger.CacheHits() != len(again.Ledger.Entries) || len(images.panels) != 5 {
				t.Errorf("rerun spent %v, %d hits of %d", again.Ledger.Total(), again.Ledger.CacheHits(), len(again.Ledger.Entries))
			}
			if !reflect.DeepEqual(first.MangaAdaptation, again.MangaAdaptation) {
				t.Error("rerun made a different chapter")
			}
		})
	}
}

// An edited chapter is a new question anyway, so it starts from the Story
// Bible there is now.
func TestEditedMangaChapterStartsFromTheCurrentStoryBible(t *testing.T) {
	p, b, _ := mangaPipeline(t, t.TempDir())
	if _, err := p.RunManga(context.Background(), project(), mangaRequest()); err != nil {
		t.Fatal(err)
	}
	saved := project()
	saved.Bible = domain.StoryBible{Version: 1, Characters: []domain.Character{{ID: "char-7", Name: "Рен"}}}
	if err := p.Repo.SaveProject(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	proj := project()
	proj.Chapters[0].Text += "\nРен ушёл."
	if _, err := p.RunManga(context.Background(), proj, mangaRequest()); err != nil {
		t.Fatal(err)
	}
	if got := b.casts[1].Prev.Characters; len(got) != 1 || got[0].ID != "char-7" {
		t.Errorf("started from %+v", got)
	}
}

// While chapter 1 is drawn nobody has heard of Юна, so the text around a
// picture of chapter 2 seems to name Рен alone.
func TestIllustrationsOfLaterChaptersWait(t *testing.T) {
	p, _, _ := mangaPipeline(t, t.TempDir())
	proj := project()
	proj.Chapters = append(proj.Chapters, domain.Chapter{
		ID: "demo-ch002", Index: 2, Text: "Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи.",
	})
	req := mangaRequest()
	req.Illustrations = []domain.Illustration{
		{ID: "ill-001", ContentType: "image/png", Data: tinyPNG("cover"), Anchors: []domain.IllustrationAnchor{{Chapter: 0, Near: "Аки"}}},
		{ID: "ill-002", ContentType: "image/png", Data: tinyPNG("both"), Anchors: []domain.IllustrationAnchor{{Chapter: 2, Near: "Рен и Юна"}}},
		{ID: "ill-003", ContentType: "image/png", Data: tinyPNG("ren"), Anchors: []domain.IllustrationAnchor{{Chapter: 2, Near: "Рен один"}}},
	}
	illustrated := func(chapter int) map[string]int {
		t.Helper()
		req.Chapter = chapter
		res, err := p.RunManga(context.Background(), proj, req)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, c := range res.Bible.Characters {
			for _, ref := range c.ReferenceImages {
				if strings.HasPrefix(ref.Key, "illustration/") {
					out[c.Name]++
				}
			}
		}
		return out
	}
	if got, want := illustrated(1), map[string]int{"Аки": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("chapter 1: %v, want %v", got, want)
	}
	if got, want := illustrated(2), map[string]int{"Аки": 1, "Рен": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("chapter 2: %v, want %v", got, want)
	}
}

// badComposer returns pages that must not be cached.
type badComposer struct {
	fake.Composer
	page, balloons string
}

func (c badComposer) Compose(context.Context, ports.ComposeRequest) (ports.ComposedPage, error) {
	return ports.ComposedPage{Generated: ports.Generated{Data: []byte(c.page)}, BalloonsLayout: []byte(c.balloons)}, nil
}

func TestBrokenPageIsNotCached(t *testing.T) {
	for name, c := range map[string]badComposer{
		"not a PNG":       {page: "jpeg", balloons: "{}"},
		"broken balloons": {page: string(tinyPNG("p")), balloons: "{"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _, _ := mangaPipeline(t, t.TempDir())
			p.Composer = c
			if _, err := p.RunManga(context.Background(), project(), mangaRequest()); err == nil {
				t.Fatal("a broken page was accepted")
			}
			p.Composer = fake.Composer{} // the same name, hence the same key
			if _, err := p.RunManga(context.Background(), project(), mangaRequest()); err != nil {
				t.Errorf("the broken page stayed in the cache: %v", err)
			}
		})
	}
}

func TestMangaRunIsLogged(t *testing.T) {
	p, b, _ := mangaPipeline(t, t.TempDir())
	var buf bytes.Buffer
	p.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	b.spoil = func(_ int, ch *domain.MangaChapter) { ch.Pages[0].Panels[1].Characters[0].ID = "secret-id" }
	if _, err := p.RunManga(context.Background(), project(), mangaRequest()); !errors.Is(err, app.ErrMangaLint) {
		t.Fatalf("got %v", err)
	}
	log := buf.String()
	for _, want := range []string{"run started", "step=charbible", "step=layout", "step failed", "outcome=failed"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in the log", want)
		}
	}
	for _, secret := range []string{"secret-id", "опоздала"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log quotes the model's answer: %q", secret)
		}
	}
}

func TestBuildCBZ(t *testing.T) {
	pages := make([][]byte, 11)
	for i := range pages {
		pages[i] = []byte(fmt.Sprint("page ", i+1))
	}
	data, err := app.BuildCBZ(pages)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := app.BuildCBZ(pages); err != nil || !bytes.Equal(data, again) {
		t.Errorf("the same pages gave another archive: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != len(pages) {
		t.Fatalf("%d files, want %d", len(zr.File), len(pages))
	}
	for i, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || f.Name != fmt.Sprintf("page-%03d.png", i+1) || !bytes.Equal(got, pages[i]) {
			t.Errorf("file %d: %s, %q, %v", i, f.Name, got, err)
		}
	}
}

func TestMangaIsSavedForTheNextRun(t *testing.T) {
	root := t.TempDir()
	p, _, _ := mangaPipeline(t, root)
	res, err := p.RunManga(context.Background(), project(), mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := p.Manga.LoadManga(context.Background(), "demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.PanelAssets) != 5 || !reflect.DeepEqual(saved.Pages, res.Pages) || len(saved.Chapter.Panels()) != 5 {
		t.Errorf("saved %+v", saved)
	}
	if _, err := p.Manga.LoadManga(context.Background(), "demo", 2); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}
	// The video's state is not touched.
	if files, _ := filepath.Glob(filepath.Join(root, "projects", "demo", "project.json")); len(files) != 0 {
		t.Error("the manga run wrote project.json")
	}
}
