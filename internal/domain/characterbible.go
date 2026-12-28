package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FixedTraits are the visual anchors of a character that never change:
// they are repeated word for word in every panel the character is in, so a
// face stays the same from panel to panel. Once a trait is known no later
// LLM answer rewrites it (CharacterBible.KeepFixed). What is true only for
// now (a wound, a cloak, something in the hand) belongs in ArcState.
type FixedTraits struct {
	Hair   string `json:"hair,omitempty"`  // color and length
	Eyes   string `json:"eyes,omitempty"`  // color and shape
	Marks  string `json:"marks,omitempty"` // scars, tattoos, moles
	Build  string `json:"build,omitempty"`
	Outfit string `json:"outfit,omitempty"` // the clothes worn by default
	// Notes is the appearance the Story Bible already had, if any.
	Notes string   `json:"notes,omitempty"`
	Tags  []string `json:"tags,omitempty"` // Danbooru tags for the image model
}

// Prompt is the traits as one line for an image model. The order is fixed,
// so the same traits always give the same text and the same cache keys.
func (t FixedTraits) Prompt() string {
	parts := []string{t.Hair, t.Eyes, t.Marks, t.Build, t.Outfit, t.Notes}
	return joinNonEmpty(", ", append(parts, t.Tags...)...)
}

// or returns t with every empty trait taken from other.
func (t FixedTraits) or(other FixedTraits) FixedTraits {
	pick := func(a, b string) string {
		if strings.TrimSpace(a) != "" {
			return a
		}
		return b
	}
	out := FixedTraits{
		Hair: pick(t.Hair, other.Hair), Eyes: pick(t.Eyes, other.Eyes), Marks: pick(t.Marks, other.Marks),
		Build: pick(t.Build, other.Build), Outfit: pick(t.Outfit, other.Outfit), Notes: pick(t.Notes, other.Notes),
		Tags: t.Tags,
	}
	if len(out.Tags) == 0 {
		out.Tags = other.Tags
	}
	return out
}

// MangaCharacter is how one character is drawn.
type MangaCharacter struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Aliases     []string    `json:"aliases,omitempty"`
	FixedTraits FixedTraits `json:"fixed_traits"`
	// ArcState is what is true of the character in this chapter only.
	ArcState string `json:"arc_state,omitempty"`
	// ReferenceImages are pictures of the character: illustrations of the
	// source, or a generated sheet. The pipeline sets them, never an LLM.
	ReferenceImages []AssetRef `json:"reference_images,omitempty"`
}

// CharacterBible is the visual counterpart of StoryBible for manga. It
// shares character ids and names with it but keeps apart what never changes
// about a character's looks and what does. See docs/adr/0020-story-to-manga.md.
type CharacterBible struct {
	Characters []MangaCharacter `json:"characters"`
}

// NewCharacterBible starts a character bible from a Story Bible: the same
// ids and names, the appearance as Notes. Reference images are left behind,
// they were drawn for the style of the video.
func NewCharacterBible(b StoryBible) CharacterBible {
	var out CharacterBible
	for _, c := range b.Characters {
		out.Characters = append(out.Characters, MangaCharacter{
			ID: c.ID, Name: c.Name, Aliases: c.Aliases, FixedTraits: FixedTraits{Notes: c.Appearance},
		})
	}
	return out
}

// StoryBible is the bible as the image steps read it: the appearance of a
// character is exactly its fixed traits.
func (b CharacterBible) StoryBible() StoryBible {
	var out StoryBible
	for _, c := range b.Characters {
		out.Characters = append(out.Characters, Character{
			ID: c.ID, Name: c.Name, Aliases: c.Aliases, Appearance: c.FixedTraits.Prompt(),
			RefImages: slices.Clone(c.ReferenceImages),
		})
	}
	return out
}

// Character looks a character up by id.
func (b CharacterBible) Character(id string) (MangaCharacter, bool) {
	for _, c := range b.Characters {
		if c.ID == id {
			return c, true
		}
	}
	return MangaCharacter{}, false
}

// Validate checks that ids and names are present and ids unique.
func (b CharacterBible) Validate() error {
	return b.StoryBible().Validate()
}

// ValidateExtends checks that every character of prev is still there under
// the same id and name: panels of earlier chapters refer to them.
func (b CharacterBible) ValidateExtends(prev CharacterBible) error {
	if err := b.Validate(); err != nil {
		return err
	}
	for _, old := range prev.Characters {
		c, ok := b.Character(old.ID)
		if !ok {
			return invalidf("character %q (%s) is missing from the character bible", old.ID, old.Name)
		}
		if c.Name != old.Name {
			return invalidf("character %q was %q, now %q: keep the name, add an alias instead", old.ID, old.Name, c.Name)
		}
	}
	return nil
}

// KeepFixed returns b with every trait and reference image that prev already
// had. An LLM may fill in a trait nobody knew, never change a known one, and
// never set a reference.
func (b CharacterBible) KeepFixed(prev CharacterBible) CharacterBible {
	out := CharacterBible{Characters: slices.Clone(b.Characters)}
	for i := range out.Characters {
		c := &out.Characters[i]
		old, _ := prev.Character(c.ID) // the zero value for a new character
		c.FixedTraits = old.FixedTraits.or(c.FixedTraits)
		c.ReferenceImages = slices.Clone(old.ReferenceImages)
	}
	return out
}

// MergeChapter returns b, the canon so far, extended with next, the bible of
// one more chapter. The canon wins: nobody is removed or renamed, a known
// trait stays as it is, and so do reference images: two sheets of one person
// are two looks. next may only add: new characters, traits nobody knew,
// aliases, references of those who had none.
//
// ArcState follows the story: next has the state of its chapter, and none
// means the old one is over. It stays for the ids in keepArc and for
// characters next does not have.
func (b CharacterBible) MergeChapter(next CharacterBible, keepArc map[string]bool) (CharacterBible, error) {
	if err := errors.Join(b.Validate(), next.Validate()); err != nil {
		return CharacterBible{}, fmt.Errorf("merge character bibles: %w", err)
	}
	out := CharacterBible{Characters: slices.Clone(b.Characters)}
	for i := range out.Characters {
		c := &out.Characters[i]
		c.Aliases, c.ReferenceImages = slices.Clone(c.Aliases), slices.Clone(c.ReferenceImages)
		add, ok := next.Character(c.ID)
		if !ok {
			continue
		}
		c.FixedTraits = c.FixedTraits.or(add.FixedTraits)
		if !keepArc[c.ID] {
			c.ArcState = strings.TrimSpace(add.ArcState)
		}
		// A renamed character is still found by the new name.
		for _, alias := range append([]string{add.Name}, add.Aliases...) {
			if strings.TrimSpace(alias) != "" && alias != c.Name && !slices.Contains(c.Aliases, alias) {
				c.Aliases = append(c.Aliases, alias)
			}
		}
		if len(c.ReferenceImages) == 0 {
			c.ReferenceImages = slices.Clone(add.ReferenceImages)
		}
	}
	for _, c := range next.Characters {
		if _, known := b.Character(c.ID); !known {
			out.Characters = append(out.Characters, c)
		}
	}
	return out, out.Validate()
}

// ParseCharacterBible reads a bible kept in a file, which a person may have
// edited. It is as strict as contracts/character_bible.schema.json: a typo in
// the name of a field must not silently drop a trait.
func ParseCharacterBible(data []byte) (CharacterBible, error) {
	data = bytes.TrimPrefix(data, []byte("\ufeff")) // some editors write a byte order mark
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var b CharacterBible
	if err := dec.Decode(&b); err != nil {
		return CharacterBible{}, invalidf("character bible is not valid JSON of its contract: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return CharacterBible{}, invalidf("character bible has something after the end of its JSON")
	}
	if b.Characters == nil {
		return CharacterBible{}, invalidf(`character bible has no "characters" list`)
	}
	for _, c := range b.Characters {
		for _, ref := range c.ReferenceImages {
			if ref.Kind != AssetRefImage || ref.Key == "" {
				return CharacterBible{}, invalidf("character %q: a reference image needs kind %q and a key", c.ID, AssetRefImage)
			}
		}
	}
	return b, b.Validate()
}

// WithoutReferences returns b as the LLM steps see it: a redrawn sheet must
// not change what they are asked, nor their cache keys (docs/adr/0014).
func (b CharacterBible) WithoutReferences() CharacterBible {
	out := CharacterBible{Characters: slices.Clone(b.Characters)}
	for i := range out.Characters {
		out.Characters[i].ReferenceImages = nil
	}
	return out
}

// MarshalJSON writes an empty list as [] instead of null, as the contract in
// contracts/character_bible.schema.json requires.
func (b CharacterBible) MarshalJSON() ([]byte, error) {
	type plain CharacterBible
	if b.Characters == nil {
		b.Characters = []MangaCharacter{}
	}
	out, err := json.Marshal(plain(b))
	if err != nil {
		return nil, fmt.Errorf("marshal character bible: %w", err)
	}
	return out, nil
}

// Illustration is one picture embedded in the source document. A picture
// inserted several times is one Illustration with several anchors.
type Illustration struct {
	ID          string               `json:"id"`           // "ill-001", in the order of the first anchors
	SHA256      string               `json:"sha256"`       // of Data, hex
	ContentType string               `json:"content_type"` // image/png or image/jpeg
	Data        []byte               `json:"-"`
	Anchors     []IllustrationAnchor `json:"anchors"`
	// Portrait is the asset key of the face cut out of the picture, if it
	// became a reference in place of the whole picture.
	Portrait string `json:"portrait,omitempty"`
}

// ReferenceOf reports whether c has the picture, or the portrait cut out of
// it, among its references.
func (ill Illustration) ReferenceOf(c MangaCharacter) bool {
	return slices.ContainsFunc(c.ReferenceImages, func(r AssetRef) bool {
		return strings.HasSuffix(r.Key, "/"+ill.SHA256) || ill.Portrait != "" && r.Key == ill.Portrait
	})
}

// IllustrationAnchor is one place an illustration stands in the document.
type IllustrationAnchor struct {
	Paragraph int `json:"paragraph"` // index of the paragraph it is in, from 0
	// Chapter is the index of the chapter around it. 0 is everything before
	// the first heading, also when there is no text and so no prologue.
	Chapter int    `json:"chapter"`
	Near    string `json:"near"` // text of that paragraph and of its nearest neighbors with text
}

// maxIllustrationRefs caps the references of one character: an image model
// gets nothing from the tenth picture of the same face.
const maxIllustrationRefs = 3

// IllustrationsOf tells which illustrations show which character, by
// character id, as far as is known in the given chapter. The text is all
// there is to go by, so an illustration counts only if the text around one of
// its anchors names exactly one character of the bible. A wrong face in every
// panel is worse than no reference: anything less clear stays unassigned.
//
// Anchors in later chapters are ignored: the bible does not have their new
// characters yet, so a picture of two people there may seem to name one.
// Pictures before the first heading (chapter 0: a cover, color pages) count
// in every chapter, by the same rule of exactly one name.
func (b CharacterBible) IllustrationsOf(ills []Illustration, chapter int) map[string][]Illustration {
	out := map[string][]Illustration{}
	for _, ill := range ills {
		for _, a := range ill.Anchors {
			if a.Chapter > chapter {
				continue
			}
			id, ok := b.onlyOneNamedIn(a.Near)
			if !ok {
				continue
			}
			if len(out[id]) < maxIllustrationRefs {
				out[id] = append(out[id], ill)
			}
			break
		}
	}
	return out
}

func (b CharacterBible) onlyOneNamedIn(text string) (id string, ok bool) {
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) })
	for _, c := range b.Characters {
		if !slices.ContainsFunc(append([]string{c.Name}, c.Aliases...), func(name string) bool { return named(words, name) }) {
			continue
		}
		if id != "" {
			return "", false
		}
		id = c.ID
	}
	return id, id != ""
}

// hasName reports whether word is a part of the name or of an alias of some
// character, in any grammatical case. Parts in lower case ("из", "the") are
// not names.
func (b CharacterBible) hasName(word string) bool {
	for _, c := range b.Characters {
		for _, name := range append([]string{c.Name}, c.Aliases...) {
			for _, part := range nameParts(name) {
				first, size := utf8.DecodeRuneInString(part)
				if !unicode.IsUpper(first) {
					continue
				}
				// A lone letter ("О" of "О'Нил") has no endings to change.
				if part == word || size < len(part) && formOf(word, part) {
					return true
				}
			}
		}
	}
	return false
}

func nameParts(name string) []string {
	return strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) })
}

// named reports whether words contain the first word of the name, in any
// grammatical case.
func named(words []string, name string) bool {
	parts := nameParts(name)
	return len(parts) > 0 && slices.ContainsFunc(words, func(w string) bool { return formOf(w, parts[0]) })
}

// formOf reports whether word is the name in some grammatical case: a Russian
// name keeps its stem and changes up to three letters at the end.
func formOf(word, name string) bool {
	stem := name
	if last, size := utf8.DecodeLastRuneInString(stem); strings.ContainsRune("аяоеийьыую", last) &&
		utf8.RuneCountInString(stem) > 3 {
		stem = stem[:len(stem)-size]
	}
	return strings.HasPrefix(word, stem) && utf8.RuneCountInString(word)-utf8.RuneCountInString(stem) <= 3
}

func joinNonEmpty(sep string, parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}
