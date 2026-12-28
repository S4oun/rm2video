package ingest

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// ErrNotEpub means the file is not an EPUB book this parser reads.
var ErrNotEpub = errors.New("not an .epub book")

const (
	containerPart = "META-INF/container.xml"
	opfMediaType  = "application/oebps-package+xml"

	// maxEpubEntries bounds the files of a book: a small archive can list
	// millions of empty ones.
	maxEpubEntries = 10_000
)

// ParseEpub reads an EPUB book: its text, chapters and pictures.
//
// Every XHTML document of the spine is one chapter, numbered from 1 in the
// reading order, also a cover without any text. Documents marked linear="no"
// are left out unless there is nothing else.
//
// A chapter that cannot be read to the end does not spoil the book: it keeps
// the text before that place and is listed in Document.Damaged. So does one
// with too many attributes in an element: "a <b" in the text looks like that.
// Exceeding any other limit refuses the whole book.
//
// Pictures are treated as in ParseDocx: the same bytes are one illustration
// with all its anchors, and nothing is ever downloaded.
func ParseEpub(projectID string, data []byte) (Document, error) {
	return parseEpub(projectID, data, defaultLimits)
}

func parseEpub(projectID string, data []byte, limits archiveLimits) (Document, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Document{}, fmt.Errorf("%w: %w", ErrNotEpub, err)
	}
	if len(zr.File) > maxEpubEntries {
		return Document{}, fmt.Errorf("%w: %d files in the archive, at most %d", ErrTooLarge, len(zr.File), maxEpubEntries)
	}
	for _, f := range zr.File {
		if unsafeName(f.Name) {
			return Document{}, fmt.Errorf("%w: unsafe path %q in the archive", ErrNotEpub, f.Name)
		}
	}
	pkg := epubPackage{newArchive(zr, limits, ErrNotEpub)}
	opf, err := pkg.rootfile()
	if err != nil {
		return Document{}, err
	}
	spine, err := pkg.spine(opf)
	if err != nil {
		return Document{}, err
	}
	return pkg.document(projectID, spine)
}

var driveLetter = regexp.MustCompile(`^[A-Za-z]:`)

// unsafeName reports whether a path could lead out of the archive.
func unsafeName(name string) bool {
	if strings.HasPrefix(name, "/") || strings.Contains(name, `\`) || driveLetter.MatchString(name) {
		return true
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// resolveHref finds the part of the archive that href in the part from points
// at. external is true for an address outside the book (http, data). The
// path is decoded before it is checked, so %2e%2e hides nothing.
func resolveHref(from, href string) (name string, external bool, err error) {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", false, fmt.Errorf("%w: bad link in %s: %w", ErrNotEpub, from, err)
	}
	if u.Scheme != "" || u.Host != "" {
		return "", true, nil
	}
	// The link may climb with "..", but not above the root of the archive.
	name = path.Join(path.Dir(from), u.Path)
	if u.Path == "" || strings.HasPrefix(u.Path, "/") || unsafeName(name) {
		return "", false, fmt.Errorf("%w: link %q in %s does not point inside the book", ErrNotEpub, href, from)
	}
	return name, false, nil
}

// epubPackage is the archive of a book.
type epubPackage struct{ archive }

// walk reads a part that must be there and calls visit for every element
// with the names of those around it, the root first. The part is read
// strictly, up to the end of the root.
func (e *epubPackage) walk(name string, visit func(parents []string, t xml.StartElement) error) error {
	raw, ok, err := e.read(name, e.limits.xmlPart)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no %s in it", ErrNotEpub, name)
	}
	dec, err := newDecoder(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	var open []string
	for {
		tok, err := dec.Token()
		if err != nil { // io.EOF too: there was no root
			return fmt.Errorf("%w: parse %s: %w", ErrNotEpub, name, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(open) >= e.limits.depth {
				return tooDeep(name, e.limits.depth)
			}
			if err := visit(open, t); err != nil {
				return err
			}
			open = append(open, t.Name.Local)
		case xml.EndElement:
			if open = open[:len(open)-1]; len(open) == 0 {
				return nil
			}
		}
	}
}

func tooDeep(name string, limit int) error {
	return fmt.Errorf("%w: elements of %s are nested over %d deep", ErrTooLarge, name, limit)
}

// in reports whether an element is a child of parent, itself a child of the
// root.
func in(parents []string, parent string) bool { return len(parents) == 2 && parents[1] == parent }

func attr(t xml.StartElement, name string) string {
	for _, a := range t.Attr {
		if a.Name.Local == name && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

// rootfile is the path of the package document (OPF).
func (e *epubPackage) rootfile() (string, error) {
	found := ""
	err := e.walk(containerPart, func(parents []string, t xml.StartElement) error {
		if found != "" || t.Name.Local != "rootfile" || !in(parents, "rootfiles") {
			return nil
		}
		full, media := attr(t, "full-path"), attr(t, "media-type")
		if full == "" || (media != "" && media != opfMediaType) {
			return nil
		}
		if unsafeName(full) {
			return fmt.Errorf("%w: unsafe rootfile path %q", ErrNotEpub, full)
		}
		found = path.Clean(full)
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("%w: %s names no rootfile", ErrNotEpub, containerPart)
	}
	return found, nil
}

// spine lists the XHTML documents of the book in reading order. One that is
// listed again is read once.
func (e *epubPackage) spine(opf string) ([]string, error) {
	type item struct{ href, mediaType string }
	type itemref struct {
		id    string
		aside bool
	}
	var (
		items = map[string]item{}
		refs  []itemref
		count int // of the manifest, repeated ids included
	)
	err := e.walk(opf, func(parents []string, t xml.StartElement) error {
		switch {
		case t.Name.Local == "item" && in(parents, "manifest"):
			if count++; count > e.limits.items {
				return fmt.Errorf("%w: over %d items in the manifest", ErrTooLarge, e.limits.items)
			}
			id := attr(t, "id")
			if _, dup := items[id]; !dup {
				items[id] = item{href: attr(t, "href"), mediaType: attr(t, "media-type")}
			}
		case t.Name.Local == "itemref" && in(parents, "spine"):
			if len(refs) >= e.limits.items {
				return fmt.Errorf("%w: over %d items in the spine", ErrTooLarge, e.limits.items)
			}
			refs = append(refs, itemref{id: attr(t, "idref"), aside: attr(t, "linear") == "no"})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var linear, aside []string
	seen := map[string]bool{}
	for _, ref := range refs {
		it, ok := items[ref.id]
		if !ok {
			return nil, fmt.Errorf("%w: spine item %q is not in the manifest of %s", ErrNotEpub, ref.id, opf)
		}
		if it.mediaType != "application/xhtml+xml" && it.mediaType != "text/html" {
			continue // a bare picture or a format with a fallback has no text to read
		}
		name, external, err := resolveHref(opf, it.href)
		if err != nil {
			return nil, err
		}
		if external {
			return nil, fmt.Errorf("%w: spine item %q is outside the book", ErrNotEpub, ref.id)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		if ref.aside {
			aside = append(aside, name)
		} else {
			linear = append(linear, name)
		}
	}
	if len(linear) == 0 {
		linear = aside
	}
	if len(linear) == 0 {
		return nil, fmt.Errorf("%w: the spine of %s lists no XHTML documents", ErrNotEpub, opf)
	}
	return linear, nil
}

// bookSize counts what the documents of a book have together.
type bookSize struct {
	limits               archiveLimits
	paragraphs, pictures int
}

func (s *bookSize) addParagraph() error {
	if s.paragraphs++; s.paragraphs > s.limits.paragraphs {
		return fmt.Errorf("%w: over %d paragraphs", ErrTooLarge, s.limits.paragraphs)
	}
	return nil
}

func (s *bookSize) addPicture() error {
	if s.pictures++; s.pictures > s.limits.pictures {
		return fmt.Errorf("%w: over %d pictures in the text", ErrTooLarge, s.limits.pictures)
	}
	return nil
}

// document reads the spine and anchors the pictures.
func (e *epubPackage) document(projectID string, spine []string) (Document, error) {
	var (
		out      Document
		text     strings.Builder
		starts   []int   // of the paragraphs in text
		headings [][]int // where each chapter starts, as surroundings needs it
		images   [][]imageRef
		size     = bookSize{limits: e.limits}
	)
	for i, name := range spine {
		raw, ok, err := e.read(name, e.limits.xmlPart)
		if err != nil {
			return Document{}, err
		}
		if !ok {
			return Document{}, fmt.Errorf("%w: no %s in it, the spine lists it", ErrNotEpub, name)
		}
		// find drops links that lead nowhere right away: a link may be as
		// long as the document.
		find := func(src string) (part string, ok bool) {
			target, external, err := resolveHref(name, src)
			if external {
				return "", false
			}
			f := e.files[target]
			if err != nil || f == nil {
				out.SkippedImages++ // a broken link costs a picture, not the text
				return "", false
			}
			return f.Name, true
		}
		page, err := parseXHTML(name, raw, &size, find)
		if err != nil {
			return Document{}, err
		}
		if page.damage != nil {
			if out.Damaged == nil {
				out.Damaged = map[int]error{}
			}
			out.Damaged[i+1] = page.damage
		}
		// A chapter without paragraphs starts where the next one does; at
		// the end of the book that is past the text, so nothing is in it.
		start := 0
		if len(starts) > 0 {
			start = text.Len() + len("\n")
		}
		headings = append(headings, []int{start, start})
		texts := make([]string, 0, len(page.paras))
		for _, p := range page.paras {
			if len(starts) > 0 {
				text.WriteByte('\n')
			}
			starts = append(starts, text.Len())
			text.WriteString(p.text)
			out.Paragraphs = append(out.Paragraphs, p.text)
			images = append(images, p.images)
			texts = append(texts, p.text)
		}
		out.Chapters = append(out.Chapters, newChapter(projectID, i+1, page.title, strings.Join(texts, "\n")))
	}

	pics := newCollector(&e.archive, &out, surroundings{text: text.String(), starts: starts, headings: headings})
	for i, refs := range images {
		for _, img := range refs {
			if err := pics.add(i, img.offset, img.relID); err != nil {
				return Document{}, err
			}
		}
	}
	return out, nil
}

// blockElements start and end a paragraph. Everything else is inline.
var blockElements = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true, "body": true, "caption": true,
	"dd": true, "div": true, "dl": true, "dt": true, "figcaption": true, "figure": true, "footer": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true,
	"li": true, "main": true, "nav": true, "ol": true, "p": true, "pre": true, "section": true,
	"table": true, "td": true, "th": true, "tr": true, "ul": true,
}

func isHeading(tag string) bool {
	return len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6'
}

// voidElements have no content; HTML writes them without a closing tag.
var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true, "input": true,
	"link": true, "meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

// endsItself are elements that HTML closes when another of the same name
// starts.
var endsItself = map[string]bool{"p": true, "li": true, "dt": true, "dd": true, "tr": true, "td": true, "th": true}

// xhtmlPage is one cleaned document. The relID of its images is a part of the
// archive.
type xhtmlPage struct {
	title  string // <title>, or the first heading with text
	paras  []paragraph
	damage error // why reading stopped before the end, if it did
}

// parseXHTML reduces a document to paragraphs of plain text. A paragraph
// without text is kept only if it holds a picture. find gives the part of the
// archive for the link of a picture; one it does not find is left out.
//
// The parser is lenient: books are full of HTML entities, unclosed <br>,
// attributes without quotes and tags that close nothing. A document it still
// cannot read is no error: the page has the text before that place and says
// what is wrong. The only errors are the limits of size.
func parseXHTML(name string, raw []byte, size *bookSize, find func(src string) (string, bool)) (xhtmlPage, error) {
	dec, tooMany := newDecoder(raw)
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	r := xhtmlReader{size: size, find: find, count: map[string]int{}}
	for {
		// RawToken does not match tags: an unexpected closing one would
		// otherwise end every element around it, and then the document.
		tok, err := dec.RawToken()
		if errors.Is(err, io.EOF) {
			if tooMany != nil {
				r.page.damage = fmt.Errorf("parse %s: %w", name, tooMany)
			}
			break
		}
		if err != nil {
			r.page.damage = fmt.Errorf("%w: parse %s: %w", ErrNotEpub, name, err)
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(r.open) >= size.limits.depth {
				return xhtmlPage{}, tooDeep(name, size.limits.depth)
			}
			err = r.start(t)
		case xml.CharData:
			r.chars(string(t))
		case xml.EndElement:
			err = r.end(strings.ToLower(t.Name.Local))
		}
		if err != nil {
			return xhtmlPage{}, err
		}
	}
	if _, err := r.flush(); err != nil { // text after the last block
		return xhtmlPage{}, err
	}
	r.page.title = r.title.String()
	if r.page.title == "" {
		r.page.title = strings.ReplaceAll(r.heading, "\n", " ")
	}
	return r.page, nil
}

// xhtmlReader is the state of parseXHTML.
type xhtmlReader struct {
	page    xhtmlPage
	size    *bookSize
	find    func(src string) (string, bool)
	open    []string       // elements not closed yet, in lower case
	count   map[string]int // of each name in open
	cur     flowText
	images  []imageRef // of cur
	heading string     // the first one with text
	title   flowText
	inTitle bool
	inHead  bool
}

// hidden is the content of scripts and styles.
func (r *xhtmlReader) hidden() bool { return r.count["script"]+r.count["style"] > 0 }

// flush ends the paragraph and returns its text.
func (r *xhtmlReader) flush() (string, error) {
	text := r.cur.String()
	if text != "" || len(r.images) > 0 {
		if err := r.size.addParagraph(); err != nil {
			return "", err
		}
		for i := range r.images { // space at the end of the text is gone
			r.images[i].offset = min(r.images[i].offset, len(text))
		}
		r.page.paras = append(r.page.paras, paragraph{text: text, images: r.images})
	}
	r.cur, r.images = flowText{}, nil
	return text, nil
}

func (r *xhtmlReader) start(t xml.StartElement) error {
	tag := strings.ToLower(t.Name.Local)
	if n := len(r.open); n > 0 && r.open[n-1] == tag && endsItself[tag] {
		if err := r.end(tag); err != nil {
			return err
		}
	}
	if !r.hidden() {
		switch {
		case tag == "head":
			r.inHead = true
		case tag == "title":
			r.inTitle = r.inHead
		case tag == "br":
			r.cur.newline()
		case tag == "img" || tag == "image":
			src := imageLink(t)
			if src == "" {
				break
			}
			if err := r.size.addPicture(); err != nil {
				return err
			}
			if part, ok := r.find(src); ok {
				r.images = append(r.images, imageRef{relID: part, offset: r.cur.Len()})
			}
		case blockElements[tag]:
			r.inHead, r.inTitle = false, false // HTML may leave </head> out
			if _, err := r.flush(); err != nil {
				return err
			}
		}
	}
	if !voidElements[tag] {
		r.open = append(r.open, tag)
		r.count[tag]++
	}
	return nil
}

func (r *xhtmlReader) chars(s string) {
	switch {
	case r.hidden():
	case r.inTitle:
		r.title.write(s, false)
	case !r.inHead && r.count["svg"] == 0: // labels inside a drawing are not the text
		r.cur.write(s, r.count["pre"] > 0)
	}
}

// end closes tag and whatever was left open in it. A tag that closes nothing
// is skipped.
func (r *xhtmlReader) end(tag string) error {
	if r.count[tag] == 0 {
		return nil
	}
	for {
		last := r.open[len(r.open)-1]
		hidden := r.hidden()
		r.open = r.open[:len(r.open)-1]
		if r.count[last]--; r.count[last] == 0 {
			delete(r.count, last)
		}
		switch {
		case hidden:
		case last == "head":
			r.inHead = false
		case last == "title":
			r.inTitle = false
		case blockElements[last]:
			text, err := r.flush()
			if err != nil {
				return err
			}
			if r.heading == "" && isHeading(last) {
				r.heading = text
			}
		}
		if last == tag {
			return nil
		}
	}
}

// imageLink is the address in <img src>, <image href> or <image xlink:href>.
func imageLink(t xml.StartElement) string {
	want := "src"
	if strings.EqualFold(t.Name.Local, "image") {
		want = "href"
	}
	for _, a := range t.Attr {
		if strings.EqualFold(a.Name.Local, want) && strings.TrimSpace(a.Value) != "" {
			return a.Value
		}
	}
	return ""
}

// flowText collects the text of a paragraph as a browser shows it: any run of
// white space is one space, and there is none at the ends of a line.
type flowText struct {
	b     strings.Builder
	space bool // white space not written yet: more text may not follow
	eol   bool // the text so far ends with a line break
}

// write adds text. With lines set, line breaks in it are kept, as in <pre>.
func (f *flowText) write(s string, lines bool) {
	for _, r := range s {
		switch {
		case r == '\ufeff' || r == '\u00ad':
			// A byte order mark and hyphenation hints are not text.
		case r == '\n' && lines:
			f.newline()
		case unicode.IsSpace(r):
			f.space = true
		default:
			if f.space && f.b.Len() > 0 && !f.eol {
				f.b.WriteByte(' ')
			}
			f.b.WriteRune(r)
			f.space, f.eol = false, false
		}
	}
}

// newline breaks the line. Several in a row are one.
func (f *flowText) newline() {
	if f.b.Len() > 0 && !f.eol {
		f.b.WriteByte('\n')
	}
	f.space, f.eol = false, true
}

// Len is where the next text goes, in bytes.
func (f *flowText) Len() int { return f.b.Len() }

func (f *flowText) String() string { return strings.TrimSuffix(f.b.String(), "\n") }
