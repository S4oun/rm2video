package app_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Shots of the fake chapter used below: one with a voiced line, one T2.
const (
	voicedShot = "demo-ch001-sc1-sh3"
	clipShot   = "demo-ch001-sc1-sh4"
)

// rendered runs the fake chapter once and returns its scenes as saved.
func rendered(t *testing.T, root string) []domain.Scene {
	t.Helper()
	p := newPipeline(t, root)
	if _, err := p.RunChapter(context.Background(), project(), 1); err != nil {
		t.Fatal(err)
	}
	return savedScenes(t, p)
}

func savedScenes(t *testing.T, p *app.Pipeline) []domain.Scene {
	t.Helper()
	_, scenes, err := p.LoadChapter(context.Background(), "demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	return scenes
}

// noLLM is a metered pipeline without LLM steps: reaching one panics.
func noLLM(t *testing.T, root string, maxUSD float64) (*app.Pipeline, *meter) {
	t.Helper()
	p, m := meteredPipeline(t, root, maxUSD)
	p.Analyzer, p.Writer = nil, nil
	return p, m
}

func shotByID(t *testing.T, scenes []domain.Scene, id string) domain.Shot {
	t.Helper()
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			if s.ID == id {
				return s
			}
		}
	}
	t.Fatalf("no shot %s", id)
	return domain.Shot{}
}

func reject(t *testing.T, root string, ids ...string) {
	t.Helper()
	if err := newPipeline(t, root).RejectShots(context.Background(), "demo", 1, ids...); err != nil {
		t.Fatal(err)
	}
}

func TestRegenerateRejectedRedoesOnlyRejectedShots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	before := rendered(t, root)
	reject(t, root, voicedShot, clipShot)

	p, m := noLLM(t, root, 10)
	// Other settings than the chapter was made with must not touch the rest.
	p.Style = "watercolor"
	rec := &recordingAssembler{}
	p.Assembler = rec
	res, retaken, err := p.RegenerateRejected(context.Background(), "demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{voicedShot, clipShot}; !slices.Equal(retaken, want) {
		t.Errorf("retaken %v, want %v", retaken, want)
	}
	after := savedScenes(t, p)
	for _, sc := range before {
		for _, old := range sc.Shots {
			got := shotByID(t, after, old.ID)
			if !slices.Contains(retaken, old.ID) {
				if !reflect.DeepEqual(got, old) {
					t.Errorf("shot %s changed:\n%+v\n%+v", old.ID, old, got)
				}
				continue
			}
			if got.Take != old.Take+1 || got.Status != old.Status {
				t.Errorf("shot %s: take %d %s, want take %d %s", old.ID, got.Take, got.Status, old.Take+1, old.Status)
			}
			if len(got.Assets) != len(old.Assets) {
				t.Errorf("shot %s has assets %+v, had %+v", old.ID, got.Assets, old.Assets)
			}
			for _, a := range got.Assets {
				if slices.Contains(old.Assets, a) {
					t.Errorf("shot %s: %s of the new take is the old one", old.ID, a.Kind)
				}
			}
		}
	}
	for _, e := range res.Ledger.Entries {
		if e.ShotID != "" && !slices.Contains(retaken, e.ShotID) {
			t.Errorf("shot %s went through step %s", e.ShotID, e.Step)
		}
	}
	// 1 line, 2 keyframes, 1 clip and the sheets of the new style.
	if sheets := len(entries(res.Ledger, app.StepCharacterSheet)); m.calls != 4+sheets {
		t.Errorf("%d provider calls, want 4 and %d sheets", m.calls, sheets)
	}
	if rec.calls != 1 || res.VideoKey == "" || len(rec.req.Shots) != 5 {
		t.Errorf("the whole chapter must be cut again: %d calls, %d shots", rec.calls, len(rec.req.Shots))
	}
	recs := records(t, p)
	if len(recs) != 2 || recs[1].Outcome != ports.RunSucceeded || recs[1].ID != res.RunID ||
		recs[1].SpentUSD != res.Ledger.Total() || recs[1].SpentUSD <= 0 {
		t.Errorf("want the regeneration on record as a paid run, got %+v", recs)
	}

	// Nothing is rejected any more: a second call is free and leaves no run.
	_, retaken, err = p.RegenerateRejected(context.Background(), "demo", 1)
	if err != nil || len(retaken) != 0 || len(records(t, p)) != 2 {
		t.Errorf("second call: retaken %v, err %v, %d runs", retaken, err, len(records(t, p)))
	}
}

// A regeneration stopped by the budget saves nothing, so the shot stays
// rejected; the next one makes the same take and pays only for the rest.
func TestRegenerateRejectedResumesAfterBudgetStop(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rendered(t, root)
	reject(t, root, clipShot)
	marked := savedScenes(t, newPipeline(t, root))

	p, _ := noLLM(t, root, fake.KeyframeUSD+0.01)
	res, _, err := p.RegenerateRejected(context.Background(), "demo", 1)
	if !errors.Is(err, app.ErrBudgetExceeded) {
		t.Fatalf("want ErrBudgetExceeded, got %v", err)
	}
	if got := res.Ledger.Total(); math.Abs(got-fake.KeyframeUSD) > 1e-9 {
		t.Errorf("spent $%v before the stop, want one keyframe", got)
	}
	if !reflect.DeepEqual(savedScenes(t, p), marked) {
		t.Error("a stopped regeneration changed the saved scenes")
	}

	p, m := noLLM(t, root, 10)
	if _, _, err := p.RegenerateRejected(context.Background(), "demo", 1); err != nil {
		t.Fatal(err)
	}
	if m.calls != 1 {
		t.Errorf("%d provider calls, want only the clip", m.calls)
	}
	s := shotByID(t, savedScenes(t, p), clipShot)
	if want := fake.KeyframeUSD + fake.VideoUSDPerSec*s.DurationSec; s.Take != 1 || math.Abs(s.CostUSD-want) > 1e-9 {
		t.Errorf("take %d costs $%v, want take 1 at $%v", s.Take, s.CostUSD, want)
	}
}

func TestRegenerateRejectedChecksBeforeSpending(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		edit func(p *app.Pipeline, proj *domain.Project)
		want error
	}{
		{"no rights", func(_ *app.Pipeline, proj *domain.Project) { proj.Rights = "" }, domain.ErrRightsRequired},
		{"no budget", func(p *app.Pipeline, _ *domain.Project) { p.MaxUSD = 0 }, app.ErrNoBudget},
		{"bad target", func(p *app.Pipeline, _ *domain.Project) { p.TargetSec = -1 }, app.ErrInvalidTarget},
		{"bible without the characters", func(_ *app.Pipeline, proj *domain.Project) { proj.Bible.Characters = nil }, domain.ErrInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			ctx := context.Background()
			rendered(t, root)
			reject(t, root, voicedShot)
			p, m := noLLM(t, root, 10)
			proj, err := p.Repo.LoadProject(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(p, &proj)
			if err := p.Repo.SaveProject(ctx, proj); err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.RegenerateRejected(ctx, "demo", 1); !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
			if m.calls != 0 || len(records(t, p)) != 1 {
				t.Errorf("%d provider calls, %d runs; want none and only the first run", m.calls, len(records(t, p)))
			}
		})
	}
}

func TestRejectShots(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		project string
		ids     []string
		want    error
	}{
		{"several", "demo", []string{voicedShot, clipShot}, nil},
		{"unknown shot after a known one", "demo", []string{voicedShot, "nope"}, app.ErrShotNotFound},
		{"twice", "demo", []string{voicedShot, voicedShot}, domain.ErrInvalid},
		{"unknown project", "other", []string{voicedShot}, ports.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			before := rendered(t, root)
			p := newPipeline(t, root)
			err := p.RejectShots(context.Background(), tc.project, 1, tc.ids...)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			after := savedScenes(t, p)
			if tc.want != nil {
				if !reflect.DeepEqual(after, before) {
					t.Error("a refused review changed the saved scenes")
				}
				return
			}
			for _, id := range tc.ids {
				if s := shotByID(t, after, id); s.Status != domain.ShotRejected || s.Take != 0 || len(s.Assets) == 0 {
					t.Errorf("shot %s: want it rejected with its take and assets kept, got %+v", id, s)
				}
			}
		})
	}
}

// A plain run continues the saved chapter: no LLM step, nothing paid, review
// marks and takes as they were.
func TestRunChapterContinuesSavedScenes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := context.Background()
	rendered(t, root)
	reject(t, root, clipShot)
	p, _ := noLLM(t, root, 10)
	if _, _, err := p.RegenerateRejected(ctx, "demo", 1); err != nil {
		t.Fatal(err)
	}
	reject(t, root, voicedShot)
	want := savedScenes(t, p)

	p, m := noLLM(t, root, 10)
	res, err := p.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if m.calls != 0 || res.Ledger.Total() != 0 || res.VideoKey == "" {
		t.Errorf("%d provider calls, $%v spent, video %q", m.calls, res.Ledger.Total(), res.VideoKey)
	}
	if got := savedScenes(t, p); !reflect.DeepEqual(got, want) {
		t.Errorf("the run changed the saved scenes:\n%+v\n%+v", want, got)
	}
}

// Changed settings redo unreviewed shots only: a reviewed one is left to the
// reviewer's decision.
func TestRunChapterLeavesReviewedShots(t *testing.T) {
	t.Parallel()
	for _, status := range []domain.ShotStatus{domain.ShotApproved, domain.ShotRejected} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			ctx := context.Background()
			scenes := rendered(t, root)
			if err := scenes[0].Shots[2].Transition(status); err != nil {
				t.Fatal(err)
			}
			p, _ := noLLM(t, root, 10)
			if err := p.Repo.SaveScenes(ctx, "demo", 1, scenes); err != nil {
				t.Fatal(err)
			}
			p.Style = "watercolor"
			res, err := p.RunChapter(ctx, project(), 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := shotByID(t, savedScenes(t, p), voicedShot); !reflect.DeepEqual(got, scenes[0].Shots[2]) {
				t.Errorf("reviewed shot changed: %+v", got)
			}
			if got := len(entries(res.Ledger, app.StepKeyframe)); got != 4 {
				t.Errorf("%d keyframes redrawn, want the 4 unreviewed", got)
			}
		})
	}
}

// Saved state that cannot be used stops the run before any provider and
// stays on disk as it is.
func TestRunChapterRefusesUnusableSavedState(t *testing.T) {
	t.Parallel()
	const scenes, projectFile = "chapter-001.scenes.json", "project.json"
	tests := []struct {
		name string
		file string // replaced by body; removed if body is empty
		body string
		edit func(*domain.Project)
	}{
		{name: "truncated scenes", file: scenes, body: `[{"id": "demo-ch001-sc1", "sho`},
		{name: "empty scenes file", file: scenes, body: " "},
		{name: "null scenes", file: scenes, body: "null"},
		{name: "unknown status", file: scenes, body: `[{"id":"sc","shots":[{"id":"sh","scene_id":"sc","duration_sec":3,"tier":"T1","status":"done"}]}]`},
		{name: "unknown character", file: scenes, body: `[{"id":"sc","shots":[{"id":"sh","scene_id":"sc","duration_sec":3,"tier":"T1","status":"planned","characters":["x"]}]}]`},
		{name: "damaged project", file: projectFile, body: "{"},
		{name: "scenes without a project", file: projectFile},
		{name: "another text", edit: func(p *domain.Project) { p.Chapters[0].Text += "\nНовая строка." }},
		{name: "another mode", edit: func(p *domain.Project) { p.Mode = domain.ModeRecap }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			rendered(t, root)
			dir := filepath.Join(root, "projects", "demo")
			if tc.file != "" {
				path := filepath.Join(dir, tc.file)
				err := os.Remove(path)
				if err == nil && tc.body != "" {
					err = os.WriteFile(path, []byte(tc.body), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(filepath.Join(dir, scenes))
			if err != nil {
				t.Fatal(err)
			}
			proj := project()
			if tc.edit != nil {
				tc.edit(&proj)
			}
			p, m := noLLM(t, root, 10)
			if _, err := p.RunChapter(context.Background(), proj, 1); err == nil {
				t.Fatal("want an error")
			}
			after, err := os.ReadFile(filepath.Join(dir, scenes))
			if err != nil || string(after) != string(before) {
				t.Errorf("the saved scenes were rewritten: %q, %v", after, err)
			}
			if m.calls != 0 || len(records(t, p)) != 1 {
				t.Errorf("%d provider calls, %d runs; want none and only the first run", m.calls, len(records(t, p)))
			}
		})
	}
}

// The next chapter extends the saved bible, so character ids mean the same in
// every saved chapter, and running it does not disturb the first one.
func TestNextChapterExtendsSavedBible(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ctx := context.Background()
	run := func(index int, firstText string) (app.Result, error) {
		proj := twoChapters(domain.StoryBible{})
		proj.Chapters[1].Text = "Вечером Юки ждала Рен.\nРядом с Юки стояла Аки, и Рен улыбнулся."
		if firstText != "" {
			proj.Chapters[0].Text = firstText
		}
		return newPipeline(t, root).RunChapter(ctx, proj, index)
	}
	first, err := run(1, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := run(2, "Другой текст первой главы.")
	if err != nil {
		t.Fatal(err)
	}
	if second.Project.Bible.Version != 2 {
		t.Errorf("bible version %d, want 2", second.Project.Bible.Version)
	}
	for _, c := range first.Project.Bible.Characters {
		if got, ok := second.Project.Bible.Character(c.ID); !ok || got.Name != c.Name {
			t.Errorf("%s was %s, now %+v", c.ID, c.Name, got)
		}
	}

	again, err := run(1, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Ledger.Total(); got != 0 {
		t.Errorf("rerun of chapter 1 spent $%v", got)
	}
	// Chapter 2 ran with another text of chapter 1, whose scenes are still of
	// the old one: that must not pass unnoticed.
	if _, err := run(1, "Другой текст первой главы."); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("changed chapter 1: want ErrInvalid, got %v", err)
	}
}

// Chapter 1 is run again from a file that no longer has the saved chapter 2.
// Chapter 2 must stay in the project: its scenes are still on disk.
func TestRunKeepsSavedChaptersMissingFromInput(t *testing.T) {
	t.Parallel()
	const secondShot = "demo-ch002-sc1-sh1"
	tests := []struct {
		name  string
		check func(t *testing.T, root string)
	}{
		{"chapter 2 can still be regenerated", func(t *testing.T, root string) {
			ctx := context.Background()
			if err := newPipeline(t, root).RejectShots(ctx, "demo", 2, secondShot); err != nil {
				t.Fatal(err)
			}
			_, retaken, err := newPipeline(t, root).RegenerateRejected(ctx, "demo", 2)
			if err != nil || !slices.Equal(retaken, []string{secondShot}) {
				t.Errorf("retaken %v, err %v; want %s", retaken, err, secondShot)
			}
		}},
		{"changed chapter 2 is refused", func(t *testing.T, root string) {
			ctx := context.Background()
			proj := twoChapters(domain.StoryBible{})
			proj.Chapters[1].Text = "Другой текст второй главы."
			if _, err := newPipeline(t, root).RunChapter(ctx, proj, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := newPipeline(t, root).RunChapter(ctx, proj, 2); !errors.Is(err, domain.ErrInvalid) {
				t.Errorf("want ErrInvalid, got %v", err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, index := range []int{1, 2} {
				if _, err := newPipeline(t, root).RunChapter(context.Background(), twoChapters(domain.StoryBible{}), index); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := newPipeline(t, root).RunChapter(context.Background(), project(), 1); err != nil {
				t.Fatal(err)
			}
			tc.check(t, root)
		})
	}
}

// Planning a chapter anew: with only the scenes file deleted the saved Story
// Bible is still extended, so a character gone from the text stays in it.
// Deleting project.json as well starts from an empty one.
func TestReplanAfterDeletingSavedFiles(t *testing.T) {
	t.Parallel()
	const scenes, projectFile = "chapter-001.scenes.json", "project.json"
	tests := []struct {
		name        string
		remove      []string
		wantVersion int
		wantNames   []string
	}{
		{"scenes only", []string{scenes}, 2, []string{"Аки", "Рен", "Юки"}},
		{"scenes and project", []string{scenes, projectFile}, 1, []string{"Юки"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			rendered(t, root)
			for _, f := range tc.remove {
				if err := os.Remove(filepath.Join(root, "projects", "demo", f)); err != nil {
					t.Fatal(err)
				}
			}
			proj := project()
			proj.Chapters[0].Text = "Вечером пришла Юки.\nУ ворот Юки остановилась."
			res, err := newPipeline(t, root).RunChapter(context.Background(), proj, 1)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, c := range res.Project.Bible.Characters {
				names = append(names, c.Name)
			}
			slices.Sort(names)
			if res.Project.Bible.Version != tc.wantVersion || !slices.Equal(names, tc.wantNames) {
				t.Errorf("bible version %d with %v, want %d with %v", res.Project.Bible.Version, names, tc.wantVersion, tc.wantNames)
			}
		})
	}
}
