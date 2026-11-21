package domain

import (
	"errors"
	"testing"
)

func TestValidateExtends(t *testing.T) {
	prev := bible() // version 1: c1 Аки, c2 Рен, l1 Школа
	next := func(edit func(*StoryBible)) StoryBible {
		b := prev
		b.Version = 2
		b.Characters = append([]Character(nil), prev.Characters...)
		b.Locations = append([]Location(nil), prev.Locations...)
		edit(&b)
		return b
	}
	tests := []struct {
		name string
		b    StoryBible
		ok   bool
	}{
		{"adds a character and an alias", next(func(b *StoryBible) {
			b.Characters[0].Aliases = []string{"Аки-тян"}
			b.Characters = append(b.Characters, Character{ID: "c3", Name: "Юки"})
		}), true},
		{"same version", next(func(b *StoryBible) { b.Version = 1 }), false},
		{"drops a character", next(func(b *StoryBible) { b.Characters = b.Characters[:1] }), false},
		{"reuses an id for someone else", next(func(b *StoryBible) { b.Characters[1].Name = "Юки" }), false},
		{"drops a location", next(func(b *StoryBible) { b.Locations = nil }), false},
		{"duplicate id", next(func(b *StoryBible) { b.Locations[0].ID = "c1" }), false},
	}
	for _, tc := range tests {
		err := tc.b.ValidateExtends(prev)
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s: ok=%v, got %v", tc.name, tc.ok, err)
		}
	}
}

func TestValidatePlan(t *testing.T) {
	shot := func(id, scene string) Shot {
		return Shot{ID: id, SceneID: scene, DurationSec: 3, Tier: TierStillMotion, Status: ShotPlanned}
	}
	tests := []struct {
		name   string
		scenes []Scene
		ok     bool
	}{
		{"valid", []Scene{{ID: "s1", Shots: []Shot{shot("s1-a", "s1")}}, {ID: "s2", Shots: []Shot{shot("s2-a", "s2")}}}, true},
		{"empty", nil, false},
		{"duplicate scene id", []Scene{{ID: "s1", Shots: []Shot{shot("a", "s1")}}, {ID: "s1", Shots: []Shot{shot("b", "s1")}}}, false},
		{"duplicate shot id across scenes", []Scene{{ID: "s1", Shots: []Shot{shot("a", "s1")}}, {ID: "s2", Shots: []Shot{shot("a", "s2")}}}, false},
		{"invalid scene", []Scene{{ID: "s1"}}, false},
	}
	for _, tc := range tests {
		if err := ValidatePlan(tc.scenes, bible()); tc.ok != (err == nil) {
			t.Errorf("%s: ok=%v, got %v", tc.name, tc.ok, err)
		}
	}
}

func TestChapterMustHaveText(t *testing.T) {
	tests := []struct {
		text string
		ok   bool
	}{
		{"", false},
		{" \n\t\u00a0", false}, // only whitespace, a no-break space included
		{"Утро.", true},
		{"\nMorning.\n", true},
	}
	for _, tc := range tests {
		err := Chapter{ID: "ch", Index: 1, Text: tc.text}.Validate()
		if tc.ok != (err == nil) || (err != nil && (!errors.Is(err, ErrEmptyChapter) || !errors.Is(err, ErrInvalid))) {
			t.Errorf("text %q: ok=%v, got %v", tc.text, tc.ok, err)
		}
	}
}
