package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// takeImages is tinyImages whose picture depends on the take.
type takeImages struct{ tinyImages }

func (i *takeImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	out, err := i.tinyImages.Keyframe(ctx, req)
	out.Data = tinyPNG(fmt.Sprintf("%d/%s", req.Shot.Take, req.Shot.ID)) // it reads 16 bytes
	return out, err
}

// countingComposer remembers which pages it typeset.
type countingComposer struct {
	fake.Composer
	pages []int
	err   error
}

func (c *countingComposer) Compose(ctx context.Context, req ports.ComposeRequest) (ports.ComposedPage, error) {
	c.pages = append(c.pages, req.Page.PageNumber)
	if c.err != nil {
		return ports.ComposedPage{}, c.err
	}
	return c.Composer.Compose(ctx, req)
}

// drawn is a saved chapter of two pages, with the counters at zero. The
// storyboarder is gone: the commands must not need one.
type drawn struct {
	p        *app.Pipeline
	images   *takeImages
	composer *countingComposer
	proj     domain.Project
	made     app.MangaResult
}

func drawnManga(t *testing.T) *drawn {
	t.Helper()
	p, b, _ := mangaPipeline(t, t.TempDir())
	d := &drawn{p: p, images: &takeImages{}, composer: &countingComposer{}}
	p.Images, p.Composer, p.Style = d.images, d.composer, "thick outlines"
	b.cast = func(c *domain.CharacterBible) { c.Characters[0].Aliases = []string{} }
	proj := project()
	proj.Chapters[0].Text = strings.Repeat("Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\n— Пора, Аки, — сказал Рен.\nУтро было тихим, и Аки молчала.\n", 2)
	made, err := p.RunManga(context.Background(), proj, mangaRequest())
	if err != nil {
		t.Fatal(err)
	}
	if len(made.Pages) != 2 || len(made.PanelAssets) != 8 || made.PanelTakes != nil || made.TextEdited {
		t.Fatalf("%d pages, %d panels, takes %v", len(made.Pages), len(made.PanelAssets), made.PanelTakes)
	}
	d.made, d.proj = made, proj
	p.Storyboarder = nil
	d.reset()
	return d
}

func (d *drawn) reset() { d.images.panels, d.images.sheets, d.composer.pages = nil, nil, nil }

func (d *drawn) saved(t *testing.T) domain.MangaAdaptation {
	t.Helper()
	m, err := d.p.LoadManga(context.Background(), "demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// paidSteps lists the steps that were not cache hits.
func paidSteps(l app.Ledger) []string {
	var out []string
	for _, e := range l.Entries {
		if !e.Cached {
			out = append(out, e.Step)
		}
	}
	return out
}

func TestRegenMangaPanel(t *testing.T) {
	d := drawnManga(t)
	const id = "demo-ch001-p002-2"
	last := d.made.MangaAdaptation
	take := func(n int) *int { return &n }
	for _, step := range []struct {
		name  string
		panel string
		take  *int
		want  int
	}{
		{"by id", id, nil, 1},
		{"again, by number", "6", nil, 2},
		{"a chosen take", id, take(7), 7},
		{"after the chosen one", id, nil, 8},
	} {
		t.Run(step.name, func(t *testing.T) {
			d.reset()
			res, panel, err := d.p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: step.panel, Take: step.take})
			if err != nil {
				t.Fatal(err)
			}
			if panel.PanelID != id || len(d.images.panels) != 1 || len(d.images.sheets) != 0 || !slices.Equal(d.composer.pages, []int{2}) {
				t.Fatalf("panel %s: %d panels and %d sheets drawn, pages %v typeset", panel.PanelID, len(d.images.panels), len(d.images.sheets), d.composer.pages)
			}
			if shot := d.images.panels[0].Shot; shot.ID != id || shot.Take != step.want || len(d.images.panels[0].References) == 0 {
				t.Errorf("drew %s take %d with %d references", shot.ID, shot.Take, len(d.images.panels[0].References))
			}
			if got := paidSteps(res.Ledger); !slices.Equal(got, []string{app.StepPanel, app.StepPage}) || res.Ledger.CacheHits() != 8+2 {
				t.Errorf("paid for %v, %d hits", got, res.Ledger.CacheHits())
			}
			if res.Ledger.Total() != fake.KeyframeUSD {
				t.Errorf("spent %v", res.Ledger.Total())
			}
			want := last
			want.PanelAssets, want.Pages = maps.Clone(last.PanelAssets), slices.Clone(last.Pages)
			want.PanelAssets[id], want.Pages[1] = res.PanelAssets[id], res.Pages[1]
			want.PanelTakes, want.LastTakes = map[string]int{id: step.want}, map[string]int{id: step.want}
			if !reflect.DeepEqual(res.MangaAdaptation, want) || res.PanelAssets[id] == last.PanelAssets[id] || res.Pages[1] == last.Pages[1] {
				t.Error("more or less than one panel and its page changed")
			}
			if saved := d.saved(t); saved.PanelAssets[id] != res.PanelAssets[id] || saved.PanelTakes[id] != step.want || saved.Pages[1] != res.Pages[1] {
				t.Error("the new take is not saved")
			}
			last = res.MangaAdaptation
		})
	}
	recs, err := d.p.Runs.Runs(context.Background(), "demo")
	if err != nil || len(recs) != 5 {
		t.Fatalf("%d runs, %v", len(recs), err)
	}
	if rec := recs[4]; rec.Outcome != ports.RunSucceeded || rec.Rights != project().Rights || rec.SpentUSD != fake.KeyframeUSD {
		t.Errorf("record %+v", rec)
	}
}

// Takes drawn before cost nothing: the current one, to export it again, and
// the picture of the first run.
func TestRegenReturnsToATake(t *testing.T) {
	d := drawnManga(t)
	regen := func(take *int) app.MangaResult {
		t.Helper()
		res, _, err := d.p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: "6", Take: take})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	second := regen(nil)
	d.reset()
	zero, one := 0, 1
	for _, tc := range []struct {
		name string
		take *int
		want domain.MangaAdaptation
	}{
		{"current", &one, second.MangaAdaptation},
		{"first run", &zero, d.made.MangaAdaptation},
		{"first run again", &zero, d.made.MangaAdaptation},
		{"back to the retake", &one, second.MangaAdaptation},
	} {
		res := regen(tc.take)
		if paid := paidSteps(res.Ledger); len(paid) != 0 || len(d.images.panels)+len(d.composer.pages) != 0 {
			t.Errorf("%s: paid for %v", tc.name, paid)
		}
		saved := d.saved(t)
		if !maps.Equal(saved.PanelAssets, tc.want.PanelAssets) || !slices.Equal(saved.Pages, tc.want.Pages) || !maps.Equal(saved.PanelTakes, tc.want.PanelTakes) {
			t.Errorf("%s: another chapter is saved, takes %v", tc.name, saved.PanelTakes)
		}
	}
}

// Without a chosen take a panel is always drawn anew, also after the chapter
// went back to the first picture or was run again.
func TestRegenDrawsAnUnusedTake(t *testing.T) {
	regen := func(d *drawn, take *int) (app.MangaResult, domain.MangaPanel, error) {
		return d.p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: "6", Take: take})
	}
	zero, one := 0, 1
	tests := []struct {
		name string
		back func(d *drawn) error
	}{
		{"after take 0", func(d *drawn) error {
			_, _, err := regen(d, &zero)
			return err
		}},
		{"after take 1", func(d *drawn) error {
			_, _, err := regen(d, &one)
			return err
		}},
		{"after the edits were discarded", func(d *drawn) error {
			d.p.Storyboarder = &boards{}
			req := mangaRequest()
			req.DiscardEdits = true
			_, err := d.p.RunManga(context.Background(), d.proj, req)
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := drawnManga(t)
			for range 2 {
				if _, _, err := regen(d, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.back(d); err != nil {
				t.Fatal(err)
			}
			d.reset()
			res, panel, err := regen(d, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.images.panels) != 1 || res.PanelTakes[panel.PanelID] != 3 {
				t.Errorf("%d panels drawn, take %d", len(d.images.panels), res.PanelTakes[panel.PanelID])
			}
		})
	}
}

// Typing the same text again is no edit to protect.
func TestEditMangaTextWithTheSameText(t *testing.T) {
	d := drawnManga(t)
	panel, err := d.made.Chapter.FindPanel("7")
	if err != nil {
		t.Fatal(err)
	}
	edit := func(text string) bool {
		t.Helper()
		res, _, err := d.p.EditMangaText(context.Background(), "demo", app.MangaTextRequest{Chapter: 1, Panel: "7", Balloon: 1, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return res.TextEdited && d.saved(t).TextEdited
	}
	was := panel.Balloons[0].Text
	if edit(was) || len(d.composer.pages) != 0 {
		t.Errorf("the same text counts as an edit, pages %v typeset", d.composer.pages)
	}
	for range 2 {
		if !edit("Идём!") {
			t.Error("an edit is not remembered")
		}
	}
}

func TestRunMangaKeepsEdits(t *testing.T) {
	regen := func(p *app.Pipeline) error {
		_, _, err := p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: "1"})
		return err
	}
	edit := func(p *app.Pipeline) error {
		_, _, err := p.EditMangaText(context.Background(), "demo", app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: "Утро."})
		return err
	}
	for name, change := range map[string]func(p *app.Pipeline) error{"regen": regen, "text": edit} {
		t.Run(name, func(t *testing.T) {
			d := drawnManga(t)
			if err := change(d.p); err != nil {
				t.Fatal(err)
			}
			edited := d.saved(t)
			b := &boards{}
			d.p.Storyboarder = b
			d.reset()
			req, proj := mangaRequest(), project()
			proj.Chapters[0].Text = "Аки вышла к Рену."
			if res, err := d.p.RunManga(context.Background(), proj, req); !errors.Is(err, app.ErrMangaEdited) || res.RunID != "" {
				t.Fatalf("run %q, %v", res.RunID, err)
			}
			if len(b.casts)+len(b.layouts)+len(d.images.panels)+len(d.composer.pages) != 0 || !reflect.DeepEqual(d.saved(t), edited) {
				t.Error("a refused run did something")
			}
			req.DiscardEdits = true
			if _, err := d.p.RunManga(context.Background(), proj, req); err != nil {
				t.Fatal(err)
			}
			if m := d.saved(t); m.TextEdited || len(m.PanelTakes) != 0 {
				t.Error("the edits are still there")
			}
			req.DiscardEdits = false
			if _, err := d.p.RunManga(context.Background(), proj, req); err != nil {
				t.Errorf("a chapter without edits: %v", err)
			}
		})
	}
}

// The new commands log no lettering, not even when the linter quotes it.
func TestMangaChangesDoNotLogLettering(t *testing.T) {
	d := drawnManga(t)
	var log bytes.Buffer
	d.p.Logger = slog.New(app.NewLogHandler(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	ctx := context.Background()
	if _, _, err := d.p.EditMangaText(ctx, "demo", app.MangaTextRequest{Chapter: 1, Panel: "7", Balloon: 1, Text: "Секрет!"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.p.RegenMangaPanel(ctx, "demo", app.MangaRegenRequest{Chapter: 1, Panel: "7"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := d.p.EditMangaText(ctx, "demo", app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: strings.Repeat("Секрет ", 20)})
	if !errors.Is(err, app.ErrMangaLint) {
		t.Fatal(err)
	}
	d.p.Logger.Error("refused", slog.Any("error", ports.LogError(err))) // as a caller would
	if log.Len() == 0 {
		t.Fatal("nothing was logged")
	}
	for _, secret := range []string{"Секрет", "Пора", "Утро"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("the log has %q", secret)
		}
	}
}

func TestEditMangaText(t *testing.T) {
	d := drawnManga(t)
	d.p.Images = nil // not needed at all
	for _, step := range []struct {
		name string
		req  app.MangaTextRequest
		page int
	}{
		{"balloon", app.MangaTextRequest{Chapter: 1, Panel: "7", Balloon: 1, Text: " Идём! "}, 2},
		{"narration", app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: "Утро."}, 1},
		{"sound effect", app.MangaTextRequest{Chapter: 1, Panel: "1", SFX: 1, Text: "бам"}, 1},
	} {
		t.Run(step.name, func(t *testing.T) {
			before := d.saved(t)
			d.reset()
			res, panel, err := d.p.EditMangaText(context.Background(), "demo", step.req)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.images.panels)+len(d.images.sheets) != 0 || !slices.Equal(d.composer.pages, []int{step.page}) {
				t.Fatalf("%d panels drawn, pages %v typeset", len(d.images.panels), d.composer.pages)
			}
			if got := paidSteps(res.Ledger); !slices.Equal(got, []string{app.StepPage}) {
				t.Errorf("paid for %v", got)
			}
			got := panel.Balloons[0].Text
			if step.req.SFX != 0 {
				got = panel.SFX[0].Text
			}
			if got != strings.TrimSpace(step.req.Text) || panel.PageNumber != step.page {
				t.Errorf("panel %+v", panel)
			}
			after := d.saved(t)
			other := 2 - step.page
			if !after.TextEdited || !reflect.DeepEqual(after.PanelAssets, before.PanelAssets) || after.Pages[other] != before.Pages[other] ||
				after.Pages[step.page-1] == before.Pages[step.page-1] || !reflect.DeepEqual(after.Chapter.Pages[other], before.Chapter.Pages[other]) {
				t.Error("more or less than one page changed")
			}
		})
	}

	// An edited page still has to be found when a panel is redrawn after it.
	d.p.Images = d.images
	d.reset()
	res, _, err := d.p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: "1"})
	if err != nil || len(d.images.panels) != 1 || res.Chapter.Pages[0].Panels[0].SFX[0].Text != "бам" {
		t.Errorf("regen after an edit: %d panels, %v", len(d.images.panels), err)
	}
}

func TestMangaChangesRefuseBadRequests(t *testing.T) {
	regen := func(req app.MangaRegenRequest) func(p *app.Pipeline) error {
		return func(p *app.Pipeline) error {
			_, _, err := p.RegenMangaPanel(context.Background(), "demo", req)
			return err
		}
	}
	edit := func(req app.MangaTextRequest) func(p *app.Pipeline) error {
		return func(p *app.Pipeline) error {
			_, _, err := p.EditMangaText(context.Background(), "demo", req)
			return err
		}
	}
	negative := -1
	good := regen(app.MangaRegenRequest{Chapter: 1, Panel: "1"})
	// Nothing at all may be spent, whatever is wrong.
	tests := []struct {
		name string
		set  func(p *app.Pipeline)
		do   func(p *app.Pipeline) error
		want error
	}{
		{"chapter not drawn", nil, regen(app.MangaRegenRequest{Chapter: 2, Panel: "1"}), ports.ErrNotFound},
		{"no such panel", nil, regen(app.MangaRegenRequest{Chapter: 1, Panel: "9"}), domain.ErrInvalid},
		{"negative take", nil, regen(app.MangaRegenRequest{Chapter: 1, Panel: "1", Take: &negative}), domain.ErrInvalid},
		{"no images", func(p *app.Pipeline) { p.Images = nil }, good, app.ErrNoMangaSteps},
		{"no composer", func(p *app.Pipeline) { p.Composer = nil }, good, app.ErrNoMangaSteps},
		{"no budget", func(p *app.Pipeline) { p.MaxUSD = 0 }, good, app.ErrNoBudget},
		{"budget is too small", func(p *app.Pipeline) { p.MaxUSD = fake.KeyframeUSD / 2 }, good, app.ErrBudgetExceeded},
		{"another style", func(p *app.Pipeline) { p.Style = "" }, good, app.ErrMangaSettings},
		{"another composer", func(p *app.Pipeline) { p.Composer = renamedComposer{} }, good, app.ErrMangaSettings},
		{"another composer for a text", func(p *app.Pipeline) { p.Composer = renamedComposer{} },
			edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: "x"}), app.ErrMangaSettings},
		{"text of a chapter not drawn", nil, edit(app.MangaTextRequest{Chapter: 2, Panel: "1", Balloon: 1, Text: "x"}), ports.ErrNotFound},
		{"text without a target", nil, edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Text: "x"}), domain.ErrInvalid},
		{"text with two targets", nil, edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, SFX: 1, Text: "x"}), domain.ErrInvalid},
		{"no such balloon", nil, edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 2, Text: "x"}), domain.ErrInvalid},
		{"empty text", nil, edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: " "}), domain.ErrInvalid},
		{"the linter", nil, edit(app.MangaTextRequest{Chapter: 1, Panel: "1", Balloon: 1, Text: strings.Repeat("ж", 91)}), app.ErrMangaLint},
	}
	d := drawnManga(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := *d.p
			if tc.set != nil {
				tc.set(&p)
			}
			d.reset()
			if err := tc.do(&p); !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
			if len(d.images.panels)+len(d.images.sheets)+len(d.composer.pages) != 0 {
				t.Error("something was generated")
			}
			if !reflect.DeepEqual(d.saved(t).PanelAssets, d.made.PanelAssets) || d.saved(t).TextEdited {
				t.Error("the saved chapter changed")
			}
		})
	}
}

type renamedComposer struct{ fake.Composer }

func (renamedComposer) Name() string { return "other" }

// noRuns is a journal that lost its records.
type noRuns struct{ ports.RunJournal }

func (noRuns) Runs(context.Context, string) ([]ports.RunRecord, error) { return nil, nil }

func TestRegenNeedsDeclaredRights(t *testing.T) {
	d := drawnManga(t)
	d.p.Runs = noRuns{d.p.Runs}
	_, _, err := d.p.RegenMangaPanel(context.Background(), "demo", app.MangaRegenRequest{Chapter: 1, Panel: "1"})
	if !errors.Is(err, domain.ErrRightsRequired) || len(d.images.panels) != 0 {
		t.Errorf("drew %d panels, %v", len(d.images.panels), err)
	}
}

// A picture that was paid for before the page failed is not paid for twice.
func TestStoppedRegenContinues(t *testing.T) {
	d := drawnManga(t)
	d.composer.err = errors.New("no fonts")
	req := app.MangaRegenRequest{Chapter: 1, Panel: "1"}
	if res, _, err := d.p.RegenMangaPanel(context.Background(), "demo", req); err == nil || res.Ledger.Total() != fake.KeyframeUSD {
		t.Fatalf("spent %v, %v", res.Ledger.Total(), err)
	}
	if d.saved(t).PanelTakes != nil {
		t.Error("a stopped run was saved")
	}
	d.composer.err = nil
	res, _, err := d.p.RegenMangaPanel(context.Background(), "demo", req)
	if err != nil || res.Ledger.Total() != 0 || len(d.images.panels) != 1 {
		t.Errorf("rerun spent %v, %d panels drawn, %v", res.Ledger.Total(), len(d.images.panels), err)
	}
}

// A generated sheet is as canonical as a picture the author supplied.
func TestCanonSheetIsNotRedrawn(t *testing.T) {
	const sheet = "charsheet/canon"
	ref := func(key string) []domain.AssetRef { return []domain.AssetRef{{Kind: domain.AssetRefImage, Key: key}} }
	ill := []domain.Illustration{
		{ID: "ill-001", ContentType: "image/png", Data: tinyPNG("new"), Anchors: []domain.IllustrationAnchor{{Near: "Аки стоит у ворот."}}},
	}
	tests := []struct {
		name          string
		refs          []domain.AssetRef
		marks         string // a trait the canon does not know
		illustrations []domain.Illustration
		sheets        int
		keep          bool
	}{
		{"nothing new", ref(sheet), "", nil, 0, true},
		{"new trait", ref(sheet), "scar", nil, 0, true},
		{"illustration", ref(sheet), "", ill, 0, true},
		{"both", ref(sheet), "scar", ill, 0, true},
		{"one of two is lost", append(ref("charsheet/lost"), ref(sheet)...), "scar", ill, 0, true},
		{"the sheet is lost", ref("charsheet/lost"), "", ill, 1, false},
		{"no references yet", nil, "", nil, 1, false},
		{"no references yet, illustration", nil, "", ill, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, b, images := mangaPipeline(t, t.TempDir())
			ctx, art := context.Background(), tinyPNG("canon")
			if err := p.Store.Put(ctx, sheet, art, "image/png"); err != nil {
				t.Fatal(err)
			}
			b.cast = func(c *domain.CharacterBible) { c.Characters[0].FixedTraits.Marks = tc.marks }
			// The other character always has a sheet, so all sheets are of this one.
			canon := domain.CharacterBible{Characters: []domain.MangaCharacter{
				{ID: "char-1", Name: "Аки", FixedTraits: domain.FixedTraits{Hair: "black"}, ReferenceImages: tc.refs},
				{ID: "char-2", Name: "Рен", FixedTraits: domain.FixedTraits{Hair: "red"}, ReferenceImages: ref(sheet)},
			}}
			req := mangaRequest()
			req.Canon, req.Illustrations = &canon, tc.illustrations
			res, err := p.RunManga(ctx, project(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(images.sheets) != tc.sheets {
				t.Errorf("%d sheets drawn, want %d", len(images.sheets), tc.sheets)
			}
			aki, _ := res.Bible.Character("char-1")
			if len(aki.ReferenceImages) != 1 || (aki.ReferenceImages[0].Key == sheet) != tc.keep {
				t.Errorf("references %+v", aki.ReferenceImages)
			}
			seen := false
			for _, panel := range images.panels {
				for _, r := range panel.References {
					if r.CharacterID == "char-1" {
						seen = true
						if bytes.Equal(r.Data, art) != tc.keep {
							t.Errorf("panel %s is drawn from another reference", panel.Shot.ID)
						}
					}
				}
			}
			if !seen {
				t.Error("the character is in no panel")
			}
		})
	}
}

func TestRunMangaExtendsTheCanon(t *testing.T) {
	p, b, images := mangaPipeline(t, t.TempDir())
	ctx := context.Background()
	art := tinyPNG("canon")
	if err := p.Store.Put(ctx, "illustration/canon", art, "image/png"); err != nil {
		t.Fatal(err)
	}
	canon := domain.CharacterBible{Characters: []domain.MangaCharacter{
		{ID: "hero", Name: "Рен", FixedTraits: domain.FixedTraits{Hair: "white hair"},
			ReferenceImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "illustration/canon"}}},
		{ID: "gone", Name: "Юна"},
	}}
	b.cast = func(c *domain.CharacterBible) { c.Characters[0].FixedTraits.Hair = "pink hair" }
	req := mangaRequest()
	req.Canon = &canon
	req.Illustrations = []domain.Illustration{
		{ID: "ill-001", ContentType: "image/png", Data: tinyPNG("new"), Anchors: []domain.IllustrationAnchor{{Near: "Рен стоит у ворот."}}},
	}
	res, err := p.RunManga(ctx, project(), req)
	if err != nil {
		t.Fatal(err)
	}
	if prev := b.casts[0].Prev; !reflect.DeepEqual(prev, canon.WithoutReferences()) {
		t.Errorf("the storyboarder was given %+v", prev)
	}
	hero, _ := res.Bible.Character("hero")
	if hero.FixedTraits.Hair != "white hair" || !reflect.DeepEqual(hero.ReferenceImages, canon.Characters[0].ReferenceImages) {
		t.Errorf("the canon was rewritten: %+v", hero)
	}
	for _, r := range images.panels {
		for _, ref := range r.References {
			if ref.CharacterID == "hero" && !bytes.Equal(ref.Data, art) {
				t.Error("a panel was drawn from another reference")
			}
		}
	}

	// What cannot work is refused before anything is asked or recorded.
	for name, bad := range map[string]domain.CharacterBible{
		"invalid": {Characters: []domain.MangaCharacter{{ID: "x"}}},
		"reference of another store": {Characters: []domain.MangaCharacter{
			{ID: "x", Name: "Рен", ReferenceImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "illustration/none"}}},
		}},
	} {
		req.Canon = &bad
		if _, err := p.RunManga(ctx, project(), req); !errors.Is(err, domain.ErrInvalid) || len(b.casts) != 1 {
			t.Errorf("%s: %d calls, %v", name, len(b.casts), err)
		}
	}
}
