package domain

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits of the continuity linter.
const (
	maxPanelBalloons   = 3
	maxCUBalloons      = 2
	maxECUBalloons     = 1
	maxBalloonRunesRU  = 90  // Russian words are longer and wrap worse
	maxBalloonRunesEN  = 110 // any text without Cyrillic
	accentPercent      = 30
	sameShotInARow     = 3
	minPagePanels      = 3
	maxPagePanels      = 6
	maxSplashPagePanel = 2
	splashPercent      = 20 // of the pages of a chapter
)

// LintRule numbers a rule of LintMangaChapter.
type LintRule string

const (
	RulePacing       LintRule = "R1"
	RuleSplash       LintRule = "R2"
	RuleShotVariety  LintRule = "R3"
	RuleBalloonCount LintRule = "R4"
	RuleCloseUp      LintRule = "R5"
	RuleLineLength   LintRule = "R6"
	RuleSpeaker      LintRule = "R7"
	RuleAccents      LintRule = "R8"
	RuleOneAction    LintRule = "R9"
	RuleKnownCast    LintRule = "R10"
)

// LintViolation is one broken rule. The message names ids and numbers, not
// the text of the story.
type LintViolation struct {
	Rule    LintRule `json:"rule"`
	Page    int      `json:"page"`
	PanelID string   `json:"panel_id,omitempty"` // empty if the whole page breaks it
	Message string   `json:"message"`
}

func (v LintViolation) String() string {
	at := fmt.Sprintf("page %d", v.Page)
	if v.PanelID != "" {
		at += ", panel " + v.PanelID
	}
	return fmt.Sprintf("%s (%s): %s", v.Rule, at, v.Message)
}

// LintMangaChapter checks a storyboard against the ten rules of
// docs/adr/0020-story-to-manga.md before anything is drawn:
//
//	R1  a regular page has 3–6 panels, exactly as many as its template holds
//	R2  a splash (climax) page has 1–2 panels; splash pages do not follow each
//	    other and are at most 20% of the chapter, a single one is always allowed
//	R3  no three panels in a row have the same shot type, across pages too
//	R4  a panel has at most 3 balloons
//	R5  a close-up has at most 2 balloons, an extreme close-up at most 1
//	R6  a balloon holds at most 90 characters in Russian, 110 in English
//	R7  a speaker is in the panel or the balloon is offscreen; only narration
//	    has no speaker
//	R8  at most 30% of a page's balloons are accents (shout, thought, whisper,
//	    narration); a single one is always allowed
//	R9  a panel shows exactly one action
//	R10 every character and speaker is in the character bible
//
// The chapter must have passed Validate and Prepare. The result depends only
// on the arguments and is in reading order; nil means the chapter is clean.
func LintMangaChapter(ch MangaChapter, bible CharacterBible) []LintViolation {
	var out []LintViolation
	var last ShotType
	inARow := 0
	splashes, afterSplash := 0, false
	allowedSplashes := max(1, len(ch.Pages)*splashPercent/100)
	for _, page := range ch.Pages {
		add := func(rule LintRule, panelID, format string, args ...any) {
			out = append(out, LintViolation{Rule: rule, Page: page.PageNumber, PanelID: panelID, Message: fmt.Sprintf(format, args...)})
		}
		lintPacing(page, add)
		isSplash := page.LayoutTemplate == LayoutSplash
		if isSplash {
			splashes++
			if afterSplash {
				add(RuleSplash, "", "two splash pages in a row, put a regular page between them")
			}
			if splashes > allowedSplashes {
				add(RuleSplash, "", "splash page %d of the chapter, at most %d of its %d pages may be", splashes, allowedSplashes, len(ch.Pages))
			}
		}
		afterSplash = isSplash
		balloons, accents := 0, 0
		for _, p := range page.Panels {
			if p.ShotType == last {
				inARow++
			} else {
				last, inARow = p.ShotType, 1
			}
			if inARow >= sameShotInARow {
				add(RuleShotVariety, p.PanelID, "panel %d in a row with shot type %s, at most %d may follow each other",
					inARow, p.ShotType, sameShotInARow-1)
			}
			for _, b := range p.Balloons {
				balloons++
				if b.Type != BalloonSpeech {
					accents++
				}
			}
			lintPanel(p, bible, add)
		}
		if allowed := max(1, balloons*accentPercent/100); accents > allowed {
			add(RuleAccents, "", "%d of %d balloons are shout, thought, whisper or narration, at most %d may be",
				accents, balloons, allowed)
		}
	}
	return out
}

type addViolation func(rule LintRule, panelID, format string, args ...any)

func lintPacing(page MangaPage, add addViolation) {
	n := len(page.Panels)
	if page.LayoutTemplate == LayoutSplash {
		if n < 1 || n > maxSplashPagePanel {
			add(RuleSplash, "", "a splash page has 1–%d panels, this one has %d", maxSplashPagePanel, n)
		}
		return
	}
	if n < minPagePanels || n > maxPagePanels {
		add(RulePacing, "", "a page has %d–%d panels, this one has %d", minPagePanels, maxPagePanels, n)
		return
	}
	if lo, hi, _ := page.LayoutTemplate.panelRange(); n < lo || n > hi {
		add(RulePacing, "", "template %s holds %d panels, the page has %d", page.LayoutTemplate, hi, n)
	}
}

func lintPanel(p MangaPanel, bible CharacterBible, add addViolation) {
	n := len(p.Balloons)
	if n > maxPanelBalloons {
		add(RuleBalloonCount, p.PanelID, "%d balloons, at most %d fit", n, maxPanelBalloons)
	}
	if p.ShotType == ShotCU && n > maxCUBalloons {
		add(RuleCloseUp, p.PanelID, "%d balloons cover the face of a close-up, at most %d fit", n, maxCUBalloons)
	}
	if p.ShotType == ShotECU && n > maxECUBalloons {
		add(RuleCloseUp, p.PanelID, "%d balloons cover the face of an extreme close-up, at most %d fits", n, maxECUBalloons)
	}
	for _, b := range p.Balloons {
		if got, limit := utf8.RuneCountInString(b.Text), balloonLimit(b.Text); got > limit {
			add(RuleLineLength, p.PanelID, "balloon %d has %d characters, at most %d fit: shorten or split it", b.Order, got, limit)
		}
		switch {
		case b.SpeakerID == "" && b.Type != BalloonNarration:
			add(RuleSpeaker, p.PanelID, "balloon %d (%s) has no speaker_id", b.Order, b.Type)
		case b.SpeakerID != "" && !p.Shows(b.SpeakerID) && !b.Offscreen:
			add(RuleSpeaker, p.PanelID, "speaker %q of balloon %d is not in the panel and the balloon is not offscreen", b.SpeakerID, b.Order)
		}
	}
	if !SingleAction(p.Action, bible) {
		add(RuleOneAction, p.PanelID, "action must describe exactly one moment in one sentence; write names in full, an initial may read as the end of a sentence")
	}
	unknown := map[string]bool{}
	check := func(id string) {
		if _, ok := bible.Character(id); !ok && !unknown[id] {
			unknown[id] = true
			add(RuleKnownCast, p.PanelID, "%q is not in the character bible", id)
		}
	}
	for _, c := range p.Characters {
		check(c.ID)
	}
	for _, b := range p.Balloons {
		if b.SpeakerID != "" {
			check(b.SpeakerID)
		}
	}
}

func balloonLimit(text string) int {
	if strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
		return maxBalloonRunesRU
	}
	return maxBalloonRunesEN
}

var (
	// clauseBreak always separates two clauses.
	clauseBreak = regexp.MustCompile(`[;\n]`)
	// sentenceBreak ends one sentence and starts another, unless its full
	// stop belongs to an abbreviation.
	sentenceBreak = regexp.MustCompile(`[.!?…]\s+\p{Lu}`)
	// actionSequence are words that put one moment after another. \b does
	// not know Cyrillic, hence the explicit letters.
	actionSequence = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(затем|потом|после чего|then|after that|afterwards)(?:[^\p{L}]|$)`)
	// nextInitial is one more initial right after the full stop of a letter.
	nextInitial = regexp.MustCompile(`^\.\s*\p{Lu}\.`)
	// nextWord captures the word after the full stop of a letter.
	nextWord = regexp.MustCompile(`^\.\s+(\p{L}+)`)
	// labelNoun is a noun at the end of a text whose next word is a letter
	// that labels it: "план Б", "Plan B". Only nouns that hardly ever stand
	// before a person's name are here.
	labelNoun = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:(?:план|вариант|витамин|пункт|сектор|букв|кнопк)\p{L}{0,2}|(?:plan|option|variant|vitamin|sector|button)s?)\s+$`)
)

// abbreviations are words that end with a full stop inside a sentence and are
// often followed by a capital letter, in lower case. A single letter counts
// only if it is written in lower case: "г. Москва" but not "план Г". "им." (named after) is
// left out: it is also a pronoun, and "помогает им. Рен уходит" is two actions.
var abbreviations = map[string]bool{
	// titles
	"проф": true, "акад": true, "доц": true, "д-р": true, "гр": true, "тов": true, "ген": true, "св": true,
	"mr": true, "mrs": true, "ms": true, "dr": true, "prof": true, "st": true, "rev": true,
	"gen": true, "col": true, "capt": true, "lt": true, "sgt": true,
	// places
	"г": true, "ул": true, "пл": true, "пр": true, "просп": true, "пер": true, "наб": true, "обл": true, "р": true,
	"о": true, "оз": true, "пос": true, "дер": true, "с": true, "д": true, "ст": true, "mt": true, "ave": true,
	// т. е., т. к., т. н., т. д.; i.e., e.g.
	"т": true, "е": true, "к": true, "н": true, "напр": true, "см": true, "e": true, "g": true, "vs": true,
}

// lastWord cuts the word at the end of text from what stands before it.
func lastWord(text string) (before, word string) {
	before = strings.TrimRightFunc(text, func(r rune) bool { return unicode.IsLetter(r) || r == '-' })
	word = strings.TrimLeft(text[len(before):], "-")
	return text[:len(text)-len(word)], word
}

func capitalLetter(word string) bool {
	first, size := utf8.DecodeRuneInString(word)
	return size > 0 && size == len(word) && unicode.IsUpper(first)
}

// abbreviation reports whether word is a known one. A single capital letter
// never is: it is an initial or a label.
func abbreviation(word string) bool {
	return !capitalLetter(word) && abbreviations[strings.ToLower(word)]
}

// abbreviated reports whether the full stop at byte dot of action belongs to
// an abbreviation or an initial.
func abbreviated(action string, dot int, bible CharacterBible) bool {
	before, word := lastWord(action[:dot])
	if capitalLetter(word) {
		return initial(before, action[dot:], bible)
	}
	return abbreviation(word)
}

// initial tells the initial of "А. Орлов" from the label of "план Б. Юна
// уходит", given the text on both sides of the letter. A capitalized word
// follows in both. The letter is an initial if it opens the action, stands
// next to another initial or after an abbreviated title, or if a name of the
// bible follows. The last sign fails after a noun that takes a label: in
// "план Б. Рен уходит" Рен is a character too. Anything else ends a sentence.
func initial(before, after string, bible CharacterBible) bool {
	if !strings.ContainsFunc(before, unicode.IsLetter) || nextInitial.MatchString(after) {
		return true
	}
	if title, ok := strings.CutSuffix(strings.TrimSpace(before), "."); ok {
		if _, word := lastWord(title); capitalLetter(word) || abbreviation(word) {
			return true
		}
	}
	next := nextWord.FindStringSubmatch(after)
	return next != nil && bible.hasName(next[1]) && !labelNoun.MatchString(before)
}

func endsSentence(action string, bible CharacterBible) bool {
	for _, at := range sentenceBreak.FindAllStringIndex(action, -1) {
		if action[at[0]] != '.' || !abbreviated(action, at[0], bible) {
			return true
		}
	}
	return false
}

// SingleAction reports whether an action describes one moment, as far as
// its wording shows: one sentence, without words that order events in time.
// The bible tells a name after an initial from the start of a new sentence.
// Two actions joined by a plain "and" pass; no word list tells them apart.
func SingleAction(action string, bible CharacterBible) bool {
	action = strings.TrimSpace(action)
	return action != "" && !clauseBreak.MatchString(action) && !endsSentence(action, bible) && !actionSequence.MatchString(action)
}
