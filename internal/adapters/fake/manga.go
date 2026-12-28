package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // panels may come from any image generator
	"image/png"
	"slices"
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// storyboarderName is part of the cache keys of both passes: bump it when
// the shape of the character bible or the layout changes.
const storyboarderName = "fake-storyboarder/v1"

// Storyboarder is an offline ports.MangaStoryboarder. It draws one panel per
// paragraph and keeps to the rules of domain.LintMangaChapter by itself.
type Storyboarder struct{}

func (Storyboarder) Name() string { return storyboarderName }

func storyboarderCall() ports.LLMCall {
	return ports.LLMCall{Provider: storyboarderName, Attempts: []ports.LLMAttempt{{}}}
}

// EstimateCharacterBible is exact: the fake runs no model and is free.
func (Storyboarder) EstimateCharacterBible(context.Context, ports.CharacterBibleRequest) (float64, error) {
	return 0, nil
}

// ExtractCharacterBible finds names like Analyzer does and invents looks
// from a hash of the name.
func (Storyboarder) ExtractCharacterBible(ctx context.Context, req ports.CharacterBibleRequest) (domain.CharacterBible, ports.LLMCall, error) {
	story, _, err := Analyzer{}.ExtractBible(ctx, []domain.Chapter{req.Chapter}, req.Prev.StoryBible())
	if err != nil {
		return domain.CharacterBible{}, ports.LLMCall{}, err
	}
	out := domain.CharacterBible{Characters: slices.Clone(req.Prev.Characters)}
	for _, c := range story.Characters[len(req.Prev.Characters):] {
		out.Characters = append(out.Characters, domain.MangaCharacter{ID: c.ID, Name: c.Name, FixedTraits: looks(c.Name)})
	}
	return out, storyboarderCall(), nil
}

func looks(name string) domain.FixedTraits {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	n := int(h.Sum32() % 1000)
	hair := []string{"black", "brown", "blonde", "silver", "red"}[n%5]
	length := []string{"short", "long", "medium"}[n%3]
	eyes := []string{"green", "blue", "brown", "gray"}[n%4]
	return domain.FixedTraits{
		Hair: length + " " + hair + " hair", Eyes: eyes + " eyes", Build: "slim build", Outfit: "dark school uniform",
		Tags: []string{hair + "_hair", length + "_hair", eyes + "_eyes", "school_uniform"},
	}
}

// EstimateLayout is exact: the fake runs no model and is free.
func (Storyboarder) EstimateLayout(context.Context, ports.LayoutRequest) (float64, error) {
	return 0, nil
}

// pageGrids are the slots of a page by its number of panels.
var pageGrids = map[int]struct {
	template domain.LayoutTemplate
	slots    []domain.AspectSlot
}{
	1: {domain.LayoutSplash, []domain.AspectSlot{domain.SlotHero}},
	2: {domain.LayoutSplash, []domain.AspectSlot{domain.SlotHero, domain.SlotWide}},
	3: {domain.LayoutAction, []domain.AspectSlot{domain.SlotWide, domain.SlotTall, domain.SlotTall}},
	4: {domain.LayoutStandard, []domain.AspectSlot{domain.SlotSquare, domain.SlotSquare, domain.SlotSquare, domain.SlotSquare}},
	5: {domain.LayoutDialogue, []domain.AspectSlot{domain.SlotSquare, domain.SlotSquare, domain.SlotWide, domain.SlotSquare, domain.SlotSquare}},
	6: {domain.LayoutDense, []domain.AspectSlot{
		domain.SlotSquare, domain.SlotSquare, domain.SlotSquare, domain.SlotSquare, domain.SlotSquare, domain.SlotSquare,
	}},
}

// WriteLayout ignores Revision: its first answer already keeps to the rules.
func (Storyboarder) WriteLayout(_ context.Context, req ports.LayoutRequest) (domain.MangaChapter, ports.LLMCall, error) {
	var paras []string
	for _, p := range strings.Split(req.Chapter.Text, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			paras = append(paras, p)
		}
	}
	if len(paras) == 0 {
		return domain.MangaChapter{}, ports.LLMCall{}, fmt.Errorf("chapter %d is empty", req.Chapter.Index)
	}
	shots := []domain.ShotType{domain.ShotWS, domain.ShotMS, domain.ShotMCU, domain.ShotOTS, domain.ShotCU}
	out := domain.MangaChapter{ChapterID: req.Chapter.ID}
	last := ""
	for done := 0; done < len(paras); {
		n := len(paras) - done
		if n > 6 {
			n = 4 // leaves at least three for the next page
		}
		grid := pageGrids[n]
		page := domain.MangaPage{
			PageNumber: len(out.Pages) + 1, LayoutTemplate: grid.template, ReadingDir: req.ReadingDir, Style: req.Style,
		}
		narrated := false
		for i, para := range paras[done : done+n] {
			panel := domain.MangaPanel{
				PanelID:    fmt.Sprintf("%s-p%03d-%d", req.Chapter.ID, page.PageNumber, i+1),
				PageNumber: page.PageNumber, LayoutTemplate: grid.template, AspectSlot: grid.slots[i],
				ShotType: shots[(done+i)%len(shots)], Characters: visible(para, req.Bible), Action: moment(para, done+i+1, req.Bible),
				ContinuityAnchor: "opening of the chapter",
			}
			if last != "" {
				panel.ContinuityAnchor = "same place and light as " + last
			} else {
				panel.SFX = []domain.SFX{{Text: "шшш", Style: "ambient", Anchor: "top-right"}}
			}
			last = panel.PanelID
			speech, spoken := strings.CutPrefix(para, "—")
			switch {
			case spoken && len(panel.Characters) > 0 && strings.TrimSpace(speech) != "":
				panel.Balloons = []domain.Balloon{{
					Type: domain.BalloonSpeech, SpeakerID: panel.Characters[0].ID, Text: clip(speech, 80), Order: 1,
				}}
			case !spoken && !narrated: // narration is an accent, one a page is always allowed
				narrated = true
				panel.Balloons = []domain.Balloon{{Type: domain.BalloonNarration, Text: clip(para, 80), Order: 1}}
			}
			page.Panels = append(page.Panels, panel)
		}
		out.Pages = append(out.Pages, page)
		done += n
	}
	return out, storyboarderCall(), nil
}

// visible lists the characters a paragraph names, one per slot.
func visible(para string, bible domain.CharacterBible) []domain.PanelCharacter {
	slots := []domain.PanelSlot{domain.PanelLeft, domain.PanelRight, domain.PanelCenter}
	var out []domain.PanelCharacter
	for _, c := range bible.Characters {
		if strings.Contains(para, c.Name) && len(out) < len(slots) {
			out = append(out, domain.PanelCharacter{ID: c.ID, Slot: slots[len(out)], Emotion: "calm"})
		}
	}
	return out
}

// moment is the first sentence of a paragraph if it describes one action.
func moment(para string, n int, bible domain.CharacterBible) string {
	para = strings.TrimSpace(strings.TrimPrefix(para, "—"))
	if end := strings.IndexAny(para, ".!?…;"); end > 0 {
		para = para[:end]
	}
	if action := clip(para, 120); domain.SingleAction(action, bible) {
		return action
	}
	return fmt.Sprintf("the moment of paragraph %d", n)
}

// composerName is part of the page cache key: bump it when the picture or
// the balloons layout changes.
const composerName = "fake-composer/v1"

const (
	pageWidth  = 600
	pageHeight = 848
	pageMargin = 20
	pageGutter = 10
)

// Composer is an offline ports.PageComposer. It lays the panels on a white
// page and marks each balloon with an empty box: the standard library has no
// fonts. The text is in the balloons layout.
type Composer struct{}

func (Composer) Name() string { return composerName }

// EstimateCompose is exact: the fake bills nothing.
func (Composer) EstimateCompose(context.Context, ports.ComposeRequest) (float64, error) {
	return 0, nil
}

type balloonsLayout struct {
	PageNumber int          `json:"page_number"`
	Width      int          `json:"width"`
	Height     int          `json:"height"`
	Balloons   []balloonBox `json:"balloons"`
}

type balloonBox struct {
	PanelID   string             `json:"panel_id"`
	Order     int                `json:"order"`
	Type      domain.BalloonType `json:"type"`
	SpeakerID string             `json:"speaker_id"`
	Text      string             `json:"text"`
	Tail      bool               `json:"tail"`
	Box       [4]int             `json:"box"` // x, y, width, height in pixels
}

func (Composer) Compose(_ context.Context, req ports.ComposeRequest) (ports.ComposedPage, error) {
	if len(req.Panels) == 0 || len(req.Panels) != len(req.Page.Panels) {
		return ports.ComposedPage{}, fmt.Errorf("%s: %d pictures for %d panels", composerName, len(req.Panels), len(req.Page.Panels))
	}
	page := image.NewRGBA(image.Rect(0, 0, pageWidth, pageHeight))
	draw.Draw(page, page.Bounds(), image.White, image.Point{}, draw.Src)
	layout := balloonsLayout{PageNumber: req.Page.PageNumber, Width: pageWidth, Height: pageHeight, Balloons: []balloonBox{}}
	for i, box := range panelBoxes(len(req.Panels), req.Page.ReadingDir) {
		panel := req.Page.Panels[i]
		src, _, err := image.Decode(bytes.NewReader(req.Panels[i].Data))
		if err != nil {
			return ports.ComposedPage{}, fmt.Errorf("%s: panel %s: %w", composerName, panel.PanelID, err)
		}
		draw.Draw(page, box, image.Black, image.Point{}, draw.Src)
		cover(page, box.Inset(2), src)
		for j, b := range panel.Balloons {
			at := image.Rect(box.Min.X+10, box.Min.Y+10+j*34, box.Min.X+10+box.Dx()/2, box.Min.Y+38+j*34).Intersect(box)
			draw.Draw(page, at, image.Black, image.Point{}, draw.Src)
			draw.Draw(page, at.Inset(1), image.White, image.Point{}, draw.Src)
			layout.Balloons = append(layout.Balloons, balloonBox{
				PanelID: panel.PanelID, Order: b.Order, Type: b.Type, SpeakerID: b.SpeakerID, Text: b.Text,
				Tail: b.Type != domain.BalloonNarration && !b.Offscreen,
				Box:  [4]int{at.Min.X, at.Min.Y, at.Dx(), at.Dy()},
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, page); err != nil {
		return ports.ComposedPage{}, fmt.Errorf("%s: encode page: %w", composerName, err)
	}
	doc, err := json.Marshal(layout)
	if err != nil {
		return ports.ComposedPage{}, fmt.Errorf("%s: encode balloons: %w", composerName, err)
	}
	return ports.ComposedPage{
		Generated:      ports.Generated{Data: buf.Bytes(), ContentType: "image/png", Provider: composerName},
		BalloonsLayout: doc,
	}, nil
}

// panelBoxes splits the page into rows of one or two panels, in reading
// order: right to left within a row for rtl.
func panelBoxes(n int, dir domain.ReadingDir) []image.Rectangle {
	var rows []int
	switch n {
	case 1, 2: // a splash stacks its panels
		rows = slices.Repeat([]int{1}, n)
	case 5:
		rows = []int{2, 1, 2}
	default:
		if n%2 == 1 {
			rows = append(rows, 1)
		}
		rows = append(rows, slices.Repeat([]int{2}, n/2)...)
	}
	height := (pageHeight - 2*pageMargin - (len(rows)-1)*pageGutter) / len(rows)
	var out []image.Rectangle
	for r, cols := range rows {
		width := (pageWidth - 2*pageMargin - (cols-1)*pageGutter) / cols
		for c := range cols {
			if dir == domain.ReadRTL {
				c = cols - 1 - c
			}
			x, y := pageMargin+c*(width+pageGutter), pageMargin+r*(height+pageGutter)
			out = append(out, image.Rect(x, y, x+width, y+height))
		}
	}
	return out
}

// cover scales src to fill box and crops what does not fit, from the center.
func cover(dst *image.RGBA, box image.Rectangle, src image.Image) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w*box.Dy() > h*box.Dx() {
		w = max(1, h*box.Dx()/box.Dy())
	} else {
		h = max(1, w*box.Dy()/box.Dx())
	}
	x0, y0 := b.Min.X+(b.Dx()-w)/2, b.Min.Y+(b.Dy()-h)/2
	for y := range box.Dy() {
		for x := range box.Dx() {
			c := color.RGBAModel.Convert(src.At(x0+x*w/box.Dx(), y0+y*h/box.Dy())).(color.RGBA)
			dst.SetRGBA(box.Min.X+x, box.Min.Y+y, c)
		}
	}
}
