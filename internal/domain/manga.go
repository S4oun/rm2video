package domain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ReadingDir is the direction panels and balloons of a page are read in.
type ReadingDir string

const (
	ReadLTR ReadingDir = "ltr"
	ReadRTL ReadingDir = "rtl"
)

// Valid reports whether d is a known direction.
func (d ReadingDir) Valid() bool { return d == ReadLTR || d == ReadRTL }

// MangaStyle is how the pages are drawn.
type MangaStyle string

const (
	StyleBWManga      MangaStyle = "bw_manga"
	StyleColorWebtoon MangaStyle = "color_webtoon"
)

// Valid reports whether s is a known style.
func (s MangaStyle) Valid() bool { return s == StyleBWManga || s == StyleColorWebtoon }

// Prompt is the style for an image model.
func (s MangaStyle) Prompt() string {
	if s == StyleColorWebtoon {
		return "full color webtoon, clean line art, soft cel shading"
	}
	return "black and white manga, monochrome, screentone, clean ink line art"
}

// LayoutTemplate is a page grid. The number in the name is how many panels
// it holds; a splash page may hold a second one.
type LayoutTemplate string

const (
	LayoutSplash   LayoutTemplate = "1-splash"
	LayoutAction   LayoutTemplate = "3-action"
	LayoutStandard LayoutTemplate = "4-standard"
	LayoutDialogue LayoutTemplate = "5-dialogue"
	LayoutDense    LayoutTemplate = "6-dense"
)

// panelRange is how many panels the template holds; ok is false for an
// unknown one.
func (t LayoutTemplate) panelRange() (lo, hi int, ok bool) {
	switch t {
	case LayoutSplash:
		return 1, 2, true
	case LayoutAction:
		return 3, 3, true
	case LayoutStandard:
		return 4, 4, true
	case LayoutDialogue:
		return 5, 5, true
	case LayoutDense:
		return 6, 6, true
	}
	return 0, 0, false
}

// AspectSlot is the shape of the hole a panel fills on the page.
type AspectSlot string

const (
	SlotWide   AspectSlot = "wide"
	SlotTall   AspectSlot = "tall"
	SlotSquare AspectSlot = "square"
	SlotHero   AspectSlot = "hero" // the whole page or most of it
)

// Aspect is the frame format the panel is drawn in. The typesetter crops
// the picture to the exact box. ok is false for an unknown slot.
func (s AspectSlot) Aspect() (a AspectRatio, ok bool) {
	switch s {
	case SlotWide:
		return AspectHorizontal, true
	case SlotTall, SlotHero:
		return AspectVertical, true
	case SlotSquare:
		return AspectSquare, true
	}
	return "", false
}

// ShotType is the framing of a panel.
type ShotType string

const (
	ShotEWS   ShotType = "EWS"
	ShotWS    ShotType = "WS"
	ShotMS    ShotType = "MS"
	ShotMCU   ShotType = "MCU"
	ShotCU    ShotType = "CU"
	ShotECU   ShotType = "ECU"
	ShotOTS   ShotType = "OTS"
	ShotDutch ShotType = "Dutch"
)

// Camera spells the shot type out for an image model, empty if unknown.
func (t ShotType) Camera() string {
	switch t {
	case ShotEWS:
		return "extreme wide"
	case ShotWS:
		return "wide"
	case ShotMS:
		return "medium"
	case ShotMCU:
		return "medium close-up"
	case ShotCU:
		return "close-up"
	case ShotECU:
		return "extreme close-up"
	case ShotOTS:
		return "over-the-shoulder"
	case ShotDutch:
		return "dutch angle"
	}
	return ""
}

// PanelSlot is where a character stands in a panel.
type PanelSlot string

const (
	PanelLeft   PanelSlot = "left"
	PanelCenter PanelSlot = "center"
	PanelRight  PanelSlot = "right"
)

// Valid reports whether s is a known slot.
func (s PanelSlot) Valid() bool { return s == PanelLeft || s == PanelCenter || s == PanelRight }

// Place is the slot in the words of a panel's action, see PanelActionSeparator.
func (s PanelSlot) Place() string {
	if s == PanelCenter {
		return "in the center"
	}
	return "on the " + string(s)
}

// PanelActionSeparator joins the parts of Shot.Action of a manga panel: what
// happens, then "<name> <PanelSlot.Place>, <details>" per character in the
// order of Shot.Characters, then the place if it is known. An image adapter
// may split the action at it to tell the characters apart, so every part goes
// through PanelActionText.
const PanelActionSeparator = "; "

// PanelActionText makes a text safe to be, or to be in, one part of a panel's
// action: its semicolons become commas. A character's name must go through it
// both when an action is written and when it is read.
func PanelActionText(s string) string {
	if !strings.Contains(s, ";") {
		return s
	}
	var kept []string
	for _, part := range strings.Split(s, ";") {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ", ")
}

// PanelCharacter is one character visible in a panel.
type PanelCharacter struct {
	ID      string    `json:"id"`
	Slot    PanelSlot `json:"slot"`
	Emotion string    `json:"emotion,omitempty"`
	Pose    string    `json:"pose,omitempty"`
}

// BalloonType is the style of a balloon.
type BalloonType string

const (
	BalloonSpeech    BalloonType = "speech"
	BalloonThought   BalloonType = "thought"
	BalloonShout     BalloonType = "shout"
	BalloonWhisper   BalloonType = "whisper"
	BalloonNarration BalloonType = "narration"
)

// Valid reports whether t is a known type.
func (t BalloonType) Valid() bool {
	switch t {
	case BalloonSpeech, BalloonThought, BalloonShout, BalloonWhisper, BalloonNarration:
		return true
	}
	return false
}

// Balloon is one piece of lettering. The typesetter draws it over the clean
// panel; the image model never sees the text.
type Balloon struct {
	Type      BalloonType `json:"type"`
	SpeakerID string      `json:"speaker_id"` // empty only for narration
	Text      string      `json:"text"`
	Order     int         `json:"order"` // reading order in the panel, from 1
	// Offscreen means the speaker is not in the panel, so the balloon has no
	// tail. Prepare sets it.
	Offscreen bool `json:"offscreen,omitempty"`
}

// SFX is a drawn sound effect.
type SFX struct {
	Text   string `json:"text"`
	Style  string `json:"style"`
	Anchor string `json:"anchor"` // where in the panel it goes, e.g. "top-left"
}

// MangaPanel is one frame of a page, as planned.
type MangaPanel struct {
	PanelID        string           `json:"panel_id"`
	PageNumber     int              `json:"page_number"`
	LayoutTemplate LayoutTemplate   `json:"layout_template"`
	AspectSlot     AspectSlot       `json:"aspect_slot"`
	ShotType       ShotType         `json:"shot_type"`
	Characters     []PanelCharacter `json:"characters"`
	Action         string           `json:"action"` // exactly one moment
	Balloons       []Balloon        `json:"balloons"`
	SFX            []SFX            `json:"sfx"`
	// ContinuityAnchor is what must match the panels around it: the place,
	// the light, what lies on the table.
	ContinuityAnchor string `json:"continuity_anchor"`
}

// Shows reports whether the character is visible in the panel.
func (p MangaPanel) Shows(characterID string) bool {
	return slices.ContainsFunc(p.Characters, func(c PanelCharacter) bool { return c.ID == characterID })
}

// MarshalJSON writes empty lists as [] instead of null, as the contract in
// contracts/manga_chapter.schema.json requires.
func (p MangaPanel) MarshalJSON() ([]byte, error) {
	type plain MangaPanel
	if p.Characters == nil {
		p.Characters = []PanelCharacter{}
	}
	if p.Balloons == nil {
		p.Balloons = []Balloon{}
	}
	if p.SFX == nil {
		p.SFX = []SFX{}
	}
	out, err := json.Marshal(plain(p))
	if err != nil {
		return nil, fmt.Errorf("marshal panel %s: %w", p.PanelID, err)
	}
	return out, nil
}

// MangaPage is one page: all the typesetter needs besides the pictures.
type MangaPage struct {
	PageNumber     int            `json:"page_number"` // from 1
	LayoutTemplate LayoutTemplate `json:"layout_template"`
	ReadingDir     ReadingDir     `json:"reading_dir"`
	Style          MangaStyle     `json:"style"`
	Panels         []MangaPanel   `json:"panels"` // in reading order
}

// MangaChapter is the storyboard of one chapter.
type MangaChapter struct {
	ChapterID string      `json:"chapter_id"`
	Pages     []MangaPage `json:"pages"`
}

// Panels lists the panels of every page in reading order.
func (c MangaChapter) Panels() []MangaPanel {
	var out []MangaPanel
	for _, page := range c.Pages {
		out = append(out, page.Panels...)
	}
	return out
}

// FindPanel looks a panel up by its id or by its number in the chapter,
// counted from 1 in reading order.
func (c MangaChapter) FindPanel(ref string) (MangaPanel, error) {
	panels := c.Panels()
	for _, p := range panels {
		if p.PanelID == ref {
			return p, nil
		}
	}
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(panels) {
		return panels[n-1], nil
	}
	return MangaPanel{}, invalidf("no panel %q in the chapter: give a panel id or a number from 1 to %d", ref, len(panels))
}

// maxEditRunes bounds a text typed by hand. The linter is stricter about
// balloons; for a sound effect this is the only limit.
const maxEditRunes = 500

// WithBalloonText returns c with another text in the balloon of the given
// order. c itself does not change.
func (c MangaChapter) WithBalloonText(panelID string, order int, text string) (MangaChapter, error) {
	return c.withText(panelID, text, func(p *MangaPanel, text string) error {
		i := slices.IndexFunc(p.Balloons, func(b Balloon) bool { return b.Order == order })
		if i < 0 {
			return invalidf("panel %s has no balloon %d, it has %d balloons", panelID, order, len(p.Balloons))
		}
		p.Balloons = slices.Clone(p.Balloons)
		p.Balloons[i].Text = text
		return nil
	})
}

// WithSFXText returns c with another text in the n-th sound effect of a
// panel, from 1. c itself does not change.
func (c MangaChapter) WithSFXText(panelID string, n int, text string) (MangaChapter, error) {
	return c.withText(panelID, text, func(p *MangaPanel, text string) error {
		if n < 1 || n > len(p.SFX) {
			return invalidf("panel %s has no sound effect %d, it has %d", panelID, n, len(p.SFX))
		}
		p.SFX = slices.Clone(p.SFX)
		p.SFX[n-1].Text = text
		return nil
	})
}

func (c MangaChapter) withText(panelID, text string, edit func(p *MangaPanel, text string) error) (MangaChapter, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return MangaChapter{}, invalidf("panel %s: the new text is empty", panelID)
	}
	if n := utf8.RuneCountInString(text); n > maxEditRunes {
		return MangaChapter{}, invalidf("panel %s: the new text has %d characters, at most %d are allowed", panelID, n, maxEditRunes)
	}
	out := MangaChapter{ChapterID: c.ChapterID, Pages: slices.Clone(c.Pages)}
	for i := range out.Pages {
		page := &out.Pages[i]
		j := slices.IndexFunc(page.Panels, func(p MangaPanel) bool { return p.PanelID == panelID })
		if j < 0 {
			continue
		}
		page.Panels = slices.Clone(page.Panels)
		if err := edit(&page.Panels[j], text); err != nil {
			return MangaChapter{}, err
		}
		return out, out.Validate()
	}
	return MangaChapter{}, invalidf("no panel %q in the chapter", panelID)
}

// Prepare overrides what the storyboard's writer does not decide: which
// chapter it is, the reading direction and the style the user chose, and
// whether a speaker is in the panel, which follows from the panel itself.
func (c MangaChapter) Prepare(chapterID string, dir ReadingDir, style MangaStyle) MangaChapter {
	out := MangaChapter{ChapterID: chapterID, Pages: slices.Clone(c.Pages)}
	for i := range out.Pages {
		page := &out.Pages[i]
		page.ReadingDir, page.Style = dir, style
		page.Panels = slices.Clone(page.Panels)
		for j := range page.Panels {
			panel := &page.Panels[j]
			panel.Balloons = slices.Clone(panel.Balloons)
			for k := range panel.Balloons {
				b := &panel.Balloons[k]
				b.Offscreen = b.SpeakerID != "" && !panel.Shows(b.SpeakerID)
			}
		}
	}
	return out
}

// Validate checks the structure: known enum values, pages numbered from 1,
// panels that agree with their page, unique panel ids. Whether it reads as
// manga is for LintMangaChapter to say.
func (c MangaChapter) Validate() error {
	if len(c.Pages) == 0 {
		return invalidf("the manga chapter has no pages")
	}
	seen := map[string]bool{}
	for i, page := range c.Pages {
		if page.PageNumber != i+1 {
			return invalidf("page %d is numbered %d", i+1, page.PageNumber)
		}
		if _, _, ok := page.LayoutTemplate.panelRange(); !ok {
			return invalidf("page %d: unknown layout template %q", page.PageNumber, page.LayoutTemplate)
		}
		if !page.ReadingDir.Valid() || !page.Style.Valid() {
			return invalidf("page %d: unknown reading direction %q or style %q", page.PageNumber, page.ReadingDir, page.Style)
		}
		if len(page.Panels) == 0 {
			return invalidf("page %d has no panels", page.PageNumber)
		}
		for _, panel := range page.Panels {
			if panel.PanelID == "" || seen[panel.PanelID] {
				return invalidf("page %d: empty or duplicate panel id %q", page.PageNumber, panel.PanelID)
			}
			seen[panel.PanelID] = true
			if panel.PageNumber != page.PageNumber || panel.LayoutTemplate != page.LayoutTemplate {
				return invalidf("panel %s: page %d, template %q do not match its page %d, %q",
					panel.PanelID, panel.PageNumber, panel.LayoutTemplate, page.PageNumber, page.LayoutTemplate)
			}
			if err := panel.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p MangaPanel) validate() error {
	if _, ok := p.AspectSlot.Aspect(); !ok {
		return invalidf("panel %s: unknown aspect slot %q", p.PanelID, p.AspectSlot)
	}
	if p.ShotType.Camera() == "" {
		return invalidf("panel %s: unknown shot type %q", p.PanelID, p.ShotType)
	}
	for i, c := range p.Characters {
		if !c.Slot.Valid() {
			return invalidf("panel %s: character %q: unknown slot %q", p.PanelID, c.ID, c.Slot)
		}
		if slices.ContainsFunc(p.Characters[:i], func(o PanelCharacter) bool { return o.ID == c.ID }) {
			return invalidf("panel %s: character %q is listed twice", p.PanelID, c.ID)
		}
	}
	orders := map[int]bool{}
	for _, b := range p.Balloons {
		if !b.Type.Valid() {
			return invalidf("panel %s: unknown balloon type %q", p.PanelID, b.Type)
		}
		if strings.TrimSpace(b.Text) == "" {
			return invalidf("panel %s: balloon %d has no text", p.PanelID, b.Order)
		}
		if b.Order < 1 || orders[b.Order] {
			return invalidf("panel %s: balloon order %d is below 1 or repeated", p.PanelID, b.Order)
		}
		orders[b.Order] = true
	}
	for _, s := range p.SFX {
		if strings.TrimSpace(s.Text) == "" {
			return invalidf("panel %s: a sound effect has no text", p.PanelID)
		}
	}
	return nil
}

// MangaAdaptation is everything a finished run made of one chapter. It is
// what gets saved: the next chapter extends its Bible.
type MangaAdaptation struct {
	ChapterIndex int            `json:"chapter_index"`
	Bible        CharacterBible `json:"character_bible"`
	Chapter      MangaChapter   `json:"manga_chapter"`
	// PanelAssets holds the clean picture of each panel, by panel id.
	PanelAssets map[string]string `json:"panel_assets"`
	Pages       []MangaPageAssets `json:"pages"`
	// PanelTakes is the take of every panel that was redrawn, by panel id.
	// The others are take 0. It becomes Shot.Take.
	PanelTakes map[string]int `json:"panel_takes,omitempty"`
	// LastTakes is the highest take ever drawn of a panel, by panel id, also
	// after the chapter went back to an earlier one: the next retake must be
	// new, not a picture from the cache.
	LastTakes map[string]int `json:"last_takes,omitempty"`
	// TextEdited means Chapter has lettering changed by hand, which a new
	// run of the chapter would lose.
	TextEdited bool `json:"text_edited,omitempty"`
	// Illustrations are the pictures of the source document without their
	// Data, for the review sheet: later commands do not have the document.
	Illustrations []Illustration `json:"illustrations,omitempty"`
}

// Validate checks a saved adaptation: its bible, its storyboard, and that
// every page and panel has its picture.
func (m MangaAdaptation) Validate() error {
	if err := m.Bible.Validate(); err != nil {
		return err
	}
	if err := m.Chapter.Validate(); err != nil {
		return err
	}
	if len(m.Pages) != len(m.Chapter.Pages) {
		return invalidf("%d pages are composed, the storyboard has %d", len(m.Pages), len(m.Chapter.Pages))
	}
	for _, p := range m.Chapter.Panels() {
		if m.PanelAssets[p.PanelID] == "" {
			return invalidf("panel %s has no picture", p.PanelID)
		}
		for _, c := range p.Characters {
			if _, ok := m.Bible.Character(c.ID); !ok {
				return invalidf("panel %s: %q is not in the character bible", p.PanelID, c.ID)
			}
		}
	}
	return nil
}

// MangaStart is the character bible the first drawn chapter of a project
// started from, kept because its source, the Story Bible in project.json,
// changes with every video run while a rerun must ask the same question.
type MangaStart struct {
	ChapterIndex int `json:"chapter_index"`
	// ChapterSHA256 is the chapter it was used for. Another text is another
	// question, it starts afresh.
	ChapterSHA256 string         `json:"chapter_sha256"`
	Bible         CharacterBible `json:"character_bible"`
}

// MangaPageAssets are the asset keys of one composed page.
type MangaPageAssets struct {
	PageNumber int    `json:"page_number"`
	Image      string `json:"image"`
	Balloons   string `json:"balloons"` // the typesetter's balloons_layout.json
}
