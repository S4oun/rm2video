package ingest

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// maxAttrs bounds the attributes of one element. The decoder collects them
// all before it returns the element, so they are counted before it runs.
const maxAttrs = 1000

// newDecoder reads the XML of a book. Entities declared in the document
// itself are never expanded: encoding/xml does not read declarations.
//
// With an error the decoder is still good for what stands before the element
// that has too many attributes.
func newDecoder(raw []byte) (*xml.Decoder, error) {
	raw, err := cleanMarkup(raw)
	dec := xml.NewDecoder(bytes.NewReader(raw))
	switched := false
	dec.CharsetReader = func(charset string, in io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf8", "utf-8", "us-ascii", "ascii": // ASCII is UTF-8 already
			return in, nil
		case "windows-1251", "cp1251":
			src, ok := in.(io.ByteReader)
			if !ok || switched { // a second declaration would decode twice
				return nil, errors.New("the encoding is declared twice")
			}
			switched = true
			return &cp1251Reader{src: src}, nil
		}
		return nil, errors.New("unsupported encoding")
	}
	return dec, err
}

// cleanMarkup cuts comments out, for the decoder refuses "--" inside them,
// and counts attributes. At an element with too many it stops and returns
// what it has with an error. It works in place. All encodings newDecoder knows
// have the same bytes for markup.
func cleanMarkup(raw []byte) ([]byte, error) {
	out := raw[:0]
	keep := func(n int) { out, raw = append(out, raw[:n]...), raw[n:] }
	// until is the length up to and including end, or everything.
	until := func(end string) int {
		if i := bytes.Index(raw, []byte(end)); i >= 0 {
			return i + len(end)
		}
		return len(raw)
	}
	for {
		at := bytes.IndexByte(raw, '<')
		if at < 0 {
			keep(len(raw))
			return out, nil
		}
		keep(at)
		switch {
		case bytes.HasPrefix(raw, []byte("<!--")):
			if n := until("-->"); bytes.HasSuffix(raw[:n], []byte("-->")) {
				raw = raw[n:]
			} else {
				keep(n) // never closed, an error for the decoder
			}
		case bytes.HasPrefix(raw, []byte("<![CDATA[")):
			keep(until("]]>"))
		case len(raw) > 1 && (raw[1]|0x20 >= 'a' && raw[1]|0x20 <= 'z' || raw[1] == '_' || raw[1] >= utf8.RuneSelf):
			n, attrs := tagLen(raw)
			if attrs > maxAttrs {
				return out, fmt.Errorf("%w: an element has over %d attributes", ErrTooLarge, maxAttrs)
			}
			keep(n)
		default:
			keep(1)
		}
	}
}

// tagLen measures the start tag raw begins with. attrs is at least the number
// of its attributes: each needs white space or a = of its own.
func tagLen(raw []byte) (n, attrs int) {
	var quote byte
	space := false
	for i, c := range raw[1:] {
		wasSpace := space
		space = false
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			return i + 2, attrs
		case c == '<': // not a tag after all, the decoder will say so
			return i + 1, attrs
		case c == '=':
			attrs++
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			space = true
			if !wasSpace {
				attrs++
			}
		}
	}
	return len(raw), attrs
}

// cp1251High are the characters of Windows-1251 from 0x80 to 0xBF. The rest,
// up to 0xFF, are the letters from А to я in the order of Unicode.
var cp1251High = []rune("ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\ufffd™љ›њќћџ" +
	"\u00a0ЎўЈ¤Ґ¦§Ё©Є«¬\u00ad®Ї°±Ііґµ¶·ё№є»јЅѕї")

// cp1251Reader turns Windows-1251 into UTF-8.
type cp1251Reader struct {
	src  io.ByteReader
	buf  [utf8.UTFMax]byte
	rest []byte // of buf, not returned yet
}

func (r *cp1251Reader) ReadByte() (byte, error) {
	if len(r.rest) == 0 {
		b, err := r.src.ReadByte()
		if err != nil || b < utf8.RuneSelf {
			return b, err //nolint:wrapcheck // io.EOF has to stay itself
		}
		char := 'А' + rune(b) - 0xC0
		if b < 0xC0 {
			char = cp1251High[b-0x80]
		}
		r.rest = r.buf[:utf8.EncodeRune(r.buf[:], char)]
	}
	b := r.rest[0]
	r.rest = r.rest[1:]
	return b, nil
}

func (r *cp1251Reader) Read(p []byte) (int, error) {
	for i := range p {
		b, err := r.ReadByte()
		if err != nil {
			return i, err
		}
		p[i] = b
	}
	return len(p), nil
}
