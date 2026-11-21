// Package fake provides deterministic, offline implementations of every
// generative port. They let the whole pipeline run in tests and in CI
// without API keys or GPUs. Real providers live next to this package.
package fake

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Prices mimic real providers so ledger math is exercised. They are
// illustrative, not quotes.
const (
	KeyframeUSD       = 0.04
	CharacterSheetUSD = 0.08
	VideoUSDPerSec    = 0.11
	SpeechUSDPerRun   = 0.00002
)

// LLMProvider is the provider name the fake LLM steps report. They run no
// model and bill nothing, so a fake run spends only on image, video and TTS.
// It is part of the LLM cache keys: bump the version when the shape of the
// bible or scenes changes, so a cached result in the old shape, which no
// longer decodes, is not served (v2: characters lost voice_id; v3: the
// screenwriter keeps to the target length).
const LLMProvider = "fake-llm/v3"

// llmCall is what one fake LLM call reports: one free attempt, accepted.
func llmCall() ports.LLMCall {
	return ports.LLMCall{Provider: LLMProvider, Attempts: []ports.LLMAttempt{{}}}
}

// Analyzer treats capitalised words seen at least twice mid-sentence as
// character names. Good enough to drive the pipeline; not real NLP.
type Analyzer struct{}

func (Analyzer) Name() string { return LLMProvider }

// EstimateBible is exact: the fake analyzer is free.
func (Analyzer) EstimateBible(context.Context, []domain.Chapter, domain.StoryBible) (float64, error) {
	return 0, nil
}

func (Analyzer) ExtractBible(_ context.Context, chapters []domain.Chapter, prev domain.StoryBible) (domain.StoryBible, ports.LLMCall, error) {
	counts := map[string]int{}
	first := map[string]int{}
	pos := 0
	for _, ch := range chapters {
		for _, name := range midSentenceCapitalised(ch.Text) {
			counts[name]++
			if _, ok := first[name]; !ok {
				first[name] = pos
			}
			pos++
		}
	}
	var names []string
	for n, c := range counts {
		if c >= 2 {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool { return first[names[i]] < first[names[j]] })

	out := prev
	out.Version = prev.Version + 1
	out.Characters = append([]domain.Character(nil), prev.Characters...)
	known := map[string]bool{}
	for _, c := range out.Characters {
		known[c.Name] = true
	}
	for _, n := range names {
		if known[n] {
			continue
		}
		id := fmt.Sprintf("char-%d", len(out.Characters)+1)
		out.Characters = append(out.Characters, domain.Character{
			ID: id, Name: n, Appearance: "TBD: describe " + n,
		})
		known[n] = true
	}
	return out, llmCall(), nil
}

func midSentenceCapitalised(text string) []string {
	var out []string
	sentenceStart := true
	for _, field := range strings.FieldsFunc(text, unicode.IsSpace) {
		word := strings.TrimFunc(field, func(r rune) bool { return !unicode.IsLetter(r) })
		r, _ := utf8.DecodeRuneInString(word)
		if !sentenceStart && utf8.RuneCountInString(word) >= 3 && unicode.IsUpper(r) {
			out = append(out, word)
		}
		last, _ := utf8.DecodeLastRuneInString(field)
		sentenceStart = strings.ContainsRune(".!?…", last) || field == "—" || field == "-"
	}
	return out
}

// Screenwriter makes one shot per paragraph and one scene per four shots.
// Every fourth shot is rendered as T2 to exercise the video path. It
// ignores the target duration: shots are 4 seconds each.
type Screenwriter struct{}

func (Screenwriter) Name() string { return LLMProvider }

// EstimateScenes is exact: the fake screenwriter is free.
func (Screenwriter) EstimateScenes(context.Context, ports.ScenesRequest) (float64, error) {
	return 0, nil
}

func (Screenwriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	ch, bible, mode := req.Chapter, req.Bible, req.Mode
	var paras []string
	for _, p := range strings.Split(ch.Text, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			paras = append(paras, p)
		}
	}
	if len(paras) == 0 {
		return nil, ports.LLMCall{}, fmt.Errorf("chapter %d is empty", ch.Index)
	}

	// Like a real screenwriter asked for TargetSec, the fake stops planning
	// once the next shot would take the chapter past it.
	var scenes []domain.Scene
	planned := 0.0
	for i, p := range paras {
		shot := domain.Shot{
			DurationSec: 4,
			Tier:        domain.TierStillMotion,
			Camera:      "medium",
			Action:      clip(p, 120),
			Status:      domain.ShotPlanned,
		}
		if (i+1)%4 == 0 {
			shot.Tier = domain.TierI2V
		}
		for _, c := range bible.Characters {
			if strings.Contains(p, c.Name) {
				shot.Characters = append(shot.Characters, c.ID)
			}
		}
		switch {
		case mode == domain.ModeRecap:
			shot.Dialogue = []domain.Line{{Text: clip(p, 200)}}
		case strings.HasPrefix(p, "—") && len(shot.Characters) > 0:
			shot.Dialogue = []domain.Line{{CharacterID: shot.Characters[0], Text: clip(strings.TrimPrefix(p, "—"), 200)}}
		}
		est := plannedSec(shot)
		if req.TargetSec > 0 && planned > 0 && planned+est > req.TargetSec {
			break
		}
		planned += est

		if i%4 == 0 {
			scenes = append(scenes, domain.Scene{
				ID: fmt.Sprintf("%s-sc%d", ch.ID, len(scenes)+1), ChapterID: ch.ID, Summary: clip(p, 80),
			})
		}
		sc := &scenes[len(scenes)-1]
		shot.ID = fmt.Sprintf("%s-sh%d", sc.ID, len(sc.Shots)+1)
		shot.SceneID = sc.ID
		shot.Order = len(sc.Shots) + 1
		sc.Shots = append(sc.Shots, shot)
	}
	return scenes, llmCall(), nil
}

// plannedSec is how long a shot will last once the fake TTS voices it.
func plannedSec(s domain.Shot) float64 {
	if len(s.Dialogue) == 0 {
		return s.DurationSec
	}
	sec := domain.SpeechPadSec
	for _, l := range s.Dialogue {
		sec += SpeechSec(l.Text) + domain.LineGapSec
	}
	return max(sec-domain.LineGapSec, domain.MinShotSec)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// Images returns placeholder keyframes and character sheets.
type Images struct{}

func (Images) Name() string { return "fake-image" }

// EstimateKeyframe is exact: the fake bills a flat price per keyframe.
func (Images) EstimateKeyframe(context.Context, ports.KeyframeRequest) (float64, error) {
	return KeyframeUSD, nil
}

func (Images) Keyframe(_ context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	return ports.Generated{
		Data: []byte("FAKE-KEYFRAME " + req.Shot.ID), ContentType: "image/png",
		Provider: "fake-image", CostUSD: KeyframeUSD,
	}, nil
}

// EstimateCharacterSheet is exact: the fake bills a flat price per sheet.
func (Images) EstimateCharacterSheet(context.Context, ports.CharacterSheetRequest) (float64, error) {
	return CharacterSheetUSD, nil
}

func (Images) CharacterSheet(_ context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	return ports.Generated{
		Data: []byte("FAKE-SHEET " + req.Appearance), ContentType: "image/png",
		Provider: "fake-image", CostUSD: CharacterSheetUSD,
	}, nil
}

// Video is a fake image-to-video provider for T2 and T3.
type Video struct{}

func (Video) Name() string { return "fake-i2v" }

func (Video) Supports(t domain.RenderTier) bool { return t.NeedsVideoModel() }

// EstimateAnimate is exact: the fake bills per second of the shot.
func (Video) EstimateAnimate(_ context.Context, req ports.AnimateRequest) (float64, error) {
	return videoCost(req), nil
}

func (Video) Animate(_ context.Context, req ports.AnimateRequest) (ports.Generated, error) {
	return ports.Generated{
		Data: []byte("FAKE-CLIP " + req.Shot.ID), ContentType: "video/mp4",
		Provider: "fake-i2v", CostUSD: videoCost(req),
	}, nil
}

func videoCost(req ports.AnimateRequest) float64 { return VideoUSDPerSec * req.Shot.DurationSec }

// SpeechCharsPerSec is the speaking rate of the fake TTS, close to calm
// Russian narration.
const SpeechCharsPerSec = 14.0

// speechHeader starts every fake audio blob; the length in seconds follows.
const speechHeader = "FAKE-SPEECH "

// Speech is a fake TTS. Its "audio" is text that carries a plausible length
// derived from the line, so the pipeline's timing math runs on real
// numbers.
type Speech struct{}

func (Speech) Name() string { return "fake-tts" }

// EstimateSpeak is exact: the fake bills per character of the line.
func (Speech) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return speechCost(req), nil
}

func (Speech) Speak(_ context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	sec := SpeechSec(req.Text)
	voice := req.Voice
	if voice == "" {
		voice = "default:" + req.Speaker
	}
	data := fmt.Sprintf("%s%s\n%s: %s", speechHeader, strconv.FormatFloat(sec, 'f', 3, 64), voice, req.Text)
	return ports.Generated{
		Data: []byte(data), ContentType: "audio/wav",
		Provider: "fake-tts", CostUSD: speechCost(req),
	}, nil
}

// Duration reads the length back from the blob Speak made.
func (Speech) Duration(audio []byte) (float64, error) {
	head, _, ok := strings.Cut(string(audio), "\n")
	num, found := strings.CutPrefix(head, speechHeader)
	if !ok || !found {
		return 0, fmt.Errorf("fake-tts: not fake speech audio (%d bytes)", len(audio))
	}
	sec, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0, fmt.Errorf("fake-tts: audio length: %w", err)
	}
	return sec, nil
}

// SpeechSec is how long the fake TTS speaks text, to the millisecond.
func SpeechSec(text string) float64 {
	sec := float64(utf8.RuneCountInString(text)) / SpeechCharsPerSec
	return math.Round(max(sec, 0.3)*1000) / 1000
}

func speechCost(req ports.SpeechRequest) float64 {
	return SpeechUSDPerRun * float64(utf8.RuneCountInString(req.Text))
}
