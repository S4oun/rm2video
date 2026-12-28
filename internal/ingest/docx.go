package ingest

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // illustrations are PNG or JPEG
	_ "image/png"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"rm2video/internal/domain"
)

var (
	// ErrNotDocx means the file is not a Word document this parser reads.
	ErrNotDocx = errors.New("not a .docx document")
	// ErrTooLarge means a part of the document, or all of them together,
	// unpacks to more than the limit, or there are too many paragraphs. A
	// small file can unpack to gigabytes.
	ErrTooLarge = errors.New("document unpacks to too much data")

	// errPartTooLarge means one part is over its own limit while the document
	// is still within the total. Only a picture can be done without.
	errPartTooLarge = fmt.Errorf("%w: a part is over its limit", ErrTooLarge)
)

const (
	documentPart = "word/document.xml"
	stylesPart   = "word/styles.xml"
	relsPart     = "word/_rels/document.xml.rels"
)

// archiveLimits bound what is unpacked. Sizes are in bytes and are counted while
// reading: the ones the archive declares may be forged.
type archiveLimits struct {
	xmlPart int64 // one XML part
	image   int64 // one picture
	total   int64 // everything read from the archive
	pixels  int   // width × height of one picture, for whoever decodes it
	// paragraphs of the text. An empty one is a few bytes of XML and many
	// times that in memory; a long novel has some tens of thousands.
	paragraphs int
	// The rest is for books only. They too are a few bytes of XML each.
	items    int // of the manifest, and as many of the spine
	pictures int // insertions, usable or not
	depth    int // of nested elements
}

var defaultLimits = archiveLimits{
	xmlPart: 64 << 20, image: 32 << 20, total: 512 << 20, pixels: 64_000_000, paragraphs: 300_000,
	items: 10_000, pictures: 50_000, depth: 1000,
}

// The same picture may be inserted any number of times in a few bytes of
// XML, so what is kept per insertion is bounded too. The first places are
// enough to tell who is in the picture.
const (
	maxAnchorsPerImage = 16
	maxAnchors         = 4096 // in the document
	nearRunes          = 400  // of text on each side of a picture
)

// Document is a parsed .docx or .epub.
type Document struct {
	Paragraphs    []string // text of every paragraph, empty ones included
	Chapters      []domain.Chapter
	Illustrations []domain.Illustration // in the order of their first anchors
	// SkippedImages counts insertions that could not be used: the part is
	// missing or damaged, or is not a PNG or JPEG of a reasonable size.
	SkippedImages int
	// DroppedAnchors counts insertions of good pictures that are not listed
	// in Illustrations because there are too many of them.
	DroppedAnchors int
	// Damaged tells, by chapter index, why the text of a chapter ends early.
	// Such a chapter should not be used; the others are fine. Only for .epub.
	Damaged map[int]error
}

// ParseDocx reads a Word document: its text, chapters and embedded pictures.
//
// Chapters are found by the same headings as in SplitChapters. A document
// without them is split on paragraphs of the style Heading 1 instead. The
// generated table of contents is dropped, or it would repeat every heading.
//
// A picture inserted several times, also from different parts with the same
// bytes, is one illustration with all its anchors. Pictures linked from
// outside the document are ignored: nothing is ever downloaded.
func ParseDocx(projectID string, data []byte) (Document, error) {
	return parseDocx(projectID, data, defaultLimits)
}

func parseDocx(projectID string, data []byte, limits archiveLimits) (Document, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Document{}, fmt.Errorf("%w: %w", ErrNotDocx, err)
	}
	pkg := docxPackage{newArchive(zr, limits, ErrNotDocx)}
	body, ok, err := pkg.read(documentPart, limits.xmlPart)
	if err != nil {
		return Document{}, err
	}
	if !ok {
		return Document{}, fmt.Errorf("%w: no %s in it", ErrNotDocx, documentPart)
	}
	paras, err := parseBody(body, limits.paragraphs)
	if err != nil {
		return Document{}, err
	}
	styles, err := pkg.styleNames()
	if err != nil {
		return Document{}, err
	}
	kept := paras[:0]
	for _, p := range paras {
		if !tocStyle.MatchString(styles.name(p.style)) {
			kept = append(kept, p)
		}
	}
	return pkg.document(projectID, kept, styles)
}

// document splits the paragraphs into chapters and anchors the pictures.
func (d *docxPackage) document(projectID string, paras []paragraph, styles styleNames) (Document, error) {
	var out Document
	out.Paragraphs = make([]string, 0, len(paras))
	var b strings.Builder
	starts := make([]int, len(paras))
	var styled [][]int // Heading 1 paragraphs
	for i, p := range paras {
		if i > 0 {
			b.WriteByte('\n')
		}
		starts[i] = b.Len()
		b.WriteString(p.text)
		out.Paragraphs = append(out.Paragraphs, p.text)
		if strings.TrimSpace(p.text) != "" && headingStyle.MatchString(styles.name(p.style)) {
			styled = append(styled, []int{starts[i], b.Len()})
		}
	}
	text := b.String()
	headings := chapterHeading.FindAllStringIndex(text, -1)
	if len(headings) == 0 {
		headings = styled
	}
	out.Chapters = splitAt(projectID, text, headings)

	targets, err := d.imageTargets()
	if err != nil {
		return Document{}, err
	}
	pics := newCollector(&d.archive, &out, surroundings{text: text, starts: starts, headings: headings})
	for i, p := range paras {
		for _, img := range p.images {
			target, ok := targets[img.relID]
			if !ok {
				continue // external, or not a relationship to a picture
			}
			if err := pics.add(i, img.offset, target); err != nil {
				return Document{}, err
			}
		}
	}
	return out, nil
}

// collector turns insertions of pictures into Document.Illustrations.
type collector struct {
	pkg     *archive
	out     *Document
	around  surroundings
	anchors int                 // in the document so far
	loaded  map[string]*picture // by part name, nil for an unusable part
	bySum   map[string]int      // sha256 → index in out.Illustrations
}

func newCollector(pkg *archive, out *Document, around surroundings) *collector {
	return &collector{pkg: pkg, out: out, around: around, loaded: map[string]*picture{}, bySum: map[string]int{}}
}

// add records that the picture in part target stands at byte offset of
// paragraph i. Calls go in the order of paragraphs.
func (c *collector) add(i, offset int, target string) error {
	if c.anchors == maxAnchors {
		c.out.DroppedAnchors++
		return nil
	}
	pic, seen := c.loaded[target]
	if !seen {
		var err error
		if pic, err = c.pkg.picture(target); err != nil {
			return err
		}
		c.loaded[target] = pic
	}
	if pic == nil {
		c.out.SkippedImages++
		return nil
	}
	at, seen := c.bySum[pic.sum]
	if !seen {
		at = len(c.out.Illustrations)
		c.bySum[pic.sum] = at
		c.out.Illustrations = append(c.out.Illustrations, domain.Illustration{
			ID: fmt.Sprintf("ill-%03d", at+1), SHA256: pic.sum, ContentType: pic.contentType, Data: pic.data,
		})
	}
	ill := &c.out.Illustrations[at]
	if len(ill.Anchors) == maxAnchorsPerImage {
		c.out.DroppedAnchors++
		return nil
	}
	c.anchors++
	chapter, near := c.around.at(i, offset)
	ill.Anchors = append(ill.Anchors, domain.IllustrationAnchor{Paragraph: i, Chapter: chapter, Near: near})
	return nil
}

// surroundings finds the chapter of a picture and the text around it. Both
// neighbors move only forward, so the whole document is looked through once
// however many pictures and empty paragraphs it has.
type surroundings struct {
	text     string  // of the document, paragraphs joined with \n
	starts   []int   // of the paragraphs in text
	headings [][]int // as in splitAt

	passed int  // paragraphs before this one are seen
	before span // the last of them with text
	next   int  // where the search for after goes on
	after  span // the first paragraph with text behind the current one
}

// span is a piece of the document's text, [start, end).
type span struct{ start, end int }

func (s span) empty() bool { return s.start >= s.end }

// at describes a picture at byte offset of paragraph i. The text is that of
// the paragraph and of its closest neighbors, at most nearRunes on each side
// and never beyond the chapter of the picture. A heading may follow a line
// break inside a paragraph, so the chapter depends on the exact place. Calls
// go in the order of paragraphs.
func (s *surroundings) at(i, offset int) (chapter int, near string) {
	for ; s.passed < i; s.passed++ {
		if p := s.trimmed(s.passed); !p.empty() {
			s.before = p
		}
	}
	if s.next <= i+1 { // the text found last is paragraph i itself or before it
		s.next, s.after = i+1, span{}
	}
	for ; s.after.empty() && s.next < len(s.starts); s.next++ {
		s.after = s.trimmed(s.next)
	}

	own := s.paragraph(i)
	pos := own.start + offset
	chapter = chapterAt(s.headings, pos)
	from, to := 0, len(s.text)
	if len(s.headings) > 0 && chapter > 0 {
		from = s.headings[chapter-1][0]
	}
	if chapter < len(s.headings) {
		to = s.headings[chapter][0]
	}
	cut := func(start, end int) string {
		start, end = max(start, from), min(end, to)
		return s.text[start:max(start, end)]
	}
	// Cut before joining, so that long paragraphs are never copied whole.
	before := lastRunes(lastRunes(cut(s.before.start, s.before.end), nearRunes)+"\n"+lastRunes(cut(own.start, pos), nearRunes), nearRunes)
	after := firstRunes(firstRunes(cut(pos, own.end), nearRunes)+"\n"+firstRunes(cut(s.after.start, s.after.end), nearRunes), nearRunes)
	return chapter, strings.TrimSpace(before + after)
}

func (s *surroundings) paragraph(i int) span {
	end := len(s.text)
	if i+1 < len(s.starts) {
		end = s.starts[i+1] - len("\n")
	}
	return span{s.starts[i], end}
}

// trimmed is paragraph i without the space around its text.
func (s *surroundings) trimmed(i int) span {
	p := s.paragraph(i)
	p.end = p.start + len(strings.TrimRightFunc(s.text[p.start:p.end], unicode.IsSpace))
	p.start = p.end - len(strings.TrimLeftFunc(s.text[p.start:p.end], unicode.IsSpace))
	return p
}

// firstRunes cuts s to at most n runes. A word that does not fit is dropped
// whole: the beginning of a longer word may look like somebody's name.
func firstRunes(s string, n int) string {
	end := 0
	for ; n > 0 && end < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	if next, _ := utf8.DecodeRuneInString(s[end:]); unicode.IsLetter(next) {
		return strings.TrimRightFunc(s[:end], unicode.IsLetter)
	}
	return s[:end]
}

// lastRunes is firstRunes from the end of s.
func lastRunes(s string, n int) string {
	start := len(s)
	for ; n > 0 && start > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:start])
		start -= size
	}
	if prev, _ := utf8.DecodeLastRuneInString(s[:start]); unicode.IsLetter(prev) {
		return strings.TrimLeftFunc(s[start:], unicode.IsLetter)
	}
	return s[start:]
}

// archive reads parts of a zip file within the limits.
type archive struct {
	files  map[string]*zip.File
	limits archiveLimits
	left   int64 // of limits.total
	bad    error // what a damaged archive is: ErrNotDocx or ErrNotEpub
}

func newArchive(zr *zip.Reader, limits archiveLimits, bad error) archive {
	a := archive{files: make(map[string]*zip.File, len(zr.File)), limits: limits, left: limits.total, bad: bad}
	for _, f := range zr.File {
		if _, dup := a.files[f.Name]; !dup {
			a.files[f.Name] = f
		}
	}
	return a
}

// docxPackage is the archive of a Word document.
type docxPackage struct{ archive }

// read unpacks one part. ok is false if the archive has no such part. What
// was unpacked counts against the total even if the part is refused.
func (a *archive) read(name string, limit int64) (data []byte, ok bool, err error) {
	f, ok := a.files[name]
	if !ok {
		return nil, false, nil
	}
	r, err := f.Open()
	if err != nil {
		return nil, false, fmt.Errorf("%w: open %s: %w", a.bad, name, err)
	}
	data, err = io.ReadAll(io.LimitReader(r, min(limit, a.left)+1))
	err = errors.Join(err, r.Close())
	size := int64(len(data))
	if size > a.left {
		return nil, false, fmt.Errorf("%w: over %d bytes at %s", ErrTooLarge, a.limits.total, name)
	}
	a.left -= size
	if size > limit {
		return nil, false, fmt.Errorf("%w: %s is over %d bytes", errPartTooLarge, name, limit)
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: read %s: %w", a.bad, name, err)
	}
	return data, true, nil
}

type picture struct {
	data        []byte
	sum         string
	contentType string
}

// picture loads an image part, or returns nil if it cannot be used. What it
// is, the bytes say, not the extension.
func (a *archive) picture(name string) (*picture, error) {
	data, ok, err := a.read(name, a.limits.image)
	if errors.Is(err, ErrTooLarge) && !errors.Is(err, errPartTooLarge) {
		return nil, err // the total is spent
	}
	if err != nil || !ok {
		return nil, nil //nolint:nilerr // a damaged or oversized picture is skipped, the text is still good
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > a.limits.pixels/cfg.Height {
		return nil, nil //nolint:nilerr // an EMF or a broken picture is skipped, the text is still good
	}
	h := sha256.Sum256(data)
	return &picture{data: data, sum: hex.EncodeToString(h[:]), contentType: "image/" + format}, nil
}

// imageTargets maps relationship ids to the parts inside the archive they
// point at. External ones are left out.
func (d *docxPackage) imageTargets() (map[string]string, error) {
	raw, ok, err := d.read(relsPart, d.limits.xmlPart)
	if err != nil || !ok {
		return nil, err
	}
	var rels struct {
		Relationship []struct {
			ID         string `xml:"Id,attr"`
			Type       string `xml:"Type,attr"`
			Target     string `xml:"Target,attr"`
			TargetMode string `xml:"TargetMode,attr"`
		}
	}
	if err := xml.Unmarshal(raw, &rels); err != nil {
		return nil, fmt.Errorf("%w: parse %s: %w", ErrNotDocx, relsPart, err)
	}
	out := map[string]string{}
	for _, r := range rels.Relationship {
		if strings.EqualFold(r.TargetMode, "External") || !strings.HasSuffix(r.Type, "/image") {
			continue
		}
		if name, ok := strings.CutPrefix(r.Target, "/"); ok {
			out[r.ID] = path.Clean(name)
		} else {
			out[r.ID] = path.Join("word", r.Target)
		}
	}
	return out, nil
}

var (
	headingStyle = regexp.MustCompile(`(?i)^(heading|заголовок) ?1$`)
	tocStyle     = regexp.MustCompile(`(?i)^(toc|оглавление) ?\d$`)
)

// styleNames maps style ids to names. A localized Word calls Heading 1 just
// "1" by id, the name is what stays recognizable.
type styleNames map[string]string

func (s styleNames) name(id string) string {
	if name, ok := s[id]; ok {
		return name
	}
	return id
}

func (d *docxPackage) styleNames() (styleNames, error) {
	raw, ok, err := d.read(stylesPart, d.limits.xmlPart)
	if err != nil || !ok {
		return nil, err
	}
	var doc struct {
		Style []struct {
			ID   string `xml:"styleId,attr"`
			Name struct {
				Val string `xml:"val,attr"`
			} `xml:"name"`
		} `xml:"style"`
	}
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: parse %s: %w", ErrNotDocx, stylesPart, err)
	}
	out := styleNames{}
	for _, s := range doc.Style {
		out[s.ID] = s.Name.Val
	}
	return out, nil
}

// paragraph is one w:p.
type paragraph struct {
	text   string
	style  string // style id
	images []imageRef
}

// imageRef is one insertion of a picture, in the order of the text.
type imageRef struct {
	relID  string
	offset int // in paragraph.text, bytes
}

const (
	wordNS       = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	wordStrictNS = "http://purl.oclc.org/ooxml/wordprocessingml/main"
)

// parseBody walks document.xml. A paragraph of a text box stands inside the
// paragraph the box is anchored in, so open paragraphs form a stack; the
// inner one comes out first. More than limit paragraphs are refused before
// they take any memory.
func parseBody(raw []byte, limit int) ([]paragraph, error) {
	type open struct {
		paragraph
		text strings.Builder
	}
	var (
		out    []paragraph
		stack  []*open
		inText bool
	)
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: parse %s: %w", ErrNotDocx, documentPart, err)
		}
		var cur *open
		if len(stack) > 0 {
			cur = stack[len(stack)-1]
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if skipped(t.Name) {
				if err := dec.Skip(); err != nil {
					return nil, fmt.Errorf("%w: parse %s: %w", ErrNotDocx, documentPart, err)
				}
				continue
			}
			if isWord(t.Name, "p") {
				if len(out)+len(stack) >= limit {
					return nil, fmt.Errorf("%w: over %d paragraphs", ErrTooLarge, limit)
				}
				stack = append(stack, &open{})
				continue
			}
			if cur == nil {
				continue
			}
			switch {
			case isWord(t.Name, "pPr"):
				var props struct {
					Style struct {
						Val string `xml:"val,attr"`
					} `xml:"pStyle"`
				}
				if err := dec.DecodeElement(&props, &t); err != nil {
					return nil, fmt.Errorf("%w: parse %s: %w", ErrNotDocx, documentPart, err)
				}
				cur.style = props.Style.Val
			case isWord(t.Name, "t"):
				inText = true
			case isWord(t.Name, "tab"):
				cur.text.WriteByte('\t')
			case isWord(t.Name, "br"), isWord(t.Name, "cr"):
				cur.text.WriteByte('\n')
			case isWord(t.Name, "noBreakHyphen"):
				cur.text.WriteByte('-')
			case t.Name.Local == "blip":
				cur.addImage(t, "embed", cur.text.Len())
			case t.Name.Local == "imagedata":
				cur.addImage(t, "id", cur.text.Len())
			}
		case xml.CharData:
			if inText && cur != nil {
				cur.text.Write(bytes.ReplaceAll(t, []byte("\r"), nil))
			}
		case xml.EndElement:
			switch {
			case isWord(t.Name, "t"):
				inText = false
			case isWord(t.Name, "p") && cur != nil:
				cur.paragraph.text = cur.text.String()
				out = append(out, cur.paragraph)
				stack = stack[:len(stack)-1]
			}
		}
	}
}

func isWord(n xml.Name, local string) bool {
	return n.Local == local && (n.Space == wordNS || n.Space == wordStrictNS)
}

// skipped are elements whose content is not part of the text: the VML copy
// of a drawing kept for old versions of Word, and the source of a tracked
// move. Deleted text needs no mention, it is not in w:t.
func skipped(n xml.Name) bool {
	return n.Local == "Fallback" || isWord(n, "moveFrom")
}

// addImage remembers the relationship id in attribute local of t, inserted at
// offset of the text. The attribute has a namespace: a plain id of the element
// is something else.
func (p *paragraph) addImage(t xml.StartElement, local string, offset int) {
	for _, a := range t.Attr {
		if a.Name.Local == local && a.Name.Space != "" && a.Value != "" {
			p.images = append(p.images, imageRef{relID: a.Value, offset: offset})
		}
	}
}
