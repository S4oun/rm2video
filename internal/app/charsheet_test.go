package app_test

import (
	"bytes"
	"context"
	"errors"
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
			if ref.CharacterID != id || !bytes.Equal(ref.Data, []byte("FAKE-SHEET "+appearance[id])) {
				t.Errorf("shot %s reference %d = %s %q, want the sheet of %s", req.Shot.ID, i, ref.CharacterID, ref.Data, id)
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
			if _, err := p.RunChapter(ctx, withBible(tc.first), 1); err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				tc.before(t, p)
			}
			res, err := newPipeline(t, root).RunChapter(ctx, withBible(tc.second), 1)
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
