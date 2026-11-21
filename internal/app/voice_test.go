package app_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Our own demo lines. The fake TTS speaks 14 characters a second, so the
// first takes exactly 4 s and the second 32/14 ≈ 2.286 s.
const (
	lineFourSec = "Рен ждал у ворот, пока фонари не погасли один за другим."
	lineShort   = "Дождь стучал по стеклу всё утро."
)

// shotsWriter returns one scene made of the given shots.
type shotsWriter struct{ shots []domain.Shot }

func (w shotsWriter) WriteScenes(_ context.Context, ch domain.Chapter, _ domain.StoryBible, _ domain.AdaptationMode) ([]domain.Scene, error) {
	shots := make([]domain.Shot, len(w.shots))
	for i, s := range w.shots {
		s.SceneID, s.Order, s.Status = "sc", i+1, domain.ShotPlanned
		if s.Tier == "" {
			s.Tier = domain.TierI2V
		}
		shots[i] = s
	}
	return []domain.Scene{{ID: "sc", ChapterID: ch.ID, Shots: shots}}, nil
}

func narrated(lines ...string) []domain.Line {
	out := make([]domain.Line, len(lines))
	for i, l := range lines {
		out[i] = domain.Line{Text: l}
	}
	return out
}

// spyVideo records the duration each clip was estimated and made for.
type spyVideo struct {
	fake.Video
	estimated map[string]float64
	animated  map[string]float64
}

func newSpyVideo() spyVideo {
	return spyVideo{estimated: map[string]float64{}, animated: map[string]float64{}}
}

func (v spyVideo) EstimateAnimate(ctx context.Context, req ports.AnimateRequest) (float64, error) {
	v.estimated[req.Shot.ID] = req.Shot.DurationSec
	return v.Video.EstimateAnimate(ctx, req)
}

func (v spyVideo) Animate(ctx context.Context, req ports.AnimateRequest) (ports.Generated, error) {
	v.animated[req.Shot.ID] = req.Shot.DurationSec
	return v.Video.Animate(ctx, req)
}

// The clip is estimated, billed and made for the length of the speech, not
// for the screenwriter's guess.
func TestShotDurationComesFromSpeech(t *testing.T) {
	tests := []struct {
		name    string
		planned float64
		lines   []string
		want    float64
	}{
		{"one line: speech plus padding", 10, []string{lineFourSec}, 4.5},
		{"two lines: plus the gap, rounded up", 3, []string{lineFourSec, lineShort}, 7.1},
		{"silent shot keeps the plan", 4, nil, 4},
		{"silent shot gets the floor", 0.5, nil, domain.MinShotSec},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, t.TempDir())
			video := newSpyVideo()
			p.Video = app.NewVideoRouter(video)
			p.Writer = shotsWriter{[]domain.Shot{{ID: "sh", DurationSec: tc.planned, Dialogue: narrated(tc.lines...)}}}

			res, err := p.RunChapter(context.Background(), project(), 1)
			if err != nil {
				t.Fatal(err)
			}
			shot := res.Scenes[0].Shots[0]
			if math.Abs(shot.DurationSec-tc.want) > 1e-9 {
				t.Errorf("shot duration = %v, want %v", shot.DurationSec, tc.want)
			}
			if video.estimated["sh"] != shot.DurationSec || video.animated["sh"] != shot.DurationSec {
				t.Errorf("clip estimated for %vs and made for %vs, shot lasts %vs",
					video.estimated["sh"], video.animated["sh"], shot.DurationSec)
			}
			for _, e := range res.Ledger.Entries {
				if e.Step == "animate" && math.Abs(e.CostUSD-fake.VideoUSDPerSec*tc.want) > 1e-9 {
					t.Errorf("clip billed $%.4f, want %vs × $%.2f", e.CostUSD, tc.want, fake.VideoUSDPerSec)
				}
			}
			if !shot.Rendered() || shot.Status != domain.ShotAnimated {
				t.Errorf("T2 shot ended in %s", shot.Status)
			}
		})
	}
}

// Speech comes first; the keyframe and the clip follow (ADR-0008).
func TestShotStepsRunVoiceFirst(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = shotsWriter{[]domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(lineFourSec, lineShort)}}}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, e := range res.Ledger.Entries {
		steps = append(steps, e.Step)
	}
	if got, want := strings.Join(steps, " "), "speech speech keyframe animate"; got != want {
		t.Fatalf("steps ran as %q, want %q", got, want)
	}
}

// renamedSpeech is another TTS provider that speaks at the given pace
// relative to the fake.
type renamedSpeech struct {
	fake.Speech
	name string
	pace float64
}

func (s renamedSpeech) Name() string { return s.name }

func (s renamedSpeech) Duration(audio []byte) (float64, error) {
	sec, err := s.Speech.Duration(audio)
	return sec * s.pace, err
}

// The duration is part of the clip's cache key: new audio of the same
// length keeps the clip, audio of another length makes a new one. A rerun
// with the same audio pays nothing.
func TestAnimateKeyFollowsSpeechDuration(t *testing.T) {
	root := t.TempDir()
	paid := func(speech ports.SpeechSynth) string {
		t.Helper()
		p := newPipeline(t, root)
		p.Speech = speech
		p.Writer = shotsWriter{[]domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(lineFourSec)}}}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		for _, e := range res.Ledger.Entries {
			if !e.Cached {
				steps = append(steps, e.Step)
			}
		}
		return strings.Join(steps, " ")
	}

	if got := paid(fake.Speech{}); got != "speech keyframe animate" {
		t.Fatalf("first run paid for %q", got)
	}
	if got := paid(fake.Speech{}); got != "" {
		t.Fatalf("rerun must be served from cache, paid for %q", got)
	}
	if got := paid(renamedSpeech{name: "other-tts", pace: 1}); got != "speech" {
		t.Errorf("another provider, same length: paid for %q, want only the speech", got)
	}
	if got := paid(renamedSpeech{name: "slow-tts", pace: 1.5}); got != "speech keyframe animate" {
		t.Errorf("another length: paid for %q, want speech and a new keyframe and clip", got)
	}
}

// A rejected shot is voiced anew, not served the old audio.
func TestNewTakeRevoicesShot(t *testing.T) {
	root := t.TempDir()
	run := func(take int) app.Ledger {
		t.Helper()
		p := newPipeline(t, root)
		p.Writer = shotsWriter{[]domain.Shot{{ID: "sh", DurationSec: 4, Tier: domain.TierStillMotion, Take: take, Dialogue: narrated(lineShort)}}}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return res.Ledger
	}
	run(0)
	for _, e := range run(1).Entries {
		if e.Step == "speech" && e.Cached {
			t.Fatal("a new take reused the old audio")
		}
	}
}

// badLengthSpeech is a TTS whose audio length cannot be read.
type badLengthSpeech struct{ fake.Speech }

var errUnreadableAudio = errors.New("unreadable audio")

func (badLengthSpeech) Duration([]byte) (float64, error) { return 0, errUnreadableAudio }

// Nothing is drawn or animated for a shot whose duration is unknown or too
// long: the expensive steps wait for the cheap one.
func TestBadSpeechStopsBeforeKeyframe(t *testing.T) {
	long := strings.Repeat(lineFourSec+" ", 5) // 285 characters: 20.4 s of speech
	tests := []struct {
		name   string
		line   string
		speech func(m *meter) ports.SpeechSynth
		want   error
	}{
		{"speech longer than a shot", long, func(m *meter) ports.SpeechSynth { return meteredSpeech{SpeechSynth: fake.Speech{}, m: m} }, domain.ErrSpeechTooLong},
		{"audio length unreadable", lineShort, func(m *meter) ports.SpeechSynth { return meteredSpeech{SpeechSynth: badLengthSpeech{}, m: m} }, errUnreadableAudio},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), 10)
			p.Speech = tc.speech(m)
			p.Writer = shotsWriter{[]domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(tc.line)}}}
			res, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if m.calls != 1 {
				t.Errorf("provider calls = %d, want only the speech", m.calls)
			}
			if n := len(res.Ledger.Entries); n != 1 || res.Ledger.Entries[0].Step != "speech" {
				t.Errorf("ledger = %+v, want the paid speech only", res.Ledger.Entries)
			}
		})
	}
}
