package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func mangaCast() CharacterBible {
	return CharacterBible{Characters: []MangaCharacter{
		{ID: "char-1", Name: "Аки", FixedTraits: FixedTraits{Hair: "black hair"}},
		{ID: "char-2", Name: "Рен"},
	}}
}

func speech(n int) []Balloon {
	var out []Balloon
	for i := range n {
		out = append(out, Balloon{Type: BalloonSpeech, SpeakerID: "char-1", Text: "Да.", Order: i + 1})
	}
	return out
}

// cleanChapter has a page of four panels and a splash; it breaks no rule.
func cleanChapter() MangaChapter {
	ch := MangaChapter{ChapterID: "ch", Pages: []MangaPage{
		{PageNumber: 1, LayoutTemplate: LayoutStandard, ReadingDir: ReadLTR, Style: StyleBWManga},
		{PageNumber: 2, LayoutTemplate: LayoutSplash, ReadingDir: ReadLTR, Style: StyleBWManga},
	}}
	add := func(page int, id string, shot ShotType) {
		p := &ch.Pages[page]
		p.Panels = append(p.Panels, MangaPanel{
			PanelID: id, PageNumber: p.PageNumber, LayoutTemplate: p.LayoutTemplate, AspectSlot: SlotSquare, ShotType: shot,
			Characters: []PanelCharacter{{ID: "char-1", Slot: PanelLeft}}, Action: "Аки opens the door",
			Balloons: speech(1),
		})
	}
	add(0, "a", ShotWS)
	add(0, "b", ShotMS)
	add(0, "c", ShotCU)
	add(0, "d", ShotCU)
	add(1, "e", ShotECU)
	return ch
}

// addPages appends clean pages of the given templates.
func addPages(ch *MangaChapter, templates ...LayoutTemplate) {
	shots := []ShotType{ShotWS, ShotOTS, ShotMS, ShotDutch}
	for _, template := range templates {
		page := MangaPage{PageNumber: len(ch.Pages) + 1, LayoutTemplate: template, ReadingDir: ReadLTR, Style: StyleBWManga}
		n, _, _ := template.panelRange()
		for range n {
			at := len(ch.Panels()) + len(page.Panels)
			page.Panels = append(page.Panels, MangaPanel{
				PanelID: fmt.Sprintf("add-%d", at), PageNumber: page.PageNumber, LayoutTemplate: template,
				AspectSlot: SlotSquare, ShotType: shots[at%len(shots)], Action: "Snow falls",
			})
		}
		ch.Pages = append(ch.Pages, page)
	}
}

func TestLintMangaChapter(t *testing.T) {
	panel := func(i int) func(ch *MangaChapter) *MangaPanel {
		return func(ch *MangaChapter) *MangaPanel { return &ch.Pages[0].Panels[i] }
	}
	first, closeUp := panel(0), panel(2)
	extra := func(ch *MangaChapter, page, n int) {
		p := &ch.Pages[page]
		for i := range n {
			e := p.Panels[0]
			e.PanelID, e.ShotType = "x"+string(rune('0'+i)), []ShotType{ShotOTS, ShotDutch}[i%2]
			p.Panels = append(p.Panels, e)
		}
	}
	tests := []struct {
		name string
		edit func(ch *MangaChapter)
		want []LintRule // nil means clean
	}{
		{"clean chapter", func(*MangaChapter) {}, nil},

		{"R1 six panels in a dense page", func(ch *MangaChapter) { ch.Pages[0].LayoutTemplate = LayoutDense; extra(ch, 0, 2) }, nil},
		{"R1 seven panels", func(ch *MangaChapter) { ch.Pages[0].LayoutTemplate = LayoutDense; extra(ch, 0, 3) }, []LintRule{RulePacing}},
		{"R1 two panels", func(ch *MangaChapter) { ch.Pages[0].Panels = ch.Pages[0].Panels[:2] }, []LintRule{RulePacing}},
		{"R1 more panels than the template holds", func(ch *MangaChapter) { extra(ch, 0, 1) }, []LintRule{RulePacing}},

		{"R2 two splash panels", func(ch *MangaChapter) { extra(ch, 1, 1) }, nil},
		{"R2 three splash panels", func(ch *MangaChapter) { extra(ch, 1, 2) }, []LintRule{RuleSplash}},

		{"R2 two splash pages in a row", func(ch *MangaChapter) {
			addPages(ch, LayoutSplash, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction)
		}, []LintRule{RuleSplash}},
		{"R2 nothing but splash pages", func(ch *MangaChapter) {
			ch.Pages = nil
			addPages(ch, LayoutSplash, LayoutSplash, LayoutSplash)
		}, []LintRule{RuleSplash, RuleSplash, RuleSplash, RuleSplash}}, // pages 2 and 3: in a row and over the share
		{"R2 a second splash page of nine", func(ch *MangaChapter) {
			addPages(ch, LayoutAction, LayoutSplash, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction)
		}, []LintRule{RuleSplash}},
		{"R2 a second splash page of ten", func(ch *MangaChapter) {
			addPages(ch, LayoutAction, LayoutSplash, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction, LayoutAction)
		}, nil},
		{"R2 a single splash page is a whole chapter", func(ch *MangaChapter) {
			ch.Pages = nil
			addPages(ch, LayoutSplash)
		}, nil},

		{"R3 two in a row", func(ch *MangaChapter) { first(ch).ShotType = ShotMS }, nil},
		{"R3 three in a row", func(ch *MangaChapter) { panel(1)(ch).ShotType = ShotCU }, []LintRule{RuleShotVariety}},
		{"R3 three in a row across pages", func(ch *MangaChapter) { ch.Pages[1].Panels[0].ShotType = ShotCU }, []LintRule{RuleShotVariety}},

		{"R4 three balloons", func(ch *MangaChapter) { first(ch).Balloons = speech(3) }, nil},
		{"R4 four balloons", func(ch *MangaChapter) { first(ch).Balloons = speech(4) }, []LintRule{RuleBalloonCount}},

		{"R5 two balloons on a close-up", func(ch *MangaChapter) { closeUp(ch).Balloons = speech(2) }, nil},
		{"R5 three balloons on a close-up", func(ch *MangaChapter) { closeUp(ch).Balloons = speech(3) }, []LintRule{RuleCloseUp}},
		{"R5 two balloons on an extreme close-up", func(ch *MangaChapter) { ch.Pages[1].Panels[0].Balloons = speech(2) }, []LintRule{RuleCloseUp}},

		{"R6 90 Russian characters", func(ch *MangaChapter) { first(ch).Balloons[0].Text = strings.Repeat("ж", 90) }, nil},
		{"R6 91 Russian characters", func(ch *MangaChapter) { first(ch).Balloons[0].Text = strings.Repeat("ж", 91) }, []LintRule{RuleLineLength}},
		{"R6 110 English characters", func(ch *MangaChapter) { first(ch).Balloons[0].Text = strings.Repeat("w", 110) }, nil},
		{"R6 111 English characters", func(ch *MangaChapter) { first(ch).Balloons[0].Text = strings.Repeat("w", 111) }, []LintRule{RuleLineLength}},

		{"R7 offscreen speaker", func(ch *MangaChapter) {
			first(ch).Balloons[0].SpeakerID, first(ch).Balloons[0].Offscreen = "char-2", true
		}, nil},
		{"R7 speaker not in the panel", func(ch *MangaChapter) { first(ch).Balloons[0].SpeakerID = "char-2" }, []LintRule{RuleSpeaker}},
		{"R7 speech without a speaker", func(ch *MangaChapter) { first(ch).Balloons[0].SpeakerID = "" }, []LintRule{RuleSpeaker}},

		{"R8 one accent", func(ch *MangaChapter) {
			first(ch).Balloons[0] = Balloon{Type: BalloonNarration, Text: "Утро.", Order: 1}
		}, nil},
		{"R8 two accents of four", func(ch *MangaChapter) {
			first(ch).Balloons[0].Type, panel(1)(ch).Balloons[0].Type = BalloonShout, BalloonThought
		}, []LintRule{RuleAccents}},
		{"R8 two accents of seven", func(ch *MangaChapter) {
			first(ch).Balloons, panel(1)(ch).Balloons = speech(3), speech(2)
			first(ch).Balloons[0].Type, first(ch).Balloons[1].Type = BalloonShout, BalloonWhisper
		}, nil},

		{"R9 one sentence with a full stop", func(ch *MangaChapter) { first(ch).Action = "Аки opens the door." }, nil},
		{"R9 a word that only contains one of the list", func(ch *MangaChapter) { first(ch).Action = "Рен strengthens the rope" }, nil},
		{"R9 no action", func(ch *MangaChapter) { first(ch).Action = " " }, []LintRule{RuleOneAction}},
		{"R9 two sentences", func(ch *MangaChapter) { first(ch).Action = "Аки opens the door. Рен waves" }, []LintRule{RuleOneAction}},
		{"R9 a sequence", func(ch *MangaChapter) { first(ch).Action = "Аки входит, затем садится" }, []LintRule{RuleOneAction}},

		{"R10 unknown character", func(ch *MangaChapter) {
			first(ch).Characters = append(first(ch).Characters, PanelCharacter{ID: "char-9", Slot: PanelRight})
		}, []LintRule{RuleKnownCast}},
		{"R10 unknown speaker, reported once", func(ch *MangaChapter) {
			first(ch).Characters[0].ID, first(ch).Balloons[0].SpeakerID = "char-9", "char-9"
		}, []LintRule{RuleKnownCast}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := cleanChapter()
			tc.edit(&ch)
			var got []LintRule
			for _, v := range LintMangaChapter(ch, mangaCast()) {
				got = append(got, v.Rule)
				if v.Page == 0 || v.Message == "" {
					t.Errorf("violation without a place or a message: %+v", v)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSingleAction(t *testing.T) {
	bible := mangaCast()
	bible.Characters = append(bible.Characters,
		MangaCharacter{ID: "char-3", Name: "Алексей Орлов", Aliases: []string{"Кот из Тени"}},
		MangaCharacter{ID: "char-4", Name: "Brown", Aliases: []string{"Ren"}},
		MangaCharacter{ID: "char-5", Name: "Шон О'Нил"},
	)
	tests := []struct {
		action string
		want   bool
	}{
		{"Аки идёт по улице в г. Москва", true},
		{"Аки сворачивает на ул. Садовая", true},
		{"Проф. Орлов поднимает руку", true},
		{"Рен читает письмо от А. С. Орлова", true},
		{"Аки берёт меч, т. е. Клык, со стола", true},
		{"Dr. Smith enters", true},
		{"Aki bows to Mrs. Brown and Mr. Brown", true},
		{"J. R. Brown lifts the lamp", true},
		{"Aki climbs Mt. Fuji", true},
		{"А. Орлов поднимает руку", true},
		{"Рен слушает, как проф. А. Орлов читает", true},
		{"Рен читает письмо от А.С. Орлова", true},
		{"Рен встречает А. Орлова.", true},
		{"Рен встречает А. Орлова у ворот", true},
		{"Следователь А. Орлов входит", true},
		{"Аки и А. Орлов входят", true},
		{"Detective J. Brown enters", true},
		{"Аки кланяется Ш. О'Нилу у ворот", true},
		{"Аки зовёт К. Тень со двора", true}, // a word of an alias
		{"Г. Орлов входит", true},
		{"Аки берёт план Г. Орлова.", false}, // a label noun wins over the name

		{"Аки входит. Рен машет рукой", false},
		{"Это сделал я. Рен молчит", false},
		{"Аки помогает им. Рен уходит", false},
		{"Аки выбирает план Б. Рен уходит", false},
		{"Aki picks Plan B. Ren leaves", false},
		{"А. Орлов выбирает план Б. Рен уходит", false},
		{"Аки выбирает план Г. Рен уходит", false},
		{"Аки пьёт витамин С. Рен уходит", false},
		{"Aki picks Plan E. Ren leaves", false},
		{"Аки смотрит на план Б. Юна уходит", false},
		{"Аки видит знак Б. Юна уходит", false}, // not a character of the bible
		{"Аки видит знак Б. Из дома выходит кот", false},
		{"Аки видит знак Г. Юна уходит", false}, // not "г." for a town
		{"Аки встаёт. Рен уходит", false},
		{"Dr. Smith enters. Aki waves", false},
		{"Dr. Smith enters! Aki waves", false},
		{"Dr. Smith enters, then sits", false},
		{"Аки видит г. Москва; Рен спит", false},
		{"Aki climbs a mountain. Ren waits", false}, // ends like an abbreviation, is not one
	}
	for _, tc := range tests {
		if got := SingleAction(tc.action, bible); got != tc.want {
			t.Errorf("SingleAction(%q) = %v", tc.action, got)
		}
	}
}

func TestSingleActionWithoutTheNameInTheBible(t *testing.T) {
	const action = "Следователь А. Орлов входит"
	if SingleAction(action, mangaCast()) {
		t.Errorf("%q passes though nobody is called so", action)
	}
	ch, bible := cleanChapter(), mangaCast()
	ch.Pages[0].Panels[0].Action = action
	bible.Characters = append(bible.Characters, MangaCharacter{ID: "char-3", Name: "Орлов"})
	if got := LintMangaChapter(ch, bible); got != nil {
		t.Errorf("the linter does not use its bible: %v", got)
	}
}

func TestLintViolationNamesThePlace(t *testing.T) {
	ch := cleanChapter()
	ch.Pages[0].Panels[1].Action = ""
	got := LintMangaChapter(ch, mangaCast())
	if len(got) != 1 || !strings.HasPrefix(got[0].String(), "R9 (page 1, panel b): ") {
		t.Errorf("got %v", got)
	}
}

func TestMangaChapterValidate(t *testing.T) {
	tests := []struct {
		name string
		edit func(ch *MangaChapter)
		want string // empty means valid
	}{
		{"valid", func(*MangaChapter) {}, ""},
		{"no pages", func(ch *MangaChapter) { ch.Pages = nil }, "no pages"},
		{"page numbers", func(ch *MangaChapter) { ch.Pages[1].PageNumber = 3 }, "is numbered 3"},
		{"template", func(ch *MangaChapter) { ch.Pages[0].LayoutTemplate = "9-grid" }, "layout template"},
		{"direction", func(ch *MangaChapter) { ch.Pages[0].ReadingDir = "up" }, "reading direction"},
		{"empty page", func(ch *MangaChapter) { ch.Pages[0].Panels = nil }, "no panels"},
		{"duplicate panel id", func(ch *MangaChapter) { ch.Pages[1].Panels[0].PanelID = "a" }, "duplicate panel id"},
		{"panel of another page", func(ch *MangaChapter) { ch.Pages[0].Panels[0].PageNumber = 2 }, "do not match its page"},
		{"aspect slot", func(ch *MangaChapter) { ch.Pages[0].Panels[0].AspectSlot = "" }, "aspect slot"},
		{"shot type", func(ch *MangaChapter) { ch.Pages[0].Panels[0].ShotType = "XL" }, "shot type"},
		{"character slot", func(ch *MangaChapter) { ch.Pages[0].Panels[0].Characters[0].Slot = "top" }, "unknown slot"},
		{"character twice", func(ch *MangaChapter) {
			p := &ch.Pages[0].Panels[0]
			p.Characters = append(p.Characters, p.Characters[0])
		}, "listed twice"},
		{"balloon type", func(ch *MangaChapter) { ch.Pages[0].Panels[0].Balloons[0].Type = "scream" }, "balloon type"},
		{"balloon text", func(ch *MangaChapter) { ch.Pages[0].Panels[0].Balloons[0].Text = " " }, "no text"},
		{"balloon order", func(ch *MangaChapter) { ch.Pages[0].Panels[0].Balloons[0].Order = 0 }, "balloon order"},
		{"sfx text", func(ch *MangaChapter) { ch.Pages[0].Panels[0].SFX = []SFX{{}} }, "sound effect"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := cleanChapter()
			tc.edit(&ch)
			err := ch.Validate()
			if tc.want == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want ErrInvalid with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPrepareStampsWhatTheModelDoesNotDecide(t *testing.T) {
	in := cleanChapter()
	in.Pages[0].Panels[0].Balloons = []Balloon{
		{Type: BalloonSpeech, SpeakerID: "char-2", Text: "Эй!", Order: 1},
		{Type: BalloonSpeech, SpeakerID: "char-1", Text: "Да?", Order: 2, Offscreen: true},
		{Type: BalloonNarration, Text: "Утро.", Order: 3},
	}
	out := in.Prepare("ch-7", ReadRTL, StyleColorWebtoon)
	if out.ChapterID != "ch-7" || out.Pages[1].ReadingDir != ReadRTL || out.Pages[1].Style != StyleColorWebtoon {
		t.Errorf("got %+v", out.Pages[1])
	}
	var offscreen []bool
	for _, b := range out.Pages[0].Panels[0].Balloons {
		offscreen = append(offscreen, b.Offscreen)
	}
	if !reflect.DeepEqual(offscreen, []bool{true, false, false}) {
		t.Errorf("offscreen = %v", offscreen)
	}
	if in.Pages[0].Panels[0].Balloons[0].Offscreen || in.Pages[0].ReadingDir != ReadLTR {
		t.Error("Prepare changed its receiver")
	}
}

func TestEmptyMangaListsAreArrays(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want []string
	}{
		{MangaPanel{}, []string{`"characters":[]`, `"balloons":[]`, `"sfx":[]`}},
		{CharacterBible{}, []string{`"characters":[]`}},
	} {
		raw, err := json.Marshal(tc.v)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s has no %s", raw, want)
			}
		}
	}
}

func TestKeepFixedNeverRewritesAKnownTrait(t *testing.T) {
	ref := []AssetRef{{Kind: AssetRefImage, Key: "k"}}
	prev := CharacterBible{Characters: []MangaCharacter{
		{ID: "char-1", Name: "Аки", FixedTraits: FixedTraits{Hair: "black hair", Tags: []string{"black_hair"}}, ReferenceImages: ref},
	}}
	answer := CharacterBible{Characters: []MangaCharacter{
		{ID: "char-1", Name: "Аки", FixedTraits: FixedTraits{Hair: "red hair", Eyes: "green eyes", Tags: []string{"red_hair"}}, ArcState: "bandaged arm"},
		{ID: "char-2", Name: "Рен", FixedTraits: FixedTraits{Hair: "silver hair"}, ReferenceImages: ref},
	}}
	got := answer.KeepFixed(prev)
	want := []MangaCharacter{
		{
			ID: "char-1", Name: "Аки", ArcState: "bandaged arm", ReferenceImages: ref,
			FixedTraits: FixedTraits{Hair: "black hair", Eyes: "green eyes", Tags: []string{"black_hair"}},
		},
		{ID: "char-2", Name: "Рен", FixedTraits: FixedTraits{Hair: "silver hair"}}, // an invented reference is dropped
	}
	if !reflect.DeepEqual(got.Characters, want) {
		t.Errorf("got  %+v\nwant %+v", got.Characters, want)
	}
	if p := got.Characters[0].FixedTraits.Prompt(); p != "black hair, green eyes, black_hair" {
		t.Errorf("prompt %q", p)
	}
}

func TestCharacterBibleFollowsStoryBible(t *testing.T) {
	story := StoryBible{Characters: []Character{
		{ID: "char-1", Name: "Аки", Appearance: "short dark hair", RefImages: []AssetRef{{Kind: AssetRefImage, Key: "video"}}},
	}}
	prev := NewCharacterBible(story)
	c := prev.Characters[0]
	if c.ID != "char-1" || c.FixedTraits.Prompt() != "short dark hair" || c.ReferenceImages != nil {
		t.Errorf("got %+v", c)
	}
	for name, next := range map[string]CharacterBible{
		"dropped": {},
		"renamed": {Characters: []MangaCharacter{{ID: "char-1", Name: "Акира"}}},
	} {
		if err := next.ValidateExtends(prev); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if err := prev.ValidateExtends(prev); err != nil {
		t.Error(err)
	}
}

func TestIllustrationsOf(t *testing.T) {
	bible := CharacterBible{Characters: []MangaCharacter{
		{ID: "char-1", Name: "Аки", Aliases: []string{"Лиса"}}, {ID: "char-2", Name: "Рен"}, {ID: "char-3", Name: "Мария Орлова"},
	}}
	tests := []struct {
		name string
		near []string // one anchor each
		want string   // character id, empty if unassigned
	}{
		{"one name", []string{"Аки стоит у окна."}, "char-1"},
		{"alias", []string{"Все звали её Лисой."}, "char-1"},
		{"another case", []string{"Он увидел Рена."}, "char-2"},
		{"full name by its first word", []string{"Письмо для Марии."}, "char-3"},
		{"two names", []string{"Аки и Рен идут."}, ""},
		{"nobody", []string{"Утро было тихим."}, ""},
		{"a longer word is not the name", []string{"Рентгеновский снимок."}, ""},
		{"second anchor decides", []string{"Обложка.", "Рен ждал."}, "char-2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ill := Illustration{ID: "ill-001"}
			for _, n := range tc.near {
				ill.Anchors = append(ill.Anchors, IllustrationAnchor{Near: n})
			}
			got := bible.IllustrationsOf([]Illustration{ill}, 1)
			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || len(got[tc.want]) != 1) {
				t.Errorf("got %v, want %q", got, tc.want)
			}
		})
	}
	many := make([]Illustration, 5)
	for i := range many {
		many[i].Anchors = []IllustrationAnchor{{Near: "Рен"}}
	}
	if got := len(bible.IllustrationsOf(many, 1)["char-2"]); got != maxIllustrationRefs {
		t.Errorf("%d references, want at most %d", got, maxIllustrationRefs)
	}
}
