package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// CanonLog is what a canon shared by chapters (a CharacterBible in a file)
// cannot say about itself: which chapters extended it, in what order, and
// what each of them started from. With it a rerun of a chapter asks the same
// question as before, although the canon has grown since, and a rerun of an
// early chapter does not turn the story back. The zero value is a new log.
type CanonLog struct {
	// SHA256 is the fingerprint of the canon as last written. Any other canon
	// was changed by somebody else, most likely the author.
	SHA256 string `json:"sha256"`
	// Chapters are in the order they first extended the canon.
	Chapters []CanonChapter `json:"chapters"`
	// ArcProject and ArcChapter name the chapter ArcState was last taken from.
	ArcProject string `json:"arc_project_id"`
	ArcChapter int    `json:"arc_chapter_index"`
}

// CanonChapter is one chapter in a CanonLog. Start, Added and References are
// empty once the canon was changed by hand: a rerun must follow the change.
type CanonChapter struct {
	ProjectID     string `json:"project_id"`
	ChapterIndex  int    `json:"chapter_index"`
	ChapterSHA256 string `json:"chapter_sha256"`
	Storyboarder  string `json:"storyboarder"`
	// Start is the canon the chapter extended.
	Start *CharacterBible `json:"start,omitempty"`
	// Added are the ids of the characters the chapter found itself.
	Added []string `json:"added,omitempty"`
	// References are those the chapter was drawn from, by character id, where
	// the canon has others: a chapter drawn at the same time was first.
	References map[string][]AssetRef `json:"references,omitempty"`
}

// ErrMixedCast means a chapter and the canon disagree about who is who.
var ErrMixedCast = errors.New("the chapter and the character bible mix up two characters")

func (c CanonChapter) same(o CanonChapter) bool {
	return c.ProjectID == o.ProjectID && c.ChapterIndex == o.ChapterIndex
}

func (l CanonLog) index(c CanonChapter) int { return slices.IndexFunc(l.Chapters, c.same) }

// Fingerprint identifies the content of a bible, however its file is laid out.
func (b CharacterBible) Fingerprint() (string, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", fmt.Errorf("fingerprint of a character bible: %w", err)
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:]), nil
}

// Resume returns ch with what the log knows about drawing it again. Start is
// nil if ch has to start from the canon as it is now: it was never drawn, or
// by another storyboarder, or the canon was changed by hand.
//
// With the same text everything is as it was the first time. A corrected text
// is another question, but the chapter still must not see the later ones: it
// starts from the same canon and the characters it added itself, who keep
// their ids and looks. Its pictures follow the references of the canon.
func (l CanonLog) Resume(ch CanonChapter, canon CharacterBible) (CanonChapter, error) {
	ch.Start, ch.Added, ch.References = nil, nil, nil
	now, err := canon.Fingerprint()
	if err != nil {
		return ch, err
	}
	i := l.index(ch)
	if i < 0 || now != l.SHA256 {
		return ch, nil
	}
	was := l.Chapters[i]
	if was.Start == nil || was.Storyboarder != ch.Storyboarder {
		return ch, nil
	}
	if was.ChapterSHA256 == ch.ChapterSHA256 {
		ch.Start, ch.References = was.Start, was.References
		return ch, nil
	}
	start := CharacterBible{Characters: slices.Clone(was.Start.Characters)}
	for _, id := range was.Added {
		if c, ok := canon.Character(id); ok {
			c.ArcState = "" // it may be of a later chapter
			start.Characters = append(start.Characters, c)
		}
	}
	ch.Start = &start
	return ch, nil
}

// CanonFor is the canon as ch has to be drawn from: with its own References.
func (c CanonChapter) CanonFor(canon CharacterBible) CharacterBible {
	out := CharacterBible{Characters: slices.Clone(canon.Characters)}
	for i := range out.Characters {
		if refs, ok := c.References[out.Characters[i].ID]; ok {
			out.Characters[i].ReferenceImages = refs
		}
	}
	return out
}

// Forget makes the next run of ch start from the canon as it is then.
func (l CanonLog) Forget(ch CanonChapter) CanonLog {
	l.Chapters = slices.Clone(l.Chapters)
	if i := l.index(ch); i >= 0 {
		l.Chapters[i].restart()
	}
	return l
}

func (c *CanonChapter) restart() { c.Start, c.Added, c.References = nil, nil, nil }

// Extend adds made, the bible of the finished chapter ch, to the canon and to
// the log. ch comes from Resume. loaded is the canon when the run began and
// current the canon now: the author or another chapter may have changed it in
// between, and those changes stay.
func (l CanonLog) Extend(ch CanonChapter, loaded, current, made CharacterBible) (CharacterBible, CanonLog, error) {
	fail := func(err error) (CharacterBible, CanonLog, error) { return CharacterBible{}, CanonLog{}, err }
	before, err := loaded.Fingerprint()
	if err != nil {
		return fail(err)
	}
	now, err := current.Fingerprint()
	if err != nil {
		return fail(err)
	}
	if ch.Start == nil {
		ch.Start = &loaded
	}
	if err := CheckCast(*ch.Start, current, made); err != nil {
		return fail(err)
	}

	byHand, older := now != l.SHA256, l.older(ch)
	keepArc := map[string]bool{}
	base := CharacterBible{Characters: slices.Clone(current.Characters)}
	for i := range base.Characters {
		cur := &base.Characters[i]
		old, _ := loaded.Character(cur.ID)
		keepArc[cur.ID] = older || byHand && cur.ArcState != old.ArcState
		if _, own := ch.References[cur.ID]; !own && sameRefs(cur.ReferenceImages, old.ReferenceImages) && replaced(old, made) {
			cur.ReferenceImages = nil // MergeChapter takes the new ones
		}
	}
	canon, err := base.MergeChapter(made, keepArc)
	if err != nil {
		return fail(err)
	}

	ch.Added, ch.References = nil, nil
	for _, c := range made.Characters {
		if _, known := ch.Start.Character(c.ID); !known {
			ch.Added = append(ch.Added, c.ID)
		}
		if inCanon, _ := canon.Character(c.ID); !sameRefs(inCanon.ReferenceImages, c.ReferenceImages) {
			if ch.References == nil {
				ch.References = map[string][]AssetRef{}
			}
			ch.References[c.ID] = c.ReferenceImages
		}
	}
	out := l
	out.Chapters = slices.Clone(l.Chapters)
	if byHand {
		for i := range out.Chapters {
			out.Chapters[i].restart()
		}
		if before != now {
			ch.restart() // the change came too late for this chapter
		}
	}
	if i := l.index(ch); i >= 0 {
		out.Chapters[i] = ch
	} else {
		out.Chapters = append(out.Chapters, ch)
	}
	if !older {
		out.ArcProject, out.ArcChapter = ch.ProjectID, ch.ChapterIndex
	}
	out.SHA256, err = canon.Fingerprint()
	if err != nil {
		return fail(err)
	}
	return canon, out, nil
}

func sameRefs(a, b []AssetRef) bool {
	return slices.EqualFunc(a, b, func(x, y AssetRef) bool { return x.Key == y.Key })
}

// replaced reports whether the chapter has other references for old. A run
// keeps to those it is given, so if none of them is left in made, all their
// files were gone from the store, or portraits were cut out of the whole
// pictures they were.
func replaced(old MangaCharacter, made CharacterBible) bool {
	c, _ := made.Character(old.ID)
	return len(old.ReferenceImages) > 0 && len(c.ReferenceImages) > 0 &&
		!slices.ContainsFunc(c.ReferenceImages, func(r AssetRef) bool {
			return slices.ContainsFunc(old.ReferenceImages, func(o AssetRef) bool { return o.Key == r.Key })
		})
}

// older reports whether ch comes before the chapter ArcState is from. Within
// a project the index tells. Projects have no order of their own, so between
// them it is the order in which the chapters were first drawn.
func (l CanonLog) older(ch CanonChapter) bool {
	if len(l.Chapters) == 0 {
		return false
	}
	if ch.ProjectID == l.ArcProject {
		return ch.ChapterIndex < l.ArcChapter
	}
	i := l.index(ch)
	return i >= 0 && i < l.index(CanonChapter{ProjectID: l.ArcProject, ChapterIndex: l.ArcChapter})
}

// CheckCast refuses made, the bible of a chapter that began from start, if it
// gives an id of the canon to somebody else, or another id to somebody in it.
// The chapter did not know those the canon got after start. The error is an
// ErrMixedCast.
func CheckCast(start, canon, made CharacterBible) error {
	mixed := func(format string, args ...any) error {
		return fmt.Errorf("%w: %w", ErrMixedCast, invalidf(format, args...))
	}
	names := func(c MangaCharacter) []string { return append([]string{c.Name}, c.Aliases...) }
	for _, c := range made.Characters {
		if _, known := start.Character(c.ID); known {
			continue
		}
		if cur, taken := canon.Character(c.ID); taken {
			if !slices.ContainsFunc(names(c), func(n string) bool { return slices.Contains(names(cur), n) }) {
				return mixed("id %q is %s in the canon and %s in this chapter", c.ID, cur.Name, c.Name)
			}
			continue
		}
		for _, cur := range canon.Characters {
			if _, known := start.Character(cur.ID); !known && cur.Name == c.Name {
				return mixed("%s is %q in the canon and %q in this chapter", c.Name, cur.ID, c.ID)
			}
		}
	}
	return nil
}
