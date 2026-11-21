// Package fake provides deterministic, offline implementations of every
// generative port. They let the whole pipeline run in tests and in CI
// without API keys or GPUs. Real providers live next to this package.
package fake

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Prices mimic real providers so ledger math is exercised. They are
// illustrative, not quotes.
const (
	KeyframeUSD     = 0.04
	VideoUSDPerSec  = 0.11
	SpeechUSDPerRun = 0.00002
)

// LLMProvider is the provider name the fake LLM steps report. They run no
// model and bill nothing, so a fake run spends only on image, video and TTS.
const LLMProvider = "fake-llm"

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
			ID: id, Name: n, Appearance: "TBD: describe " + n, VoiceID: "voice-" + id,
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

	var scenes []domain.Scene
	for i, p := range paras {
		if i%4 == 0 {
			scenes = append(scenes, domain.Scene{
				ID: fmt.Sprintf("%s-sc%d", ch.ID, len(scenes)+1), ChapterID: ch.ID, Summary: clip(p, 80),
			})
		}
		sc := &scenes[len(scenes)-1]
		shot := domain.Shot{
			ID:          fmt.Sprintf("%s-sh%d", sc.ID, len(sc.Shots)+1),
			SceneID:     sc.ID,
			Order:       len(sc.Shots) + 1,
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
		sc.Shots = append(sc.Shots, shot)
	}
	return scenes, llmCall(), nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// Images returns a placeholder keyframe.
type Images struct{}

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

// Speech is a fake TTS.
type Speech struct{}

// EstimateSpeak is exact: the fake bills per character of the line.
func (Speech) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return speechCost(req), nil
}

func (Speech) Speak(_ context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	return ports.Generated{
		Data: []byte("FAKE-SPEECH " + req.VoiceID + ": " + req.Text), ContentType: "audio/wav",
		Provider: "fake-tts", CostUSD: speechCost(req),
	}, nil
}

func speechCost(req ports.SpeechRequest) float64 {
	return SpeechUSDPerRun * float64(utf8.RuneCountInString(req.Text))
}
