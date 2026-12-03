// Package fake provides deterministic, offline implementations of every
// generative port. They let the whole pipeline run in tests and in CI
// without API keys or GPUs. Real providers live next to this package.
package fake

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/png"
	"math"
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

// imageProvider is part of every image cache key. v2 is a PNG; v1 was the
// text blobs FAKE-KEYFRAME and FAKE-SHEET, which no longer decode, and
// must not be served from an old out/ cache.
const imageProvider = "fake-image/v2"

// Images returns deterministic PNG keyframes and character sheets.
type Images struct{}

func (Images) Name() string { return imageProvider }

// EstimateKeyframe is exact: the fake bills a flat price per keyframe.
func (Images) EstimateKeyframe(context.Context, ports.KeyframeRequest) (float64, error) {
	return KeyframeUSD, nil
}

// Keyframe writes a deterministic PNG, 1080 by 1920. That is vertical Full
// HD, 9:16. The project stores the aspect, not a pixel size; 1080x1920 is
// the vertical master ffmpeg can consume without a resize. The same shot id
// always yields the same bytes, so a later step that hashes the keyframe
// stays cached.
func (Images) Keyframe(_ context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, keyframeImage(req.Shot.ID)); err != nil {
		return ports.Generated{}, fmt.Errorf("%s: encode keyframe: %w", imageProvider, err)
	}
	return ports.Generated{
		Data: buf.Bytes(), ContentType: "image/png",
		Provider: imageProvider, CostUSD: KeyframeUSD,
	}, nil
}

// EstimateCharacterSheet is exact: the fake bills a flat price per sheet.
func (Images) EstimateCharacterSheet(context.Context, ports.CharacterSheetRequest) (float64, error) {
	return CharacterSheetUSD, nil
}

func (Images) CharacterSheet(_ context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	var buf bytes.Buffer
	// Style and appearance are the fields the port says change the picture.
	// Length-prefix each one: joining with a newline collides, because
	// style "a\nb" + appearance "c" and style "a" + appearance "b\nc"
	// are both the string "a\nb\nc".
	if err := png.Encode(&buf, keyframeImage(sheetSeed(req.Style, req.Appearance))); err != nil {
		return ports.Generated{}, fmt.Errorf("%s: encode character sheet: %w", imageProvider, err)
	}
	return ports.Generated{
		Data: buf.Bytes(), ContentType: "image/png",
		Provider: imageProvider, CostUSD: CharacterSheetUSD,
	}, nil
}

// sheetSeed encodes style and appearance so two different pairs never share
// a seed. The decimal length is the byte count, which makes the encoding
// unambiguous: the first number says exactly where the style ends.
func sheetSeed(style, appearance string) string {
	return fmt.Sprintf("%d\n%s%d\n%s", len(style), style, len(appearance), appearance)
}

// keyframeWidth and keyframeHeight are the vertical 9:16 frame.
const (
	keyframeWidth  = 1080
	keyframeHeight = 1920
)

// keyframeImage is one flat color chosen from shotID. A paletted image keeps
// the two million pixels at index 0, so the PNG stays small and encoding
// does not recolor them. The same id is the same color, hence the same bytes.
func keyframeImage(shotID string) *image.Paletted {
	h := fnv.New64a()
	_, _ = h.Write([]byte(shotID))
	sum := h.Sum64()
	c := color.NRGBA{
		R: uint8(sum),
		G: uint8(sum >> 8),
		B: uint8(sum >> 16),
		A: 0xff,
	}
	return image.NewPaletted(image.Rect(0, 0, keyframeWidth, keyframeHeight), color.Palette{c})
}

// clipMP4 is a 2-second 144x256 H.264 test pattern, our own asset made
// with ffmpeg's testsrc2. Every fake clip is these bytes, so the real
// assembler cuts it like a video model's clip
// (docs/adr/0017-assembler-motion-clips-music.md).
//
//go:embed clip.mp4
var clipMP4 []byte

// videoProvider is part of the animate cache key. v2 returns a playable
// mp4; v1 was a text blob, which the assembler cannot cut.
const videoProvider = "fake-i2v/v2"

// Video is a fake image-to-video provider for T2 and T3.
type Video struct{}

func (Video) Name() string { return videoProvider }

func (Video) Supports(t domain.RenderTier) bool { return t.NeedsVideoModel() }

// EstimateAnimate is exact: the fake bills per second of the shot.
func (Video) EstimateAnimate(_ context.Context, req ports.AnimateRequest) (float64, error) {
	return videoCost(req), nil
}

func (Video) Animate(_ context.Context, req ports.AnimateRequest) (ports.Generated, error) {
	return ports.Generated{
		Data: bytes.Clone(clipMP4), ContentType: "video/mp4",
		Provider: videoProvider, CostUSD: videoCost(req),
	}, nil
}

func videoCost(req ports.AnimateRequest) float64 { return VideoUSDPerSec * req.Shot.DurationSec }

// Assembler is the offline stand-in for the ffmpeg cutter. It does not
// produce a playable file; the CLI wires adapters/ffmpeg instead, and tests
// that do not care about the bytes use this so they need no ffmpeg binary.
type Assembler struct{}

func (Assembler) Name() string { return "fake-assemble" }

// EstimateAssemble is exact: the stand-in bills nothing.
func (Assembler) EstimateAssemble(context.Context, ports.AssembleRequest) (float64, error) {
	return 0, nil
}

func (Assembler) Assemble(_ context.Context, req ports.AssembleRequest) (ports.Generated, error) {
	var b strings.Builder
	b.WriteString("FAKE-MP4")
	for _, s := range req.Shots {
		fmt.Fprintf(&b, "\n%s %.3f %d %d", s.ID, s.DurationSec, len(s.Image), len(s.Clip))
	}
	fmt.Fprintf(&b, "\nmusic %d", len(req.Music))
	return ports.Generated{
		Data: []byte(b.String()), ContentType: "video/mp4", Provider: "fake-assemble",
	}, nil
}

// SpeechCharsPerSec is the speaking rate of the fake TTS, close to calm
// Russian narration.
const SpeechCharsPerSec = 14.0

// speechSampleRate is 24 kHz, the same rate the cloud TTS adapters wrap
// (elevenlabs pcm_24000). It divides a millisecond into 24 frames, so a
// duration rounded to a millisecond is an exact frame count.
const speechSampleRate = 24000

// speechProvider is part of the speech cache key. v2 is 16-bit PCM WAV;
// v1 was a text blob, which no longer decodes, and must not be served.
const speechProvider = "fake-tts/v2"

// Speech is a fake TTS. It writes silent PCM WAV whose length is SpeechSec,
// so the pipeline's timing math runs on audio a later ffmpeg step can read.
type Speech struct{}

func (Speech) Name() string { return speechProvider }

// EstimateSpeak is exact: the fake bills per character of the line.
func (Speech) EstimateSpeak(_ context.Context, req ports.SpeechRequest) (float64, error) {
	return speechCost(req), nil
}

func (Speech) Speak(_ context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	frames := speechFrames(SpeechSec(req.Text))
	pcm := make([]byte, frames*2) // 16-bit mono silence
	return ports.Generated{
		Data: encodePCM(pcm, speechSampleRate), ContentType: "audio/wav",
		Provider: speechProvider, CostUSD: speechCost(req),
	}, nil
}

// Duration reads the length back from the WAV Speak made.
func (Speech) Duration(audio []byte) (float64, error) {
	sec, err := wavDuration(audio)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", speechProvider, err)
	}
	return sec, nil
}

// speechFrames is the number of PCM frames in sec. SpeechSec is already
// rounded to a millisecond, and speechSampleRate is a multiple of 1000, so
// this is exact.
func speechFrames(sec float64) int {
	ms := int(math.Round(sec * 1000))
	return ms * speechSampleRate / 1000
}

// encodePCM wraps little-endian 16-bit mono PCM in a canonical WAV header.
func encodePCM(pcm []byte, sampleRate int) []byte {
	const channels, bits = 1, 16
	blockAlign := channels * bits / 8
	out := make([]byte, 44+len(pcm))
	copy(out, "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16) // fmt chunk size
	binary.LittleEndian.PutUint16(out[20:], 1)  // PCM
	binary.LittleEndian.PutUint16(out[22:], channels)
	binary.LittleEndian.PutUint32(out[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(out[28:], uint32(sampleRate*blockAlign))
	binary.LittleEndian.PutUint16(out[32:], uint16(blockAlign))
	binary.LittleEndian.PutUint16(out[34:], bits)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	copy(out[44:], pcm)
	return out
}

// wavDuration returns the length in seconds of a PCM WAV file.
func wavDuration(audio []byte) (float64, error) {
	if len(audio) < 12 || string(audio[0:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
		return 0, fmt.Errorf("not a PCM WAV file (%d bytes)", len(audio))
	}
	var rate uint32
	var blockAlign uint16
	var sawFmt bool
	for pos := 12; pos+8 <= len(audio); {
		id := string(audio[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(audio[pos+4 : pos+8]))
		body := pos + 8
		if body+size > len(audio) {
			return 0, fmt.Errorf("%s chunk overruns the file", id)
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return 0, fmt.Errorf("short fmt chunk")
			}
			if format := binary.LittleEndian.Uint16(audio[body:]); format != 1 {
				return 0, fmt.Errorf("audio format %d is not PCM", format)
			}
			rate = binary.LittleEndian.Uint32(audio[body+4:])
			blockAlign = binary.LittleEndian.Uint16(audio[body+12:])
			sawFmt = true
		case "data":
			if !sawFmt || rate == 0 || blockAlign == 0 {
				return 0, fmt.Errorf("data chunk before a valid fmt chunk")
			}
			if size == 0 || size%int(blockAlign) != 0 {
				return 0, fmt.Errorf("%d data bytes is not a whole number of %d-byte frames", size, blockAlign)
			}
			return float64(size) / float64(rate*uint32(blockAlign)), nil
		}
		pos = body + size + size%2 // chunks are word-aligned
	}
	return 0, fmt.Errorf("no data chunk")
}

// SpeechSec is how long the fake TTS speaks text, to the millisecond.
func SpeechSec(text string) float64 {
	sec := float64(utf8.RuneCountInString(text)) / SpeechCharsPerSec
	return math.Round(max(sec, 0.3)*1000) / 1000
}

func speechCost(req ports.SpeechRequest) float64 {
	return SpeechUSDPerRun * float64(utf8.RuneCountInString(req.Text))
}
