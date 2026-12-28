package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// recordingImages keeps every keyframe request, so a test can see which
// references reached the model.
type recordingImages struct {
	fake.Images
	keyframes *[]ports.KeyframeRequest
}

func (r recordingImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	*r.keyframes = append(*r.keyframes, req)
	return r.Images.Keyframe(ctx, req)
}

// withBible returns the demo project with Аки already described, as if the
// user had edited the Story Bible. The fake analyzer keeps known characters
// and adds Рен as char-2.
func withBible(aki domain.Character) domain.Project {
	proj := project()
	aki.ID, aki.Name = "char-1", "Аки"
	proj.Bible = domain.StoryBible{Version: 1, Characters: []domain.Character{aki}}
	return proj
}

func entries(l app.Ledger, step string) []app.LedgerEntry {
	var out []app.LedgerEntry
	for _, e := range l.Entries {
		if e.Step == step {
			out = append(out, e)
		}
	}
	return out
}

func TestCharacterSheetsArePaidOnceAndBecomeReferences(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	p, m := meteredPipeline(t, root, 10)
	res, err := p.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}

	sheets := entries(res.Ledger, "charsheet")
	if len(sheets) != 2 {
		t.Fatalf("want a sheet for Аки and Рен, got ledger %+v", sheets)
	}
	for i, c := range res.Project.Bible.Characters {
		e := sheets[i]
		// A sheet is a project step; its key ties it to the character.
		if e.ProjectID != "demo" || e.ShotID != "" || e.Cached || e.CostUSD != fake.CharacterSheetUSD ||
			len(c.RefImages) != 1 || e.Key != c.RefImages[0].Key {
			t.Errorf("sheet entry %d = %+v, want a paid project step for the sheet of %s %+v", i, e, c.ID, c.RefImages)
		}
	}
	for _, c := range res.Project.Bible.Characters {
		if len(c.RefImages) != 1 || c.RefImages[0].Kind != domain.AssetRefImage {
			t.Fatalf("%s: want one generated ref_image, got %+v", c.ID, c.RefImages)
		}
		ok, err := p.Store.Exists(ctx, c.RefImages[0].Key)
		if err != nil || !ok {
			t.Errorf("%s: sheet %s is not in the store (%v)", c.ID, c.RefImages[0].Key, err)
		}
	}
	// Sheet cost belongs to no shot; the fake LLM steps are free.
	var shotCost float64
	for _, sc := range res.Scenes {
		for _, s := range sc.Shots {
			shotCost += s.CostUSD
		}
	}
	if want := res.Ledger.Total() - 2*fake.CharacterSheetUSD; shotCost < want-1e-9 || shotCost > want+1e-9 {
		t.Errorf("shots cost $%.6f, want ledger total minus sheets $%.6f", shotCost, want)
	}

	// The rerun feeds the saved bible back in, as the next chapter would.
	again, m2 := meteredPipeline(t, root, 10)
	proj := project()
	proj.Bible = res.Project.Bible
	res2, err := again.RunChapter(ctx, proj, 1)
	if err != nil {
		t.Fatal(err)
	}
	if m2.calls != 0 || res2.Ledger.Total() != 0 {
		t.Fatalf("rerun paid $%.4f for %d calls", res2.Ledger.Total(), m2.calls)
	}
	for _, c := range res2.Project.Bible.Characters {
		if len(c.RefImages) != 1 {
			t.Errorf("%s: rerun must replace its own sheet, not add one: %+v", c.ID, c.RefImages)
		}
	}
	if m.calls != 9 {
		t.Errorf("first run made %d provider calls, want 9", m.calls)
	}
}

func TestKeyframeGetsReferencesOfItsCharacters(t *testing.T) {
	var got []ports.KeyframeRequest
	p := newPipeline(t, t.TempDir())
	p.Images = recordingImages{keyframes: &got}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	appearance := map[string]string{}
	for _, c := range res.Project.Bible.Characters {
		appearance[c.ID] = c.Appearance
	}
	if len(got) != 5 {
		t.Fatalf("want 5 keyframes, got %d", len(got))
	}
	for _, req := range got {
		if len(req.References) != len(req.Shot.Characters) {
			t.Errorf("shot %s with %v got %d references", req.Shot.ID, req.Shot.Characters, len(req.References))
			continue
		}
		for i, ref := range req.References {
			id := req.Shot.Characters[i]
			sheet, err := (fake.Images{}).CharacterSheet(context.Background(), ports.CharacterSheetRequest{
				Appearance: appearance[id], Style: p.Style,
			})
			if err != nil {
				t.Fatal(err)
			}
			if ref.CharacterID != id || !bytes.Equal(ref.Data, sheet.Data) {
				t.Errorf("shot %s reference %d = %s, want the sheet of %s", req.Shot.ID, i, ref.CharacterID, id)
			}
			if len(req.Characters[i].RefImages) != 1 {
				t.Errorf("shot %s: character %s carries no ref image", req.Shot.ID, id)
			}
		}
	}
}

// What a keyframe looks like depends on the references it was drawn from,
// so changing them must regenerate exactly the keyframes of that character.
func TestKeyframeCacheKeyDependsOnReferences(t *testing.T) {
	ctx := context.Background()
	const userRef = "user/aki.png"
	tests := []struct {
		name   string
		first  domain.Character
		second domain.Character
		before func(t *testing.T, p *app.Pipeline) // runs between the two runs
		sheets int                                 // paid character sheets on the second run
	}{
		{
			name:   "appearance changed",
			first:  domain.Character{Appearance: "red scarf"},
			second: domain.Character{Appearance: "blue scarf"},
			sheets: 1,
		},
		{
			name:   "user reference redrawn under the same key",
			first:  domain.Character{Appearance: "red scarf", RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: userRef}}},
			second: domain.Character{Appearance: "red scarf", RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: userRef}}},
			before: func(t *testing.T, p *app.Pipeline) {
				if err := p.Store.Put(ctx, userRef, []byte("aki v2"), "image/png"); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			p := newPipeline(t, root)
			if err := p.Store.Put(ctx, userRef, []byte("aki v1"), "image/png"); err != nil {
				t.Fatal(err)
			}
			first, err := p.RunChapter(ctx, withBible(tc.first), 1)
			if err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				tc.before(t, p)
			}
			// The user edits Аки in the bible the first run saved.
			proj := project()
			proj.Bible = first.Project.Bible
			proj.Bible.Characters = append([]domain.Character(nil), proj.Bible.Characters...)
			proj.Bible.Characters[0].Appearance = tc.second.Appearance
			if len(tc.second.RefImages) > 0 {
				proj.Bible.Characters[0].RefImages = tc.second.RefImages
			}
			res, err := newPipeline(t, root).RunChapter(ctx, proj, 1)
			if err != nil {
				t.Fatal(err)
			}

			aki, _ := res.Project.Bible.Character("char-1")
			paidSheets := 0
			for _, e := range entries(res.Ledger, "charsheet") {
				if !e.Cached {
					paidSheets++
					if len(aki.RefImages) == 0 || e.Key != aki.RefImages[0].Key {
						t.Errorf("only Аки changed, yet sheet %s was paid", e.Key)
					}
				}
			}
			if paidSheets != tc.sheets {
				t.Errorf("paid %d character sheets, want %d", paidSheets, tc.sheets)
			}
			withAki := map[string]bool{}
			for _, sc := range res.Scenes {
				for _, s := range sc.Shots {
					for _, id := range s.Characters {
						withAki[s.ID] = withAki[s.ID] || id == "char-1"
					}
				}
			}
			for _, e := range entries(res.Ledger, "keyframe") {
				if regenerated := !e.Cached; regenerated != withAki[e.ShotID] {
					t.Errorf("keyframe %s: regenerated=%v, Аки in shot=%v", e.ShotID, regenerated, withAki[e.ShotID])
				}
			}
		})
	}
}

func TestCharacterSheetSkipped(t *testing.T) {
	tests := []struct {
		name     string
		aki      domain.Character
		wantRefs []domain.AssetRef
	}{
		{
			name:     "user supplied a reference",
			aki:      domain.Character{Appearance: "red scarf", RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "user/aki.png"}}},
			wantRefs: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "user/aki.png"}},
		},
		{
			name: "no appearance to draw from",
			aki:  domain.Character{Appearance: "  "},
		},
		{
			name: "stale generated sheet without appearance is dropped",
			aki:  domain.Character{RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "charsheet/old"}}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newPipeline(t, t.TempDir())
			if err := p.Store.Put(ctx, "user/aki.png", []byte("aki"), "image/png"); err != nil {
				t.Fatal(err)
			}
			res, err := p.RunChapter(ctx, withBible(tc.aki), 1)
			if err != nil {
				t.Fatal(err)
			}
			aki, _ := res.Project.Bible.Character("char-1")
			if len(aki.RefImages) != len(tc.wantRefs) || (len(tc.wantRefs) > 0 && aki.RefImages[0] != tc.wantRefs[0]) {
				t.Errorf("Аки refs = %+v, want %+v", aki.RefImages, tc.wantRefs)
			}
			ren, _ := res.Project.Bible.Character("char-2")
			if len(ren.RefImages) != 1 || !strings.HasPrefix(ren.RefImages[0].Key, "charsheet/") {
				t.Fatalf("Рен must still get a sheet, refs = %+v", ren.RefImages)
			}
			if got := entries(res.Ledger, "charsheet"); len(got) != 1 || got[0].Key != ren.RefImages[0].Key {
				t.Errorf("want only Рен's sheet in the ledger, got %+v", got)
			}
		})
	}
}

// A character seen only in motion-comic shots has no keyframe to keep
// consistent, so no sheet is bought for it.
func TestNoSheetForCharacterWithoutKeyframes(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = motionComicWriter{}
	ctx := context.Background()
	if err := p.Store.Put(ctx, "panel/1", []byte("panel"), "image/png"); err != nil {
		t.Fatal(err)
	}
	res, err := p.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := entries(res.Ledger, "charsheet"); len(got) != 0 {
		t.Fatalf("want no sheets, got %+v", got)
	}
}

type motionComicWriter struct{ fake.Screenwriter }

func (motionComicWriter) Name() string { return "motion-comic-writer" }

func (motionComicWriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	return []domain.Scene{{ID: "sc", ChapterID: req.Chapter.ID, Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", DurationSec: 3, Tier: domain.TierMotionComic, Status: domain.ShotPlanned,
		Characters: []string{"char-1"}, Assets: []domain.AssetRef{{Kind: domain.AssetPanel, Key: "panel/1"}},
	}}}}, ports.LLMCall{Provider: "motion-comic-writer"}, nil
}

// Sheets come after the length check: a chapter that voices past its
// target stops before it pays for any sheet (ADR-0009, ADR-0014).
func TestNoSheetsForChapterOverTarget(t *testing.T) {
	tests := []struct {
		name       string
		target     float64
		wantOver   bool
		wantSheets int
	}{
		{"fits the target", 60, false, 1},
		{"over the target", 8, true, 0}, // 4.5s + 7.1s = 11.6s > 8.8s
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := meteredPipeline(t, t.TempDir(), 10)
			p.Writer = shotsWriter{shots: []domain.Shot{
				{ID: "a", DurationSec: 4, Tier: domain.TierStillMotion, Characters: []string{"char-1"}, Dialogue: narrated(lineFourSec)},
				{ID: "b", DurationSec: 4, Tier: domain.TierStillMotion, Characters: []string{"char-1"}, Dialogue: narrated(lineShort, lineFourSec)},
			}}
			p.TargetSec = tc.target
			res, err := p.RunChapter(context.Background(), project(), 1)
			if got := errors.Is(err, domain.ErrOverTarget); got != tc.wantOver || (!tc.wantOver && err != nil) {
				t.Fatalf("ErrOverTarget: want %v, got %v", tc.wantOver, err)
			}
			if got := entries(res.Ledger, "charsheet"); len(got) != tc.wantSheets {
				t.Errorf("sheets in ledger: %d, want %d", len(got), tc.wantSheets)
			}
		})
	}
}

// probeImages is the fake image generator under another name, recording
// every request.
type probeImages struct {
	fake.Images
	name      string
	keyframes *[]ports.KeyframeRequest
	sheets    *[]ports.CharacterSheetRequest
}

func (p probeImages) Name() string {
	if p.name != "" {
		return p.name
	}
	return p.Images.Name()
}

func (p probeImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	*p.keyframes = append(*p.keyframes, req)
	return p.Images.Keyframe(ctx, req)
}

func (p probeImages) CharacterSheet(ctx context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	*p.sheets = append(*p.sheets, req)
	return p.Images.CharacterSheet(ctx, req)
}

// Everything that changes a picture is in its cache key: a second run on
// the same store with another frame format, image provider or style draws
// anew instead of serving the old picture. Shot sc1-sh1 has no characters,
// so its keyframe changes only through the key ingredient under test, not
// through a redrawn sheet.
func TestImageCacheKeys(t *testing.T) {
	tests := []struct {
		name        string
		change      func(p *app.Pipeline, proj *domain.Project, img *probeImages)
		sheetsDrawn bool
		check       func(t *testing.T, keyframes []ports.KeyframeRequest, sheets []ports.CharacterSheetRequest)
	}{
		{
			name:   "frame format",
			change: func(_ *app.Pipeline, proj *domain.Project, _ *probeImages) { proj.Aspect = domain.AspectHorizontal },
			check: func(t *testing.T, keyframes []ports.KeyframeRequest, _ []ports.CharacterSheetRequest) {
				for _, req := range keyframes {
					if req.Aspect != domain.AspectHorizontal {
						t.Errorf("shot %s requested %q, want the project's 16:9", req.Shot.ID, req.Aspect)
					}
				}
			},
		},
		{
			name:        "image provider",
			change:      func(_ *app.Pipeline, _ *domain.Project, img *probeImages) { img.name = "other-image/v2" },
			sheetsDrawn: true,
		},
		{
			name:        "style",
			change:      func(p *app.Pipeline, _ *domain.Project, _ *probeImages) { p.Style = "watercolor shoujo" },
			sheetsDrawn: true,
			check: func(t *testing.T, _ []ports.KeyframeRequest, sheets []ports.CharacterSheetRequest) {
				for _, req := range sheets {
					if req.Style != "watercolor shoujo" {
						t.Errorf("sheet requested in style %q, want the new one", req.Style)
					}
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ctx := context.Background()
			var keyframes []ports.KeyframeRequest
			var sheets []ports.CharacterSheetRequest
			img := probeImages{keyframes: &keyframes, sheets: &sheets}
			first := newPipeline(t, root)
			first.Images = img
			if _, err := first.RunChapter(ctx, project(), 1); err != nil {
				t.Fatal(err)
			}

			keyframes, sheets = nil, nil
			second := newPipeline(t, root)
			proj := project()
			tc.change(second, &proj, &img)
			second.Images = img
			res, err := second.RunChapter(ctx, proj, 1)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries(res.Ledger, "keyframe") {
				if e.Cached {
					t.Errorf("keyframe %s served from cache after the %s changed", e.ShotID, tc.name)
				}
			}
			for _, e := range entries(res.Ledger, "charsheet") {
				if e.Cached == tc.sheetsDrawn {
					t.Errorf("sheet %s: cached=%v after the %s changed, want %v", e.Key, e.Cached, tc.name, !tc.sheetsDrawn)
				}
			}
			if len(keyframes) != 5 {
				t.Fatalf("want all 5 keyframes drawn again, got %d", len(keyframes))
			}
			if tc.check != nil {
				tc.check(t, keyframes, sheets)
			}
		})
	}
}

// twoChapters is the demo project with a second chapter of our own text.
func twoChapters(bible domain.StoryBible) domain.Project {
	proj := project()
	proj.Chapters = append(proj.Chapters, domain.Chapter{
		ID: "demo-ch002", Index: 2,
		Text: "Вечером Рен ждал у ворот.\nАки пришла вовремя, и Рен улыбнулся.",
	})
	proj.Bible = bible
	return proj
}

// Reference images are pictures, not story. A restyle that redraws every
// sheet must leave the LLM steps of the next chapter in the cache: with a
// real LLM a miss is a paid call and a new shot list, and after it new
// speech, keyframes and clips.
func TestRedrawnSheetsKeepNextChapterLLMCached(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	run := func(style string, index int, bible domain.StoryBible) app.Result {
		t.Helper()
		p := newPipeline(t, root)
		p.Style = style
		res, err := p.RunChapter(ctx, twoChapters(bible), index)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := run("modern seinen anime", 1, domain.StoryBible{})
	run("modern seinen anime", 2, first.Project.Bible)

	restyled := run("watercolor shoujo", 1, first.Project.Bible)
	if reflect.DeepEqual(restyled.Project.Bible, first.Project.Bible) {
		t.Fatal("a new style must redraw the sheets")
	}
	if !reflect.DeepEqual(restyled.Project.Bible.WithoutRefImages(), first.Project.Bible.WithoutRefImages()) {
		t.Fatal("the restyled bible must differ in reference images only")
	}

	forgetSaved(t, root) // chapter 2 is planned again instead of continued
	res := run("watercolor shoujo", 2, restyled.Project.Bible)
	for _, step := range []string{app.StepBible, app.StepScenes} {
		got := entries(res.Ledger, step)
		if len(got) == 0 {
			t.Fatalf("no %s step in the ledger", step)
		}
		for _, e := range got {
			if !e.Cached {
				t.Errorf("%s of chapter 2 was not served from the cache after a restyle", step)
			}
		}
	}
	for i, c := range res.Project.Bible.Characters {
		if want := restyled.Project.Bible.Characters[i].RefImages; !reflect.DeepEqual(c.RefImages, want) {
			t.Errorf("%s: refs %+v, want the restyled sheets %+v", c.ID, c.RefImages, want)
		}
	}
}

// refusingImages declines one kind of picture under its content policy, as
// a cloud image provider would, and counts the keyframes it was asked for.
type refusingImages struct {
	fake.Images
	sheet, keyframe bool
	keyframes       *int
}

func (r refusingImages) CharacterSheet(ctx context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	if r.sheet {
		return ports.Generated{}, fmt.Errorf("fake-image/v2: sheet: %w", ports.ErrContentPolicy)
	}
	return r.Images.CharacterSheet(ctx, req)
}

func (r refusingImages) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	*r.keyframes++
	if r.keyframe {
		return ports.Generated{}, fmt.Errorf("fake-image/v2: keyframe: %w", ports.ErrContentPolicy)
	}
	return r.Images.Keyframe(ctx, req)
}

// A content refusal from an image step reaches the caller as
// ports.ErrContentPolicy, unbilled and without later steps: retrying the
// same input will not help (ADR-0008, ADR-0014).
func TestImageContentPolicyRefusal(t *testing.T) {
	tests := []struct {
		name          string
		sheet, frame  bool
		wantKeyframes int
		wantMessage   string
	}{
		{"character sheet", true, false, 0, "character sheet for char-1"},
		{"keyframe", false, true, 1, "render shot demo-ch001-sc1-sh1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keyframes := 0
			p := newPipeline(t, t.TempDir())
			p.Images = refusingImages{sheet: tc.sheet, keyframe: tc.frame, keyframes: &keyframes}
			res, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, ports.ErrContentPolicy) || !strings.Contains(err.Error(), tc.wantMessage) {
				t.Fatalf("want ErrContentPolicy naming %q, got %v", tc.wantMessage, err)
			}
			if keyframes != tc.wantKeyframes {
				t.Errorf("keyframe calls = %d, want %d", keyframes, tc.wantKeyframes)
			}
			if paid := stepSpend(res.Ledger, "charsheet"); tc.sheet && paid != 0 {
				t.Errorf("a refused sheet was billed $%.4f", paid)
			}
			if got := keyframeSpend(res.Ledger); got != 0 {
				t.Errorf("a refused keyframe was billed $%.4f", got)
			}
		})
	}
}
