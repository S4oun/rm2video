package domain

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func sheetRef(key string) AssetRef { return AssetRef{Kind: AssetRefImage, Key: key} }

func TestMergeChapter(t *testing.T) {
	aki := MangaCharacter{
		ID: "char-1", Name: "Аки", Aliases: []string{"Акико"}, ArcState: "bandaged arm",
		FixedTraits:     FixedTraits{Hair: "long black hair", Tags: []string{"black_hair"}},
		ReferenceImages: []AssetRef{sheetRef("charsheet/a")},
	}
	ren := MangaCharacter{ID: "char-2", Name: "Рен"}
	with := func(c MangaCharacter, edit func(c *MangaCharacter)) MangaCharacter {
		edit(&c)
		return c
	}
	tests := []struct {
		name  string
		canon []MangaCharacter
		next  []MangaCharacter
		want  []MangaCharacter
	}{
		{"the first chapter", nil, []MangaCharacter{ren, aki}, []MangaCharacter{ren, aki}},
		{"nobody is lost", []MangaCharacter{aki, ren}, nil, []MangaCharacter{aki, ren}},
		{"new characters go last, in their order", []MangaCharacter{ren},
			[]MangaCharacter{aki, ren, {ID: "char-9", Name: "Юна"}, {ID: "char-3", Name: "Сора"}},
			[]MangaCharacter{ren, aki, {ID: "char-9", Name: "Юна"}, {ID: "char-3", Name: "Сора"}}},
		{"known traits stay, empty ones are filled", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) {
				c.FixedTraits = FixedTraits{Hair: "pink hair", Eyes: "green eyes", Tags: []string{"pink_hair"}}
			})},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.FixedTraits.Eyes = "green eyes" })}},
		{"empty tags are filled", []MangaCharacter{ren},
			[]MangaCharacter{with(ren, func(c *MangaCharacter) { c.FixedTraits.Tags = []string{"tall"} })},
			[]MangaCharacter{with(ren, func(c *MangaCharacter) { c.FixedTraits.Tags = []string{"tall"} })}},
		{"another sheet does not join the canonical one", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) {
				c.ReferenceImages = []AssetRef{sheetRef("charsheet/b"), sheetRef("charsheet/a")}
			})}, []MangaCharacter{aki}},
		{"the first references are taken", []MangaCharacter{ren},
			[]MangaCharacter{with(ren, func(c *MangaCharacter) { c.ReferenceImages = []AssetRef{sheetRef("charsheet/r")} })},
			[]MangaCharacter{with(ren, func(c *MangaCharacter) { c.ReferenceImages = []AssetRef{sheetRef("charsheet/r")} })}},
		{"references are not lost", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.ReferenceImages = nil })}, []MangaCharacter{aki}},
		{"the state follows the story", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.ArcState = "wears a cloak" })},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.ArcState = "wears a cloak" })}},
		{"an empty state ends the old one", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.ArcState = " " })},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.ArcState = "" })}},
		{"aliases are added once, the name stays", []MangaCharacter{aki},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) {
				c.Name, c.Aliases = "Акира", []string{"Акико", "Аки", "сестра", "сестра", ""}
			})},
			[]MangaCharacter{with(aki, func(c *MangaCharacter) { c.Aliases = []string{"Акико", "Акира", "сестра"} })}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			canon := CharacterBible{Characters: tc.canon}
			before, _ := json.Marshal(canon)
			got, err := canon.MergeChapter(CharacterBible{Characters: tc.next}, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Compared as JSON: that is what is kept.
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(CharacterBible{Characters: tc.want})
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("got  %s\nwant %s", gotJSON, wantJSON)
			}
			if after, _ := json.Marshal(canon); string(after) != string(before) {
				t.Error("the canon itself was changed")
			}
		})
	}
	for _, state := range []string{"", "wears a cloak"} {
		next := with(aki, func(c *MangaCharacter) { c.ArcState = state })
		got, err := CharacterBible{Characters: []MangaCharacter{aki}}.MergeChapter(
			CharacterBible{Characters: []MangaCharacter{next}}, map[string]bool{aki.ID: true})
		if err != nil || got.Characters[0].ArcState != aki.ArcState {
			t.Errorf("a kept state became %q, %v", got.Characters[0].ArcState, err)
		}
	}
	bad := CharacterBible{Characters: []MangaCharacter{ren, ren}}
	if _, err := bad.MergeChapter(CharacterBible{}, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid canon: %v", err)
	}
	if _, err := (CharacterBible{}).MergeChapter(bad, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid chapter: %v", err)
	}
}

func TestParseCharacterBible(t *testing.T) {
	const aki = `{"id":"char-1","name":"Аки","fixed_traits":{"hair":"black"}`
	tests := []struct {
		name, data string
		ok         bool
	}{
		{"empty list", `{"characters":[]}`, true},
		{"full", `{"characters":[` + aki + `,"reference_images":[{"kind":"ref_image","key":"charsheet/a"}]}]}`, true},
		{"byte order mark", "\ufeff" + `{"characters":[]}`, true},
		{"byte order mark twice", "\ufeff\ufeff" + `{"characters":[]}`, false},
		{"empty file", ``, false},
		{"broken", `{"characters":[`, false},
		{"no list", `{}`, false},
		{"unknown field", `{"characters":[],"version":2}`, false},
		{"typo in a trait", `{"characters":[{"id":"char-1","name":"Аки","fixed_traits":{"hairs":"black"}}]}`, false},
		{"something after it", `{"characters":[]} {}`, false},
		{"no name", `{"characters":[{"id":"char-1","fixed_traits":{}}]}`, false},
		{"same id twice", `{"characters":[` + aki + `},` + aki + `}]}`, false},
		{"reference without a key", `{"characters":[` + aki + `,"reference_images":[{"kind":"ref_image"}]}]}`, false},
		{"reference of another kind", `{"characters":[` + aki + `,"reference_images":[{"kind":"clip","key":"a"}]}]}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCharacterBible([]byte(tc.data))
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Errorf("got %v", err)
			}
		})
	}
}

func editable() MangaChapter {
	panel := func(id string, page int) MangaPanel {
		return MangaPanel{PanelID: id, PageNumber: page, LayoutTemplate: LayoutSplash, AspectSlot: SlotHero, ShotType: ShotWS, Action: "a"}
	}
	first, second := panel("a", 1), panel("b", 2)
	second.Balloons = []Balloon{{Type: BalloonNarration, Text: "два", Order: 2}, {Type: BalloonNarration, Text: "раз", Order: 1}}
	second.SFX = []SFX{{Text: "бам"}, {Text: "бум"}}
	page := func(n int, p MangaPanel) MangaPage {
		return MangaPage{PageNumber: n, LayoutTemplate: LayoutSplash, ReadingDir: ReadLTR, Style: StyleBWManga, Panels: []MangaPanel{p}}
	}
	return MangaChapter{ChapterID: "c", Pages: []MangaPage{page(1, first), page(2, second)}}
}

func TestFindPanel(t *testing.T) {
	for ref, want := range map[string]string{"a": "a", "b": "b", "1": "a", "2": "b", "0": "", "3": "", "-1": "", "": "", "x": ""} {
		got, err := editable().FindPanel(ref)
		if got.PanelID != want || (want == "") != errors.Is(err, ErrInvalid) {
			t.Errorf("%q: got %q, %v", ref, got.PanelID, err)
		}
	}
}

func TestEditText(t *testing.T) {
	balloon, sfx := MangaChapter.WithBalloonText, MangaChapter.WithSFXText
	tests := []struct {
		name  string
		edit  func(c MangaChapter, panel string, n int, text string) (MangaChapter, error)
		panel string
		n     int
		text  string
		want  string // error text, empty for success
	}{
		{"balloon by order", balloon, "b", 1, "  новый ", ""},
		{"sound effect", sfx, "b", 2, "новый", ""},
		{"longest", sfx, "b", 2, strings.Repeat("ж", maxEditRunes), ""},
		{"too long", sfx, "b", 2, strings.Repeat("ж", maxEditRunes+1), "501 characters"},
		{"empty", balloon, "b", 1, " \n", "is empty"},
		{"no panel", balloon, "z", 1, "x", "no panel"},
		{"no balloon", balloon, "b", 3, "x", "no balloon 3"},
		{"no sound effect", sfx, "b", 3, "x", "no sound effect 3"},
		{"sound effect zero", sfx, "b", 0, "x", "no sound effect 0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := editable()
			got, err := tc.edit(ch, tc.panel, tc.n, tc.text)
			if !reflect.DeepEqual(ch, editable()) {
				t.Error("the original was changed")
			}
			if tc.want != "" {
				if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("want %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p := got.Pages[1].Panels[0]
			texts := []string{p.Balloons[0].Text, p.Balloons[1].Text, p.SFX[0].Text, p.SFX[1].Text}
			want := []string{"два", "раз", "бам", "бум"}
			want[map[bool]int{true: 1, false: 3}[strings.HasPrefix(tc.name, "balloon")]] = strings.TrimSpace(tc.text)
			if !reflect.DeepEqual(texts, want) {
				t.Errorf("got %q, want %q", texts, want)
			}
		})
	}
}
