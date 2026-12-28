package domain

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func arcBible(arcs ...string) CharacterBible {
	names := []string{"Аки", "Рен", "Юна"}
	var b CharacterBible
	for i, arc := range arcs {
		b.Characters = append(b.Characters, MangaCharacter{ID: names[i], Name: names[i], ArcState: arc})
	}
	return b
}

func chapterOf(project string, index int) CanonChapter {
	return CanonChapter{ProjectID: project, ChapterIndex: index, ChapterSHA256: "text", Storyboarder: "llm"}
}

// extend runs one undisturbed chapter.
func extend(t *testing.T, log CanonLog, ch CanonChapter, canon, made CharacterBible) (CharacterBible, CanonLog) {
	t.Helper()
	ch, err := log.Resume(ch, canon)
	if err != nil {
		t.Fatal(err)
	}
	canon, log, err = log.Extend(ch, canon, canon, made)
	if err != nil {
		t.Fatal(err)
	}
	return canon, log
}

func TestCanonLogKeepsTheOrderOfTheStory(t *testing.T) {
	tests := []struct {
		name     string
		chapters []CanonChapter
		want     string // ArcState at the end; each chapter sets its number
	}{
		{"in order", []CanonChapter{chapterOf("a", 1), chapterOf("a", 2)}, "2"},
		{"the first again", []CanonChapter{chapterOf("a", 1), chapterOf("a", 2), chapterOf("a", 1)}, "2"},
		{"the last again", []CanonChapter{chapterOf("a", 1), chapterOf("a", 2), chapterOf("a", 2)}, "3"},
		{"drawn out of order", []CanonChapter{chapterOf("a", 2), chapterOf("a", 1)}, "1"},
		{"on after a rerun", []CanonChapter{chapterOf("a", 1), chapterOf("a", 2), chapterOf("a", 1), chapterOf("a", 3)}, "4"},
		{"a file per chapter", []CanonChapter{chapterOf("one", 1), chapterOf("two", 1), chapterOf("one", 1)}, "2"},
		{"a file per chapter, the last again", []CanonChapter{chapterOf("one", 1), chapterOf("two", 1), chapterOf("two", 1)}, "3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				canon CharacterBible
				log   CanonLog
			)
			for i, ch := range tc.chapters {
				canon, log = extend(t, log, ch, canon, arcBible(string(rune('1'+i))))
			}
			if got := canon.Characters[0].ArcState; got != tc.want {
				t.Errorf("arc state of chapter %s, want %s", got, tc.want)
			}
		})
	}
}

func TestCanonLogResume(t *testing.T) {
	one, two := chapterOf("a", 1), chapterOf("a", 2)
	first, log := extend(t, CanonLog{}, one, CharacterBible{}, arcBible("1"))
	canon, log := extend(t, log, two, first, arcBible("2", "2"))
	edited := CharacterBible{Characters: slices.Clone(canon.Characters)}
	edited.Characters[0].FixedTraits.Hair = "white"
	otherModel := one
	otherModel.Storyboarder = "new"
	tests := []struct {
		name  string
		ch    CanonChapter
		canon CharacterBible
		want  *CharacterBible
	}{
		{"first", one, canon, &CharacterBible{}},
		{"second", two, canon, &first},
		{"never drawn", chapterOf("a", 3), canon, nil},
		{"another project", chapterOf("b", 1), canon, nil},
		{"another storyboarder", otherModel, canon, nil},
		{"the author changed the canon", one, edited, nil},
	}
	for _, tc := range tests {
		ch, err := log.Resume(tc.ch, tc.canon)
		got := ch.Start
		if err != nil || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: got %+v, %v", tc.name, got, err)
			continue
		}
		if got != nil {
			g, _ := got.Fingerprint()
			if w, _ := tc.want.Fingerprint(); g != w {
				t.Errorf("%s: got %+v", tc.name, got)
			}
		}
	}

	// After a chapter was drawn from the changed canon, earlier starts are
	// still out of date, and its own is good.
	canon, log = extend(t, log, two, edited, arcBible("2", "2"))
	if got, _ := log.Resume(one, canon); got.Start != nil {
		t.Error("chapter 1 would ignore the change")
	}
	if got, _ := log.Resume(two, canon); got.Start == nil || got.Start.Characters[0].FixedTraits.Hair != "white" {
		t.Errorf("chapter 2 starts from %+v", got)
	}
}

func TestCanonLogKeepsWhatChangedDuringTheRun(t *testing.T) {
	canon, log := extend(t, CanonLog{}, chapterOf("a", 1), CharacterBible{}, arcBible("1", "1"))

	// The author changes a trait and one arc state.
	byHand := CharacterBible{Characters: slices.Clone(canon.Characters)}
	byHand.Characters[0].FixedTraits.Hair, byHand.Characters[0].ArcState = "white", "by hand"
	got, after, err := log.Extend(chapterOf("a", 2), canon, byHand, arcBible("2", "2", "2"))
	if err != nil {
		t.Fatal(err)
	}
	if aki := got.Characters[0]; len(got.Characters) != 3 || aki.FixedTraits.Hair != "white" || aki.ArcState != "by hand" || got.Characters[1].ArcState != "2" {
		t.Errorf("canon %+v", got)
	}
	for i := 1; i <= 2; i++ {
		if ch, _ := after.Resume(chapterOf("a", i), got); ch.Start != nil {
			t.Errorf("chapter %d would ignore the change", i)
		}
	}

	// Chapter 3 finishes while chapter 2 is drawn, and the other way round.
	third, afterThird, err := log.Extend(chapterOf("a", 3), canon, canon, arcBible("3", "3", "3"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err = afterThird.Extend(chapterOf("a", 2), canon, third, arcBible("2", "2")); err != nil || got.Characters[0].ArcState != "3" || len(got.Characters) != 3 {
		t.Errorf("%+v, %v", got, err)
	}
	second, afterSecond, err := log.Extend(chapterOf("a", 2), canon, canon, arcBible("2", "2"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err = afterSecond.Extend(chapterOf("a", 3), canon, second, arcBible("3", "3")); err != nil || got.Characters[0].ArcState != "3" {
		t.Errorf("%+v, %v", got, err)
	}
}

// A state is true in its chapter only: a later chapter without one ends it,
// an earlier one or the author's own change does not.
func TestCanonLogEndsAnArcState(t *testing.T) {
	one, two := chapterOf("a", 1), chapterOf("a", 2)
	canon, log := extend(t, CanonLog{}, one, CharacterBible{}, arcBible("bandaged arm"))
	healed, healedLog := extend(t, log, two, canon, arcBible(""))
	if got := healed.Characters[0].ArcState; got != "" {
		t.Errorf("after chapter 2 the state is %q", got)
	}
	if again, _ := extend(t, healedLog, one, healed, arcBible("bandaged arm")); again.Characters[0].ArcState != "" {
		t.Error("a rerun of chapter 1 brought the state back")
	}
	cloak, cloakLog := extend(t, log, two, canon, arcBible("cloak"))
	if got, _ := extend(t, cloakLog, one, cloak, arcBible("")); got.Characters[0].ArcState != "cloak" {
		t.Errorf("a rerun of chapter 1 made the state %q", got.Characters[0].ArcState)
	}
	byHand := arcBible("by hand")
	got, _, err := log.Extend(two, canon, byHand, arcBible(""))
	if err != nil || got.Characters[0].ArcState != "by hand" {
		t.Errorf("the change during the run became %q, %v", got.Characters[0].ArcState, err)
	}
}

// A corrected chapter starts where it did, with the characters it found
// itself, and learns nothing from later chapters.
func TestCanonLogResumesACorrectedChapter(t *testing.T) {
	one := chapterOf("a", 1)
	canon, log := extend(t, CanonLog{}, one, CharacterBible{}, arcBible("1"))
	canon, log = extend(t, log, chapterOf("a", 2), canon, arcBible("2", "2"))
	one.ChapterSHA256 = "corrected"
	ch, err := log.Resume(one, canon)
	if err != nil || ch.Start == nil {
		t.Fatalf("start %v, %v", ch.Start, err)
	}
	if got := ch.Start.Characters; len(got) != 1 || got[0].ID != "Аки" || got[0].ArcState != "" {
		t.Errorf("starts from %+v", got)
	}
	canon, log, err = log.Extend(ch, canon, canon, arcBible("1"))
	if err != nil || len(canon.Characters) != 2 || canon.Characters[0].ArcState != "2" {
		t.Fatalf("canon %+v, %v", canon, err)
	}
	again, err := log.Resume(one, canon)
	if err != nil || !reflect.DeepEqual(again.Start, ch.Start) {
		t.Errorf("a rerun starts from %+v, %v", again.Start, err)
	}
	edited := CharacterBible{Characters: slices.Clone(canon.Characters)}
	edited.Characters[0].FixedTraits.Hair = "white"
	one.ChapterSHA256 = "corrected twice"
	if ch, _ := log.Resume(one, edited); ch.Start != nil {
		t.Error("the author's change is ignored")
	}
	if ch, _ := log.Forget(one).Resume(one, canon); ch.Start != nil {
		t.Error("the start is not forgotten")
	}
}

func TestCanonLogKeepsOneSetOfReferences(t *testing.T) {
	with := func(keys ...string) CharacterBible {
		b := arcBible("")
		for _, k := range keys {
			b.Characters[0].ReferenceImages = append(b.Characters[0].ReferenceImages, sheetRef(k))
		}
		return b
	}
	tests := []struct {
		name                  string
		loaded, current, made CharacterBible
		want                  string
	}{
		{"the first", CharacterBible{}, CharacterBible{}, with("new"), "new"},
		{"known without references", with(), with(), with("new"), "new"},
		{"another chapter was first", CharacterBible{}, with("a"), with("new"), "a"},
		{"kept", with("a"), with("a"), with("a"), "a"},
		{"not drawn", with("a"), with("a"), with(), "a"},
		{"the old ones are lost", with("a"), with("a"), with("new"), "new"},
		{"a portrait replaces the whole picture", with("illustration/a"), with("illustration/a"), with("refcrop/b"), "refcrop/b"},
		{"lost, but another chapter was first", with("a"), with("b"), with("new"), "b"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sha, err := tc.current.Fingerprint()
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := CanonLog{SHA256: sha}.Extend(chapterOf("a", 1), tc.loaded, tc.current, tc.made)
			if err != nil {
				t.Fatal(err)
			}
			if refs := got.Characters[0].ReferenceImages; len(refs) != 1 || refs[0].Key != tc.want {
				t.Errorf("references %+v, want %s", refs, tc.want)
			}
		})
	}
}

func TestCanonLogRefusesMixedUpCharacters(t *testing.T) {
	cast := func(pairs ...string) CharacterBible {
		var b CharacterBible
		for i := 0; i < len(pairs); i += 2 {
			b.Characters = append(b.Characters, MangaCharacter{ID: pairs[i], Name: pairs[i+1]})
		}
		return b
	}
	tests := []struct {
		name          string
		current, made CharacterBible
		ok            bool
	}{
		{"same person", cast("1", "Аки", "2", "Рен"), cast("1", "Аки", "2", "Рен"), true},
		{"another person", cast("1", "Аки", "2", "Рен"), cast("1", "Аки", "3", "Юна"), true},
		{"one id for two", cast("1", "Аки", "2", "Рен"), cast("1", "Аки", "2", "Юна"), false},
		{"two ids for one", cast("1", "Аки", "2", "Рен"), cast("1", "Аки", "3", "Рен"), false},
		{"namesake known before", cast("1", "Аки"), cast("1", "Аки", "2", "Аки"), true},
	}
	for _, tc := range tests {
		start := cast("1", "Аки")
		_, _, err := CanonLog{}.Extend(chapterOf("a", 1), start, tc.current, tc.made)
		if (err == nil) != tc.ok || err != nil && (!errors.Is(err, ErrInvalid) || !errors.Is(err, ErrMixedCast)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
