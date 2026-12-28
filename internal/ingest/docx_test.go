package ingest

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"rm2video/internal/domain"
)

const (
	docHead = `<?xml version="1.0" encoding="UTF-8"?><w:document
 xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"
 xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"
 xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"
 xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006"
 xmlns:v="urn:schemas-microsoft-com:vml"><w:body>`
	docTail  = `</w:body></w:document>`
	relsHead = `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	relsTail = `</Relationships>`
)

func para(text string) string { return `<w:p><w:r><w:t>` + text + `</w:t></w:r></w:p>` }

func styledPara(style, text string) string {
	return `<w:p><w:pPr><w:pStyle w:val="` + style + `"/></w:pPr><w:r><w:t>` + text + `</w:t></w:r></w:p>`
}

func drawing(relID string) string {
	return `<w:r><w:drawing><a:blip r:embed="` + relID + `"/></w:drawing></w:r>`
}

func rel(id, target, extra string) string {
	return `<Relationship Id="` + id + `" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="` + target + `"` + extra + `/>`
}

// tinyPNG is a synthetic picture; different shades give different bytes.
func tinyPNG(t *testing.T, shade uint8) string {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 2, 2))
	img.SetGray(0, 0, color.Gray{Y: shade})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func docx(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range parts {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func body(s string) map[string]string { return map[string]string{documentPart: docHead + s + docTail} }

func TestParseDocxParagraphs(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
	}{
		{"runs are joined", `<w:p><w:r><w:t>Аки </w:t></w:r><w:r><w:t>ждёт.</w:t></w:r></w:p>`, []string{"Аки ждёт."}},
		{"tabs and breaks", `<w:p><w:r><w:t>а</w:t><w:tab/><w:t>б</w:t><w:br/><w:t>в</w:t><w:cr/><w:t>г</w:t></w:r></w:p>`, []string{"а\tб\nв\nг"}},
		{"tab stops are not tabs", `<w:p><w:pPr><w:tabs><w:tab w:val="left"/></w:tabs></w:pPr><w:r><w:t>а</w:t></w:r></w:p>`, []string{"а"}},
		{"empty paragraphs are kept", `<w:p/>` + para("а") + `<w:p></w:p>`, []string{"", "а", ""}},
		{"space between elements is not text", "<w:p>\n  <w:r>\n <w:t>а</w:t>\n</w:r></w:p>", []string{"а"}},
		{"deleted text", `<w:p><w:del><w:r><w:delText>нет</w:delText></w:r></w:del><w:r><w:t>да</w:t></w:r></w:p>`, []string{"да"}},
		{"moved text is read once", `<w:p><w:moveFrom><w:r><w:t>раз</w:t></w:r></w:moveFrom><w:moveTo><w:r><w:t>раз</w:t></w:r></w:moveTo></w:p>`, []string{"раз"}},
		{
			"text box, without its fallback copy",
			`<w:p><w:r><w:t>до </w:t></w:r><mc:AlternateContent><mc:Choice>` + para("в рамке") +
				`</mc:Choice><mc:Fallback>` + para("в рамке") + `</mc:Fallback></mc:AlternateContent><w:r><w:t>после</w:t></w:r></w:p>`,
			[]string{"в рамке", "до после"},
		},
		{"table cells", `<w:tbl><w:tr><w:tc>` + para("а") + `</w:tc><w:tc>` + para("б") + `</w:tc></w:tr></w:tbl>`, []string{"а", "б"}},
		{"entities", para("&lt;Рен&gt; &amp; Аки"), []string{"<Рен> & Аки"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseDocx("p", docx(t, body(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(doc.Paragraphs, tc.want) {
				t.Errorf("got %q, want %q", doc.Paragraphs, tc.want)
			}
		})
	}
}

func TestParseDocxChapters(t *testing.T) {
	// A Russian Word: the ids say nothing, the names do.
	const styles = `<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
<w:style w:styleId="1"><w:name w:val="heading 1"/></w:style><w:style w:styleId="2"><w:name w:val="heading 2"/></w:style>
<w:style w:styleId="11"><w:name w:val="toc 1"/></w:style></w:styles>`
	type chapter struct {
		index       int
		title, text string
	}
	tests := []struct {
		name   string
		body   string
		styles string
		want   []chapter
	}{
		{
			"headings by text", para("Предисловие.") + para("Глава 1. Утро") + para("Аки встала.") + para("Глава 2") + para("Рен ушёл."), "",
			[]chapter{{0, "Пролог", "Предисловие."}, {1, "Глава 1. Утро", "Аки встала."}, {2, "Глава 2", "Рен ушёл."}},
		},
		{"no headings", para("Аки встала.") + para("Рен ушёл."), "", []chapter{{1, "", "Аки встала.\nРен ушёл."}}},
		{
			"headings by style id", styledPara("Heading1", "Утро") + para("Аки встала.") + styledPara("Heading1", "Вечер") + para("Рен ушёл."), "",
			[]chapter{{1, "Утро", "Аки встала."}, {2, "Вечер", "Рен ушёл."}},
		},
		{
			"headings by style name, other levels stay text",
			styledPara("1", "Утро") + styledPara("2", "Дом") + para("Аки встала.") + styledPara("1", " "), styles,
			[]chapter{{1, "Утро", "Дом\nАки встала."}},
		},
		{
			"headings by text win over the style of the title", styledPara("1", "Моя книга") + para("Глава 1") + para("Аки встала."), styles,
			[]chapter{{0, "Пролог", "Моя книга"}, {1, "Глава 1", "Аки встала."}},
		},
		{
			"table of contents is dropped", styledPara("11", "Глава 1 ... 3") + styledPara("1", "Глава 1") + para("Аки встала."), styles,
			[]chapter{{1, "Глава 1", "Аки встала."}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts := body(tc.body)
			if tc.styles != "" {
				parts[stylesPart] = tc.styles
			}
			doc, err := ParseDocx("p", docx(t, parts))
			if err != nil {
				t.Fatal(err)
			}
			var got []chapter
			for _, c := range doc.Chapters {
				got = append(got, chapter{c.Index, c.Title, c.Text})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestParseDocxIllustrations(t *testing.T) {
	first, second := tinyPNG(t, 10), tinyPNG(t, 200)
	parts := body(`<w:p>` + drawing("cover") + `</w:p>` + // before any text: chapter 0
		para("Глава 1") +
		`<w:p><w:r><w:t>Аки у окна.</w:t></w:r>` + drawing("aki") + `</w:p>` +
		para("Глава 2") +
		`<w:p><w:r><w:pict><v:imagedata r:id="copy"/></w:pict></w:r></w:p>` + // the same bytes from another part
		para("Рен ушёл.") +
		`<w:p>` + drawing("aki") + drawing("web") + drawing("gone") + drawing("emf") + drawing("unknown") + `</w:p>`)
	parts[relsPart] = relsHead +
		rel("cover", "media/image1.png", "") + rel("aki", "/word/media/image2.png", "") + rel("copy", "media/image3.png", "") +
		rel("web", "https://example.com/a.png", ` TargetMode="External"`) + rel("gone", "media/none.png", "") +
		rel("emf", "media/image4.emf", "") + relsTail
	parts["word/media/image1.png"] = first
	parts["word/media/image2.png"] = second
	parts["word/media/image3.png"] = second
	parts["word/media/image4.emf"] = "not a picture"

	doc, err := ParseDocx("p", docx(t, parts))
	if err != nil {
		t.Fatal(err)
	}
	if doc.SkippedImages != 2 { // gone and emf; an external link is not ours to use
		t.Errorf("skipped %d, want 2", doc.SkippedImages)
	}
	if len(doc.Illustrations) != 2 {
		t.Fatalf("got %d illustrations, want 2", len(doc.Illustrations))
	}
	cover, aki := doc.Illustrations[0], doc.Illustrations[1]
	if cover.ID != "ill-001" || cover.ContentType != "image/png" || string(cover.Data) != first || len(cover.SHA256) != 64 {
		t.Errorf("cover: %+v", cover)
	}
	if want := []domain.IllustrationAnchor{{Paragraph: 0, Chapter: 0}}; !reflect.DeepEqual(cover.Anchors, want) {
		t.Errorf("cover anchors %+v", cover.Anchors)
	}
	want := []domain.IllustrationAnchor{
		{Paragraph: 2, Chapter: 1, Near: "Глава 1\nАки у окна."},
		{Paragraph: 4, Chapter: 2, Near: "Глава 2\n\nРен ушёл."},
		{Paragraph: 6, Chapter: 2, Near: "Рен ушёл."},
	}
	if !reflect.DeepEqual(aki.Anchors, want) {
		t.Errorf("anchors\ngot  %+v\nwant %+v", aki.Anchors, want)
	}
}

// A picture belongs to the chapter it stands in, and text of the neighboring
// chapters says nothing about it.
func TestParseDocxKeepsAnchorsInsideTheirChapter(t *testing.T) {
	run := func(text string) string { return `<w:r><w:t>` + text + `</w:t></w:r>` }
	const br = `<w:r><w:br/></w:r>`
	pic := drawing("a")
	tests := []struct {
		name    string
		body    string
		chapter int
		near    string
	}{
		{
			"heading in the next paragraph",
			para("Глава 1") + para("Аки ждёт.") + `<w:p>` + pic + `</w:p>` + para("Глава 2. Рен и Юна") + para("Рен ушёл."),
			1, "Аки ждёт.",
		},
		{
			"heading after a break in the same paragraph",
			para("Глава 1") + para("Аки ждёт.") + `<w:p>` + pic + br + run("Глава 2. Рен и Юна") + `</w:p>` + para("Рен ушёл."),
			1, "Аки ждёт.",
		},
		{
			"picture after the heading in the same paragraph",
			para("Глава 1") + para("Аки ждёт.") + `<w:p>` + run("Аки спит.") + br + run("Глава 2. Рен") + br + pic + `</w:p>` + para("Юна ушла."),
			2, "Глава 2. Рен\n\nЮна ушла.",
		},
		{
			"heading after a break in the next paragraph",
			para("Глава 1") + `<w:p>` + pic + `</w:p>` + `<w:p>` + run("Аки спит.") + br + run("Глава 2. Рен") + `</w:p>`,
			1, "Глава 1\n\nАки спит.",
		},
		{
			"heading after a break in the previous paragraph",
			para("Глава 1") + `<w:p>` + run("Аки спит.") + br + run("Глава 2. Рен") + `</w:p>` + `<w:p/><w:p>` + pic + `</w:p>` + para("Глава 3. Юна"),
			2, "Глава 2. Рен",
		},
		{
			"picture inside the line of a heading",
			para("Аки ждёт.") + `<w:p>` + pic + run("Глава 1. Рен") + `</w:p>` + para("Рен ушёл."),
			1, "Глава 1. Рен\nРен ушёл.",
		},
		{
			"headings by style",
			styledPara("Heading1", "Утро") + para("Аки ждёт.") + `<w:p>` + pic + `</w:p>` + styledPara("Heading1", "Рен"),
			1, "Аки ждёт.",
		},
		{
			"no headings",
			para("Аки ждёт.") + `<w:p/><w:p>` + pic + `</w:p><w:p/>` + para("Рен ушёл."),
			1, "Аки ждёт.\n\nРен ушёл.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parts := body(tc.body)
			parts[relsPart] = relsHead + rel("a", "media/a.png", "") + relsTail
			parts["word/media/a.png"] = tinyPNG(t, 1)
			doc, err := ParseDocx("p", docx(t, parts))
			if err != nil {
				t.Fatal(err)
			}
			if len(doc.Illustrations) != 1 || len(doc.Illustrations[0].Anchors) != 1 {
				t.Fatalf("illustrations %+v", doc.Illustrations)
			}
			if a := doc.Illustrations[0].Anchors[0]; a.Chapter != tc.chapter || a.Near != tc.near {
				t.Errorf("chapter %d, near %q; want %d, %q", a.Chapter, a.Near, tc.chapter, tc.near)
			}
		})
	}
}

// Millions of empty paragraphs deflate to a few kilobytes.
func TestParseDocxRefusesTooManyParagraphs(t *testing.T) {
	if _, err := ParseDocx("p", docx(t, body(strings.Repeat(`<w:p/>`, 1_000_000)))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("want ErrTooLarge, got %v", err)
	}

	// The refusal comes at the limit, not after everything is in memory.
	const limit = 1000
	raw := []byte(docHead + strings.Repeat(`<w:p/>`, 1_000_000) + docTail)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := parseBody(raw, limit)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("want ErrTooLarge, got %v", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
		t.Errorf("%d bytes allocated for %d paragraphs", got, limit)
	}
	if paras, err := parseBody([]byte(docHead+strings.Repeat(`<w:p/>`, limit)+docTail), limit); err != nil || len(paras) != limit {
		t.Errorf("%d paragraphs, %v", len(paras), err)
	}
}

func TestParseDocxSkipsADamagedPicture(t *testing.T) {
	good, bad := tinyPNG(t, 1), tinyPNG(t, 2)
	parts := body(para("Аки ждёт.") + `<w:p>` + drawing("bad") + drawing("good") + `</w:p>`)
	parts[relsPart] = relsHead + rel("good", "media/good.png", "") + rel("bad", "media/bad.png", "") + relsTail
	parts["word/media/good.png"], parts["word/media/bad.png"] = good, bad
	sum := binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte(bad)))
	wrong := []byte{sum[0] ^ 1, sum[1], sum[2], sum[3]}
	data := bytes.ReplaceAll(docx(t, parts), sum, wrong)

	doc, err := ParseDocx("p", data)
	if err != nil {
		t.Fatal(err)
	}
	if doc.SkippedImages != 1 || len(doc.Illustrations) != 1 || string(doc.Illustrations[0].Data) != good {
		t.Errorf("%d skipped, %d illustrations", doc.SkippedImages, len(doc.Illustrations))
	}
	if len(doc.Chapters) != 1 || doc.Chapters[0].Text != "Аки ждёт." {
		t.Errorf("chapters %+v", doc.Chapters)
	}

	// What a damaged picture unpacks to still counts against the total.
	tight := defaultLimits
	tight.total = int64(len(parts[documentPart]) + len(parts[relsPart]) + len(bad) - 1)
	if _, err := parseDocx("p", data, tight); !errors.Is(err, ErrTooLarge) {
		t.Errorf("want ErrTooLarge, got %v", err)
	}
	// Damaged text is not something to do without.
	sum = binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte(parts[documentPart])))
	wrong = []byte{sum[0] ^ 1, sum[1], sum[2], sum[3]}
	if _, err := ParseDocx("p", bytes.ReplaceAll(docx(t, parts), sum, wrong)); !errors.Is(err, ErrNotDocx) {
		t.Errorf("want ErrNotDocx, got %v", err)
	}
}

func TestParseDocxRefusesBadFiles(t *testing.T) {
	small := archiveLimits{xmlPart: 2000, image: 100, total: 2500, pixels: 100, paragraphs: 10}
	picture := func(data string) map[string]string {
		parts := body(`<w:p>` + drawing("a") + `</w:p>`)
		parts[relsPart] = relsHead + rel("a", "media/a.png", "") + relsTail
		parts["word/media/a.png"] = data
		return parts
	}
	bigText := body(para(strings.Repeat("a", 5000)))
	manyParts := body(para(strings.Repeat("a", 900)))
	manyParts[stylesPart] = "<styles>" + strings.Repeat(" ", 1800) + "</styles>"
	refused := body(`<w:p>` + drawing("a") + drawing("b") + drawing("c") + `</w:p>`)
	refused[relsPart] = relsHead + rel("a", "media/a.png", "") + rel("b", "media/b.png", "") + rel("c", "media/c.png", "") + relsTail
	for _, name := range []string{"a", "b", "c"} {
		refused["word/media/"+name+".png"] = strings.Repeat("0", 5000)
	}
	small.total = int64(len(refused[documentPart]) + len(refused[relsPart]) + 250) // each refusal costs 101
	tests := []struct {
		name string
		data []byte
		want error
	}{
		{"not a zip", []byte("plain text"), ErrNotDocx},
		{"a zip without a document", docx(t, map[string]string{"a.txt": "a"}), ErrNotDocx},
		{"broken xml", docx(t, map[string]string{documentPart: docHead + "<w:p>"}), ErrNotDocx},
		{"oversized text", docx(t, bigText), ErrTooLarge},
		{"refused pictures count against the total", docx(t, refused), ErrTooLarge},
		{"oversized in total", docx(t, manyParts), ErrTooLarge},
		{"too many paragraphs", docx(t, body(strings.Repeat(`<w:p/>`, 11))), ErrTooLarge},
		{"too many nested paragraphs", docx(t, body(strings.Repeat(`<w:p>`, 11)+strings.Repeat(`</w:p>`, 11))), ErrTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDocx("p", tc.data, small); !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
		})
	}

	// One unusable picture does not cost the reader the whole document.
	fewPixels := small
	fewPixels.pixels = 3 // the picture has four
	for name, tc := range map[string]struct {
		data   string
		limits archiveLimits
	}{
		"too many pixels": {tinyPNG(t, 1), fewPixels},
		"too many bytes":  {tinyPNG(t, 1) + strings.Repeat("0", 200), small},
	} {
		doc, err := parseDocx("p", docx(t, picture(tc.data)), tc.limits)
		if err != nil || doc.SkippedImages != 1 || len(doc.Illustrations) != 0 || len(doc.Chapters) != 1 {
			t.Errorf("%s: %+v, %v", name, doc, err)
		}
	}
}

// A file of a few kilobytes used to unpack into a gigabyte: every insertion
// of a picture copied the megabyte of text around it.
func TestParseDocxBoundsAnchors(t *testing.T) {
	const insertions = 5000
	long := strings.Repeat("слово ", 100_000)
	parts := body(para(long) + `<w:p>` + strings.Repeat(drawing("a"), insertions) + `</w:p>` + strings.Repeat(`<w:p/>`, 20_000) +
		strings.Repeat(`<w:p>`+drawing("b")+`</w:p>`, insertions) + strings.Repeat(`<w:p/>`, 20_000) + para(long))
	parts[relsPart] = relsHead + rel("a", "media/a.png", "") + rel("b", "media/b.png", "") + relsTail
	parts["word/media/a.png"], parts["word/media/b.png"] = tinyPNG(t, 1), tinyPNG(t, 2)

	start := time.Now()
	doc, err := ParseDocx("p", docx(t, parts))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 20*time.Second { // far above the race detector's pace, far below a quadratic one
		t.Errorf("parsing took %v", took)
	}
	if len(doc.Illustrations) != 2 {
		t.Fatalf("%d illustrations, want 2", len(doc.Illustrations))
	}
	anchors, size := 0, 0
	for _, ill := range doc.Illustrations {
		for _, a := range ill.Anchors {
			anchors++
			size += len(a.Near)
		}
	}
	if anchors == 0 || anchors > 100 || size > 1<<20 {
		t.Errorf("%d anchors with %d bytes of text", anchors, size)
	}
	if doc.DroppedAnchors != 2*insertions-anchors || doc.SkippedImages != 0 {
		t.Errorf("%d anchors kept, %d dropped, %d pictures skipped", anchors, doc.DroppedAnchors, doc.SkippedImages)
	}
}

func TestParseDocxBoundsAnchorsOfAllPictures(t *testing.T) {
	const pictures = maxAnchors/maxAnchorsPerImage + 10
	var doc, rels strings.Builder
	parts := map[string]string{}
	for i := range pictures {
		id := fmt.Sprint("r", i)
		doc.WriteString(`<w:p>` + strings.Repeat(drawing(id), maxAnchorsPerImage) + `</w:p>`)
		rels.WriteString(rel(id, "media/"+id+".png", ""))
		img := image.NewGray(image.Rect(0, 0, i+1, 1))
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		parts["word/media/"+id+".png"] = buf.String()
	}
	parts[documentPart], parts[relsPart] = docHead+doc.String()+docTail, relsHead+rels.String()+relsTail
	got, err := ParseDocx("p", docx(t, parts))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Illustrations) != maxAnchors/maxAnchorsPerImage || got.DroppedAnchors != 10*maxAnchorsPerImage {
		t.Errorf("%d illustrations, %d insertions dropped", len(got.Illustrations), got.DroppedAnchors)
	}
}

func TestTextAroundAPicture(t *testing.T) {
	word := strings.Repeat("я", 50) + " " // 51 runes, so a cut falls inside one
	paras := []string{"Рентген " + strings.Repeat(word, 20), " ", "до после", strings.Repeat(word, 20), "", "конец"}
	around := surroundings{text: strings.Join(paras, "\n")}
	for i, at := 0, 0; i < len(paras); i++ {
		around.starts = append(around.starts, at)
		at += len(paras[i]) + 1
	}
	if _, got := around.at(0, 0); !strings.HasPrefix(got, "Рентген") {
		t.Errorf("got %q", got)
	}
	_, got := around.at(2, len("до "))
	if !strings.HasPrefix(got, "яя") || !strings.Contains(got, "\nдо после\n") {
		t.Errorf("got %q", got)
	}
	if n := utf8.RuneCountInString(got); n > 2*nearRunes || n < nearRunes {
		t.Errorf("%d runes", n)
	}
	for _, w := range strings.Fields(got) {
		if n := utf8.RuneCountInString(w); n != 50 && w != "до" && w != "после" {
			t.Errorf("a word is cut to %d letters", n)
		}
	}
	if _, got := around.at(3, len(paras[3])); !strings.HasSuffix(got, "яя \nконец") { // the neighbor of the last call is now the paragraph itself
		t.Errorf("got %q", got)
	}
	if _, got := around.at(5, 0); !strings.HasSuffix(got, "яя\nконец") {
		t.Errorf("got %q", got)
	}
	if got := firstRunes("Рентген", 3) + lastRunes("Рентген", 3); got != "" {
		t.Errorf("part of a word is left: %q", got)
	}
	if got := firstRunes("Рен, тген", 3) + lastRunes("Рен", 3); got != "РенРен" {
		t.Errorf("got %q", got)
	}
}
