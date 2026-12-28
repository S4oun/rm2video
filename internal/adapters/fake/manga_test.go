package fake_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// The fake keeps to the contract of the port for a chapter of any length and
// with text that is awkward for the linter.
func TestStoryboarderPassesTheLinter(t *testing.T) {
	lines := []string{
		"Утро было тихим.", "Когда пришёл Рен, его ждала Аки.", "— Ты опоздала! — сказал Рен, а затем ушёл; Аки молчала.",
		"И тогда Рен понял, что Аки права. " + strings.Repeat("Долгий рассказ. ", 20), "...", "—",
	}
	for n := 1; n <= 20; n++ {
		t.Run(fmt.Sprint(n, " paragraphs"), func(t *testing.T) {
			var text []string
			for i := range n {
				text = append(text, lines[i%len(lines)])
			}
			ch := domain.Chapter{ID: "ch", Index: 1, Text: strings.Join(text, "\n")}
			bible, _, err := fake.Storyboarder{}.ExtractCharacterBible(context.Background(), ports.CharacterBibleRequest{Chapter: ch})
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := fake.Storyboarder{}.WriteLayout(context.Background(), ports.LayoutRequest{
				Chapter: ch, Bible: bible, ReadingDir: domain.ReadLTR, Style: domain.StyleBWManga,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := got.Validate(); err != nil {
				t.Error(err)
			}
			if v := domain.LintMangaChapter(got, bible); len(v) != 0 {
				t.Errorf("violations: %v", v)
			}
			if len(got.Panels()) != n {
				t.Errorf("%d panels for %d paragraphs", len(got.Panels()), n)
			}
		})
	}
}

func solid(t *testing.T, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 3))
	for i := range 24 {
		img.Set(i%8, i/8, c)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestComposerLaysPanelsInReadingOrder(t *testing.T) {
	red, blue := color.RGBA{R: 255, A: 255}, color.RGBA{B: 255, A: 255}
	request := func(dir domain.ReadingDir) ports.ComposeRequest {
		req := ports.ComposeRequest{Page: domain.MangaPage{PageNumber: 3, ReadingDir: dir}}
		for i, c := range []color.Color{red, blue, red, red} {
			id := fmt.Sprint("p", i)
			req.Page.Panels = append(req.Page.Panels, domain.MangaPanel{PanelID: id})
			req.Panels = append(req.Panels, ports.PanelImage{PanelID: id, Data: solid(t, c)})
		}
		req.Page.Panels[1].Balloons = []domain.Balloon{
			{Type: domain.BalloonSpeech, SpeakerID: "char-1", Text: "Да.", Order: 1},
			{Type: domain.BalloonSpeech, SpeakerID: "char-2", Text: "Нет.", Order: 2, Offscreen: true},
			{Type: domain.BalloonNarration, Text: "Утро.", Order: 3},
		}
		return req
	}
	for dir, wantTopRight := range map[domain.ReadingDir]color.RGBA{domain.ReadLTR: blue, domain.ReadRTL: red} {
		t.Run(string(dir), func(t *testing.T) {
			out, err := fake.Composer{}.Compose(context.Background(), request(dir))
			if err != nil {
				t.Fatal(err)
			}
			page, err := png.Decode(bytes.NewReader(out.Data))
			if err != nil {
				t.Fatal(err)
			}
			b := page.Bounds()
			if got := color.RGBAModel.Convert(page.At(b.Dx()*3/4, b.Dy()/3)); got != wantTopRight {
				t.Errorf("top right panel is %v, want %v", got, wantTopRight)
			}
			var layout struct {
				PageNumber int `json:"page_number"`
				Balloons   []struct {
					PanelID string `json:"panel_id"`
					Text    string `json:"text"`
					Tail    bool   `json:"tail"`
				} `json:"balloons"`
			}
			if err := json.Unmarshal(out.BalloonsLayout, &layout); err != nil {
				t.Fatal(err)
			}
			if layout.PageNumber != 3 || len(layout.Balloons) != 3 || layout.Balloons[0].Text != "Да." || layout.Balloons[0].PanelID != "p1" {
				t.Fatalf("layout %+v", layout)
			}
			if !layout.Balloons[0].Tail || layout.Balloons[1].Tail || layout.Balloons[2].Tail {
				t.Errorf("only the speaker in the panel gets a tail: %+v", layout.Balloons)
			}
			again, err := fake.Composer{}.Compose(context.Background(), request(dir))
			if err != nil || !bytes.Equal(out.Data, again.Data) {
				t.Errorf("the same request gave another page: %v", err)
			}
		})
	}
}

func TestComposerRefusesBadPanels(t *testing.T) {
	page := domain.MangaPage{Panels: []domain.MangaPanel{{PanelID: "a"}}}
	for name, req := range map[string]ports.ComposeRequest{
		"no picture":    {Page: page},
		"not a picture": {Page: page, Panels: []ports.PanelImage{{PanelID: "a", Data: []byte("text")}}},
	} {
		if _, err := (fake.Composer{}).Compose(context.Background(), req); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
