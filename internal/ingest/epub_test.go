package ingest

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"rm2video/internal/domain"
)

// file is one entry of a synthetic archive; a slice keeps their order.
type file struct{ name, data string }

func zipped(t *testing.T, files ...file) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func container(opf string) file {
	return file{containerPart, `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
<rootfiles><rootfile full-path="` + opf + `" media-type="application/oebps-package+xml"/></rootfiles></container>`}
}

func opfXML(manifest, spine string) string {
	return `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0"><manifest>` +
		manifest + `</manifest><spine>` + spine + `</spine></package>`
}

func item(id, href string) string {
	return `<item id="` + id + `" href="` + href + `" media-type="application/xhtml+xml"/>`
}

func xhtml(title, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE html><html xmlns="http://www.w3.org/1999/xhtml" xmlns:xlink="http://www.w3.org/1999/xlink"><head><title>` +
		title + `</title><style>p { color: red }</style></head><body>` + body + `</body></html>`
}

// book is an epub of one chapter per body, with extra files.
func book(t *testing.T, bodies []string, extra ...file) []byte {
	t.Helper()
	var manifest, spine string
	files := []file{{"mimetype", "application/epub+zip"}, container("OEBPS/content.opf")}
	for i, b := range bodies {
		id := fmt.Sprintf("c%d", i+1)
		manifest += item(id, "text/"+id+".xhtml")
		spine += `<itemref idref="` + id + `"/>`
		files = append(files, file{"OEBPS/text/" + id + ".xhtml", xhtml("", b)})
	}
	files = append(files, file{"OEBPS/content.opf", opfXML(manifest, spine)})
	return zipped(t, append(files, extra...)...)
}

func TestParseEpubFollowsTheSpine(t *testing.T) {
	type chapter struct {
		index       int
		title, text string
	}
	files := []file{
		{"b/a.xhtml", xhtml("Конец", "<p>Рен ушёл.</p>")},
		{"b/z z.xhtml", xhtml("", "<h2> Утро\n<i>дня</i> </h2><p>Аки встала.</p>")},
		{"b/note.xhtml", xhtml("Сноска", "<p>Сноска.</p>")},
		{"b/cover.svg", "<svg/>"},
	}
	manifest := item("a", "a.xhtml") + item("n", "note.xhtml") + item("z", "z%20z.xhtml#top") +
		`<item id="s" href="cover.svg" media-type="image/svg+xml"/>`
	first, last := chapter{1, "Утро дня", "Утро дня\nАки встала."}, chapter{2, "Конец", "Рен ушёл."}
	tests := []struct {
		name, spine string
		want        []chapter
	}{
		{"spine order, not manifest or names", `<itemref idref="z"/><itemref idref="a"/>`, []chapter{first, last}},
		{"non-linear is left out", `<itemref idref="z"/><itemref idref="n" linear="no"/><itemref idref="a" linear="yes"/>`, []chapter{first, last}},
		{"only non-linear", `<itemref idref="n" linear="no"/>`, []chapter{{1, "Сноска", "Сноска."}}},
		{"a picture and a repeat are not chapters", `<itemref idref="s"/><itemref idref="z"/><itemref idref="z"/><itemref idref="a"/>`, []chapter{first, last}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			all := append([]file{container("b/book.opf"), {"b/book.opf", opfXML(manifest, tc.spine)}}, files...)
			doc, err := ParseEpub("p", zipped(t, all...))
			if err != nil {
				t.Fatal(err)
			}
			var got []chapter
			for _, ch := range doc.Chapters {
				got = append(got, chapter{ch.Index, ch.Title, ch.Text})
				if ch.ID != fmt.Sprintf("p-ch%03d", ch.Index) {
					t.Errorf("chapter id %q", ch.ID)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseEpubCleansXHTML(t *testing.T) {
	tests := []struct {
		name, body string
		want       []string
	}{
		{"nested inline tags", `<p>Аки <b>очень <i>ждёт</i></b>.</p>`, []string{"Аки очень ждёт."}},
		{"script and style", `<p>а<script>var x = 1;</script></p><style>p{}</style><p>б</p>`, []string{"а", "б"}},
		{"entities", `<p>&laquo;Рен&raquo;&nbsp;&mdash; &#1040;&amp;&lt;</p>`, []string{"«Рен» — А&<"}},
		{"white space", "<p>\n  а \t\n б  </p>\n\n<p> </p><p/>", []string{"а б"}},
		{"soft hyphens", "<p>опоз\u00adдала</p>", []string{"опоздала"}},
		{"line breaks", `<p><br/>а <br/> <br> б<br/></p>`, []string{"а\nб"}},
		{"blocks", `<h1>1</h1><ul><li>2</li><li>3</li></ul><blockquote>4<p>5</p>6</blockquote><dl><dt>7</dt><dd>8</dd></dl><div>9<div>10</div></div>`,
			[]string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}},
		{"pre keeps its lines", "<pre>а  б\nв</pre>", []string{"а б\nв"}},
		{"text without a block", `просто <em>текст</em><p>а</p>хвост`, []string{"просто текст", "а", "хвост"}},
		{"labels of a drawing", `<p>а</p><svg><title>т</title><text>схема</text></svg>`, []string{"а"}},
		{"sloppy html", `<P class=x>а<BR>б</P>`, []string{"а\nб"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseEpub("p", book(t, []string{tc.body}))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(doc.Paragraphs, tc.want) {
				t.Errorf("got %q, want %q", doc.Paragraphs, tc.want)
			}
			if want := strings.Join(tc.want, "\n"); doc.Chapters[0].Text != want {
				t.Errorf("chapter %q, want %q", doc.Chapters[0].Text, want)
			}
		})
	}
}

func TestParseEpubForgivesMarkup(t *testing.T) {
	const win = "\xc0\xea\xe8 \x97 \xab\xb8\xe6\xbb \xb9 5" // Аки — «ёж» № 5
	doc := func(encoding, body string) string {
		return `<?xml version="1.0" encoding="` + encoding + `"?><html><body>` + body + `</body></html>`
	}
	tests := []struct {
		name, xhtml string
		want        []string
	}{
		{"stray inline tag", doc("utf-8", "<p>а</i>б</p><p>в</p>"), []string{"аб", "в"}},
		{"stray block tag", doc("utf-8", "<p>а</p></div><p>б</p>"), []string{"а", "б"}},
		{"stray tag at the end", doc("utf-8", "<p>а</p>") + "</div>", []string{"а"}},
		{"crossed tags", doc("utf-8", "<p>а<b>б<i>в</b>г</i></p><p>д</p>"), []string{"абвг", "д"}},
		{"tags left open", "<html><body><div><p>а<p>б<b>в", []string{"а", "бв"}},
		{"many paragraphs left open", doc("utf-8", strings.Repeat("<p>а", 1500)), slices.Repeat([]string{"а"}, 1500)},
		{"dashes in a comment", doc("utf-8", "<p>а<!-- x -- <p>y</p> -->б</p>"), []string{"аб"}},
		{"comment in CDATA is text", doc("utf-8", "<p><![CDATA[а <!-- б -->]]></p>"), []string{"а <!-- б -->"}},
		{"title left open", "<html><head><title>т<body><p>а</p></body></html>", []string{"а"}},
		{"UTF8", doc("UTF8", "<p>а</p>"), []string{"а"}},
		{"us-ascii", doc("us-ascii", "<p>&#1040;</p>"), []string{"А"}},
		{"ASCII", doc("ASCII", "<p>a</p>"), []string{"a"}},
		{"windows-1251", doc("windows-1251", "<p>"+win+"</p>"), []string{"Аки — «ёж» № 5"}},
		{"CP1251", doc("CP1251", "<p>"+win+"</p>"), []string{"Аки — «ёж» № 5"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEpub("p", zipped(t, container("book.opf"),
				file{"book.opf", opfXML(item("a", "a.xhtml"), `<itemref idref="a"/>`)}, file{"a.xhtml", tc.xhtml}))
			if err != nil || got.Damaged != nil {
				t.Fatalf("%v, damaged %v", err, got.Damaged)
			}
			if !slices.Equal(got.Paragraphs, tc.want) {
				t.Errorf("got %q, want %q", got.Paragraphs, tc.want)
			}
		})
	}
}

// One bad chapter costs that chapter, not the book.
func TestParseEpubKeepsGoingAfterADamagedChapter(t *testing.T) {
	twice := `<?xml version="1.0" encoding="cp1251"?>`
	for name, bad := range map[string]string{
		"syntax":            `<html><body><p>До.</p><p>1 < 2</p><p>После.</p>`,
		"unknown encoding":  `<html><body><p>До.</p><?xml version="1.0" encoding="koi8-r"?><p>После.</p>`,
		"encoding repeated": `<html><body><p>До.</p>` + twice + twice + `<p>x</p>`,
		"unclosed comment":  `<html><body><p>До.</p><!-- <p>После.</p>`,
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := ParseEpub("p", zipped(t, container("book.opf"),
				file{"book.opf", opfXML(item("a", "a.xhtml")+item("b", "b.xhtml"), `<itemref idref="a"/><itemref idref="b"/>`)},
				file{"a.xhtml", bad}, file{"b.xhtml", xhtml("", "<p>Рен.</p>")}))
			if err != nil {
				t.Fatal(err)
			}
			if len(doc.Damaged) != 1 || !errors.Is(doc.Damaged[1], ErrNotEpub) || !strings.Contains(doc.Damaged[1].Error(), "a.xhtml") {
				t.Errorf("damaged %v", doc.Damaged)
			}
			if len(doc.Chapters) != 2 || !strings.HasPrefix(doc.Chapters[0].Text, "До.") || strings.Contains(doc.Chapters[0].Text, "После") || doc.Chapters[1].Text != "Рен." {
				t.Errorf("chapters %+v", doc.Chapters)
			}
		})
	}
}

func TestParseEpubDoesNotExpandDeclaredEntities(t *testing.T) {
	const dtd = `<!DOCTYPE html [<!ENTITY a "ха"><!ENTITY b "&a;&a;&a;&a;"><!ENTITY f SYSTEM "file:///etc/passwd">]>`
	doc, err := ParseEpub("p", zipped(t, container("book.opf"), file{"book.opf", opfXML(item("a", "a.xhtml"), `<itemref idref="a"/>`)},
		file{"a.xhtml", dtd + `<html><body><p>Рен &b;&f;</p></body></html>`}))
	if err != nil || !slices.Equal(doc.Paragraphs, []string{"Рен &b;&f;"}) {
		t.Errorf("%q, %v", doc.Paragraphs, err)
	}
}

func TestParseEpubIllustrations(t *testing.T) {
	first, second := tinyPNG(t, 1), tinyPNG(t, 2)
	data := book(t, []string{
		`<div><img src="../images/a.png"/></div>`, // a cover, no text
		`<p>Рен ждал.</p><p>Вот <img src="../images/deep/copy%20of%20a.png" alt=""/> Аки.</p>` +
			`<svg><image xlink:href="../images/b.png"/></svg><p>Конец.</p>`,
		``,
		`<p>Рен.<image href="../images/b.png"/></p>`,
		``,
	},
		file{"OEBPS/images/a.png", first}, file{"OEBPS/images/deep/copy of a.png", first}, file{"OEBPS/images/b.png", second})
	doc, err := ParseEpub("p", data)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"", "Рен ждал.", "Вот Аки.", "", "Конец.", "Рен."}; !reflect.DeepEqual(doc.Paragraphs, want) {
		t.Fatalf("paragraphs %q", doc.Paragraphs)
	}
	if len(doc.Chapters) != 5 || len(doc.Illustrations) != 2 || doc.SkippedImages != 0 {
		t.Fatalf("%d chapters, %d illustrations, %d skipped", len(doc.Chapters), len(doc.Illustrations), doc.SkippedImages)
	}
	a, b := doc.Illustrations[0], doc.Illustrations[1]
	if a.ID != "ill-001" || b.ID != "ill-002" || a.ContentType != "image/png" || string(a.Data) != first || len(a.SHA256) != 64 {
		t.Errorf("illustrations %s %s %s", a.ID, a.ContentType, b.ID)
	}
	if want := []domain.IllustrationAnchor{
		{Paragraph: 0, Chapter: 1, Near: ""},
		{Paragraph: 2, Chapter: 2, Near: "Рен ждал.\nВот Аки.\nКонец."},
	}; !reflect.DeepEqual(a.Anchors, want) {
		t.Errorf("anchors %+v, want %+v", a.Anchors, want)
	}
	if want := []domain.IllustrationAnchor{
		{Paragraph: 3, Chapter: 2, Near: "Вот Аки.\n\nКонец."},
		{Paragraph: 5, Chapter: 4, Near: "Рен."}, // at the very end of the text, before an empty chapter
	}; !reflect.DeepEqual(b.Anchors, want) {
		t.Errorf("anchors %+v, want %+v", b.Anchors, want)
	}
}

func TestParseEpubSkipsUnusablePictures(t *testing.T) {
	good := tinyPNG(t, 1)
	tests := []struct {
		name, src string
		skipped   int
	}{
		{"http", "http://example.com/a.png", 0},
		{"https", "https://example.com/a.png", 0},
		{"no scheme", "//example.com/a.png", 0},
		{"data", "data:image/png;base64,AAAA", 0},
		{"missing", "none.png", 1},
		{"not a picture", "../images/text.png", 1},
		{"above the root", "../../../a.png", 1},
		{"encoded climb", "%2e%2e/%2e%2e/%2e%2e/a.png", 1},
		{"absolute", "/OEBPS/images/a.png", 1},
		{"backslashes", `..\images\a.png`, 1},
		{"bad encoding", "%zz.png", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := ParseEpub("p", book(t, []string{`<p>Рен<img src="` + tc.src + `"/></p>`},
				file{"OEBPS/images/a.png", good}, file{"a.png", good}, file{"OEBPS/images/text.png", "text"}))
			if err != nil {
				t.Fatal(err)
			}
			if len(doc.Illustrations) != 0 || doc.SkippedImages != tc.skipped {
				t.Errorf("%d illustrations, %d skipped, want %d", len(doc.Illustrations), doc.SkippedImages, tc.skipped)
			}
		})
	}
}

func TestParseEpubBoundsAnchors(t *testing.T) {
	doc, err := ParseEpub("p", book(t, []string{strings.Repeat(`<p><img src="a.png"/></p>`, maxAnchorsPerImage+3)},
		file{"OEBPS/text/a.png", tinyPNG(t, 1)}))
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Illustrations[0].Anchors) != maxAnchorsPerImage || doc.DroppedAnchors != 3 {
		t.Errorf("%d anchors, %d dropped", len(doc.Illustrations[0].Anchors), doc.DroppedAnchors)
	}
}

func TestParseEpubRefusesBadBooks(t *testing.T) {
	page := file{"a.xhtml", xhtml("", "<p>а</p>")}
	opf := func(manifest, spine string) file { return file{"book.opf", opfXML(manifest, spine)} }
	good := opf(item("a", "a.xhtml"), `<itemref idref="a"/>`)
	many := []file{container("book.opf"), good, page}
	for i := range maxEpubEntries {
		many = append(many, file{name: fmt.Sprintf("f%d", i)})
	}
	small := archiveLimits{xmlPart: 4000, image: 1000, total: 6000, pixels: 100, paragraphs: 10, items: 5, pictures: 5, depth: 20}
	bomb := strings.Repeat(" ", 1<<20)
	with := func(extra ...file) []byte {
		return zipped(t, append([]file{container("book.opf"), good, page}, extra...)...)
	}
	tests := []struct {
		name string
		data []byte
		want error
		text string // part of the message
	}{
		{"not a zip", []byte("text"), ErrNotEpub, ""},
		{"no container", zipped(t, good, page), ErrNotEpub, containerPart},
		{"broken container", zipped(t, file{containerPart, "<container><rootfiles>"}, good, page), ErrNotEpub, "parse " + containerPart},
		{"no rootfile", zipped(t, file{containerPart, "<container><rootfiles/></container>"}, good, page), ErrNotEpub, "names no rootfile"},
		{"rootfile is missing", zipped(t, container("none.opf"), page), ErrNotEpub, "no none.opf"},
		{"rootfile outside", zipped(t, container("../book.opf"), page), ErrNotEpub, "unsafe rootfile"},
		{"broken opf", zipped(t, container("book.opf"), file{"book.opf", "<package><manifest>"}), ErrNotEpub, "parse book.opf"},
		{"empty spine", zipped(t, container("book.opf"), opf(item("a", "a.xhtml"), ""), page), ErrNotEpub, "no XHTML documents"},
		{"unknown spine item", zipped(t, container("book.opf"), opf("", `<itemref idref="x"/>`), page), ErrNotEpub, "not in the manifest"},
		{"spine file is missing", zipped(t, container("book.opf"), good), ErrNotEpub, "no a.xhtml"},
		{"spine item outside", zipped(t, container("book.opf"), opf(item("a", "%2e%2e/a.xhtml"), `<itemref idref="a"/>`), page), ErrNotEpub, "inside the book"},
		{"spine item on the web", zipped(t, container("book.opf"), opf(item("a", "http://example.com/a"), `<itemref idref="a"/>`), page), ErrNotEpub, "outside the book"},
		{"climbing entry", with(file{name: "../x"}), ErrNotEpub, "unsafe path"},
		{"climbing inside", with(file{name: "a/../../x"}), ErrNotEpub, "unsafe path"},
		{"absolute entry", with(file{name: "/etc/x"}), ErrNotEpub, "unsafe path"},
		{"backslash entry", with(file{name: `a\x`}), ErrNotEpub, "unsafe path"},
		{"drive entry", with(file{name: "C:x"}), ErrNotEpub, "unsafe path"},
		{"too many entries", zipped(t, many...), ErrTooLarge, ""},
		{"part unpacks to too much", zipped(t, container("book.opf"), good, file{"a.xhtml", xhtml("", bomb)}), ErrTooLarge, "a.xhtml"},
		{"parts together unpack to too much", zipped(t, container("book.opf"),
			opf(item("a", "a.xhtml")+item("b", "b.xhtml"), `<itemref idref="a"/><itemref idref="b"/>`),
			file{"a.xhtml", xhtml("", bomb[:3000])}, file{"b.xhtml", xhtml("", bomb[:3000])}), ErrTooLarge, "b.xhtml"},
		{"too many paragraphs", zipped(t, container("book.opf"), good, file{"a.xhtml", xhtml("", strings.Repeat("<p>а</p>", 11))}), ErrTooLarge, "10 paragraphs"},
		{"too many paragraphs together", book(t, []string{strings.Repeat("<p>а</p>", 6), strings.Repeat("<p>а</p>", 6)}), ErrTooLarge, "10 paragraphs"},
		{"too many manifest items", zipped(t, container("book.opf"), opf(strings.Repeat(item("a", "a.xhtml"), 6), `<itemref idref="a"/>`), page),
			ErrTooLarge, "5 items in the manifest"},
		{"too many spine items", zipped(t, container("book.opf"), opf(item("a", "a.xhtml"), strings.Repeat(`<itemref idref="a"/>`, 6)), page),
			ErrTooLarge, "5 items in the spine"},
		{"too many pictures", book(t, []string{strings.Repeat(`<img src="x"/>`, 3), strings.Repeat(`<img src="data:x"/>`, 3)}), ErrTooLarge, "5 pictures"},
		{"xhtml too deep", book(t, []string{strings.Repeat("<b>", 21)}), ErrTooLarge, "20 deep"},
		{"opf too deep", zipped(t, container("book.opf"), file{"book.opf", strings.Repeat("<a>", 21)}, page), ErrTooLarge, "20 deep"},
		{"container too deep", zipped(t, file{containerPart, strings.Repeat("<a>", 21)}, good, page), ErrTooLarge, "20 deep"},
		{"too many attributes in the opf", zipped(t, container("book.opf"), file{"book.opf", "<package" + strings.Repeat(` a=""`, maxAttrs/2+1) + "/>"}),
			ErrTooLarge, "attributes"},
	}
	if _, err := parseEpub("p", with(), small); err != nil {
		t.Fatalf("a good book: %v", err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseEpub("p", tc.data, small)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Errorf("want %v with %q, got %v", tc.want, tc.text, err)
			}
		})
	}
}

// "a <b" in the text looks like a tag with every word after it an attribute.
// That spoils its chapter, not the book.
func TestParseEpubTooManyAttributesDamageOneChapter(t *testing.T) {
	doc, err := ParseEpub("p", book(t, []string{"<p>до</p><p>a <b" + strings.Repeat(" слово", maxAttrs+1) + "</p>", "<p>дальше</p>"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Damaged) != 1 || !errors.Is(doc.Damaged[1], ErrTooLarge) || !strings.Contains(doc.Damaged[1].Error(), "attributes") {
		t.Errorf("damaged %v", doc.Damaged)
	}
	if len(doc.Chapters) != 2 || !strings.HasPrefix(doc.Chapters[0].Text, "до") || doc.Chapters[1].Text != "дальше" {
		t.Errorf("chapters %+v", doc.Chapters)
	}
}

// A picture over its own limit is skipped, like in a .docx.
func TestParseEpubSkipsTooLargePictures(t *testing.T) {
	pic := tinyPNG(t, 1)
	data := book(t, []string{`<p>Рен<img src="a.png"/></p>`}, file{"OEBPS/text/a.png", pic})
	bytesLimit, pixelLimit := defaultLimits, defaultLimits
	bytesLimit.image, pixelLimit.pixels = int64(len(pic))-1, 3
	for name, limits := range map[string]archiveLimits{"bytes": bytesLimit, "pixels": pixelLimit} {
		doc, err := parseEpub("p", data, limits)
		if err != nil || doc.SkippedImages != 1 || len(doc.Illustrations) != 0 {
			t.Errorf("%s: %d skipped, %v", name, doc.SkippedImages, err)
		}
	}
}

func TestParseFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"a.txt", []byte("Аки ждёт."), "Аки ждёт."},
		{"a.EPUB", book(t, []string{"<p>Аки ждёт.</p>"}), "Аки ждёт."},
		{"a.Docx", docx(t, body(para("Аки ждёт."))), "Аки ждёт."},
	} {
		doc, err := ParseFile("p", tc.name, tc.data)
		if err != nil || len(doc.Chapters) != 1 || doc.Chapters[0].Text != tc.want {
			t.Errorf("%s: %+v, %v", tc.name, doc.Chapters, err)
		}
	}
}
