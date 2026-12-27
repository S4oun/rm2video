package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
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
type shotsWriter struct {
	fake.Screenwriter
	shots []domain.Shot
}

// Name depends on the shots: the writer's output does, and the name is part
// of the scenes cache key.
func (w shotsWriter) Name() string {
	raw, _ := json.Marshal(w.shots)
	h := sha256.Sum256(raw)
	return "shots-writer-" + hex.EncodeToString(h[:8])
}

func (w shotsWriter) WriteScenes(_ context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	ch := req.Chapter
	shots := make([]domain.Shot, len(w.shots))
	for i, s := range w.shots {
		s.SceneID, s.Order, s.Status = "sc", i+1, domain.ShotPlanned
		if s.Tier == "" {
			s.Tier = domain.TierI2V
		}
		shots[i] = s
	}
	return []domain.Scene{{ID: "sc", ChapterID: ch.ID, Shots: shots}}, ports.LLMCall{Provider: w.Name()}, nil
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
		{"short silent shot keeps the plan", 0.5, nil, 0.5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, t.TempDir())
			video := newSpyVideo()
			p.Video = app.NewVideoRouter(video)
			p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: tc.planned, Dialogue: narrated(tc.lines...)}}}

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

// Every shot of the chapter is voiced before any is drawn (ADR-0009).
func TestChapterIsVoicedBeforeAnyKeyframe(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = shotsWriter{shots: []domain.Shot{
		{ID: "a", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineShort)},
		{ID: "b", DurationSec: 4, Dialogue: narrated(lineFourSec)},
	}}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, e := range shotEntries(res.Ledger) {
		steps = append(steps, e.ShotID+":"+e.Step)
	}
	if got, want := strings.Join(steps, " "), "a:speech b:speech a:keyframe b:keyframe b:animate"; got != want {
		t.Fatalf("steps ran as %q, want %q", got, want)
	}
}

// Speech comes first; the keyframe and the clip follow (ADR-0009).
func TestShotStepsRunVoiceFirst(t *testing.T) {
	p := newPipeline(t, t.TempDir())
	p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(lineFourSec, lineShort)}}}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, e := range shotEntries(res.Ledger) {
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

// The duration is part of the clip's cache key, not the keyframe's: new
// audio of the same length keeps the clip, audio of another length makes a
// new clip for the same keyframe. A rerun with the same audio pays nothing.
func TestAnimateKeyFollowsSpeechDuration(t *testing.T) {
	root := t.TempDir()
	paid := func(speech ports.SpeechSynth) string {
		t.Helper()
		p := newPipeline(t, root)
		p.Speech = speech
		p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(lineFourSec)}}}
		res, err := p.RunChapter(context.Background(), project(), 1)
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		for _, e := range shotEntries(res.Ledger) {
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
	// The keyframe does not depend on the duration and stays cached.
	if got := paid(renamedSpeech{name: "slow-tts", pace: 1.5}); got != "speech animate" {
		t.Errorf("another length: paid for %q, want speech and a new clip", got)
	}
}

// A rejected shot is voiced anew, not served the old audio.
func TestNewTakeRevoicesShot(t *testing.T) {
	root := t.TempDir()
	run := func(take int) app.Ledger {
		t.Helper()
		p := newPipeline(t, root)
		p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Tier: domain.TierStillMotion, Take: take, Dialogue: narrated(lineShort)}}}
		forgetSaved(t, root) // or the saved take would be continued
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
	tooMuchText := strings.Repeat(lineFourSec+" ", 5) // 285 characters, over MaxShotSpeechRunes
	slowLine := strings.Repeat(lineFourSec+" ", 3)    // 171 characters: 12.2s, 24.4s at half speed
	tests := []struct {
		name      string
		line      string
		speech    func(m *meter) ports.SpeechSynth
		want      error
		wantCalls int // 0: refused in the plan, before anything is voiced
	}{
		{"plan with more text than a shot holds", tooMuchText, func(m *meter) ports.SpeechSynth {
			return meteredSpeech{SpeechSynth: fake.Speech{}, m: m}
		}, domain.ErrSpeechTooLong, 0},
		{"audio longer than a shot", slowLine, func(m *meter) ports.SpeechSynth {
			return meteredSpeech{SpeechSynth: renamedSpeech{name: "slow-tts", pace: 2}, m: m}
		}, domain.ErrSpeechTooLong, 1},
		{"audio length unreadable", lineShort, func(m *meter) ports.SpeechSynth {
			return meteredSpeech{SpeechSynth: badLengthSpeech{}, m: m}
		}, errUnreadableAudio, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), 10)
			p.Speech = tc.speech(m)
			p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(tc.line)}}}
			res, err := p.RunChapter(context.Background(), project(), 1)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if m.calls != tc.wantCalls {
				t.Errorf("provider calls = %d, want %d", m.calls, tc.wantCalls)
			}
			for _, e := range shotEntries(res.Ledger) {
				if e.Step != "speech" {
					t.Errorf("shot ledger has %s; nothing may be drawn", e.Step)
				}
			}
		})
	}
}

// The voice is cast in the project and reaches the TTS. A recast with the
// same length re-voices the shot but keeps its keyframe and clip.
func TestRecastRevoicesWithoutRedrawing(t *testing.T) {
	root := t.TempDir()
	run := func(cast domain.VoiceCast) (app.Result, *recordingSpeech) {
		t.Helper()
		p := newPipeline(t, root)
		speech := &recordingSpeech{}
		p.Speech = speech
		p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: []domain.Line{
			{CharacterID: "char-1", Text: lineFourSec}, {Text: lineShort},
		}}}}
		proj := project()
		proj.Voices = cast
		res, err := p.RunChapter(context.Background(), proj, 1)
		if err != nil {
			t.Fatal(err)
		}
		return res, speech
	}
	_, first := run(domain.VoiceCast{Narrator: "narrator-a", Characters: map[string]string{"char-1": "aki-a"}})
	if got := strings.Join(first.voices, " "); got != "aki-a narrator-a" {
		t.Errorf("TTS got voices %q, want the cast", got)
	}
	res, _ := run(domain.VoiceCast{Narrator: "narrator-a", Characters: map[string]string{"char-1": "aki-b"}})
	var paid []string
	hits := 0
	for _, e := range shotEntries(res.Ledger) {
		if e.Cached {
			hits++
		} else {
			paid = append(paid, e.Step)
		}
	}
	// Only Аки's line is new; the narrator line, keyframe and clip are cached.
	if got := strings.Join(paid, " "); got != "speech" || hits != 3 {
		t.Errorf("recast paid for %q with %d cache hits, want only one speech and 3 hits", got, hits)
	}
}

// recordingSpeech is the fake TTS, remembering the voices it was asked for.
type recordingSpeech struct {
	fake.Speech
	voices []string
}

func (r *recordingSpeech) Speak(ctx context.Context, req ports.SpeechRequest) (ports.Generated, error) {
	r.voices = append(r.voices, req.Voice)
	return r.Speech.Speak(ctx, req)
}

// Line timings are saved with the scenes, for subtitles and assembly.
func TestLineTimingsAreSaved(t *testing.T) {
	root := t.TempDir()
	p := newPipeline(t, root)
	p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineFourSec, lineShort)}}}
	if _, err := p.RunChapter(context.Background(), project(), 1); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "projects", "demo", "chapter-001.scenes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scenes []domain.Scene
	if err := json.Unmarshal(raw, &scenes); err != nil {
		t.Fatal(err)
	}
	lines := scenes[0].Shots[0].Dialogue
	if lines[0].StartSec != 0.25 || lines[0].DurationSec != 4 || lines[0].AudioKey == "" {
		t.Errorf("first line saved as %+v", lines[0])
	}
	if want := 0.25 + 4 + domain.LineGapSec; math.Abs(lines[1].StartSec-want) > 1e-9 || lines[1].DurationSec != fake.SpeechSec(lineShort) {
		t.Errorf("second line saved as %+v, want start %v", lines[1], want)
	}
	if _, err := p.Store.Get(context.Background(), lines[1].AudioKey); err != nil {
		t.Errorf("audio key %q does not open: %v", lines[1].AudioKey, err)
	}
	// Assembly (0.8) may also rely on order: the i-th speech asset of a
	// shot is the i-th line.
	var speech []string
	for _, a := range scenes[0].Shots[0].Assets {
		if a.Kind == domain.AssetSpeech {
			speech = append(speech, a.Key)
		}
	}
	if len(speech) != 2 || speech[0] != lines[0].AudioKey || speech[1] != lines[1].AudioKey {
		t.Errorf("speech assets %v do not follow the lines", speech)
	}
}

// A chapter that runs over its target stops after the cheap speech, before
// any keyframe or clip is paid for.
func TestChapterOverTargetStopsBeforeKeyframes(t *testing.T) {
	tests := []struct {
		name      string
		target    float64
		wantOver  bool
		wantCalls int
	}{
		// Both shots share one narrator line, so it is voiced once.
		{"no target", 0, false, 4},
		{"fits the target", 60, false, 4},
		{"over the target", 8, true, 2}, // 4.5s + 7.1s = 11.6s > 8.8s: speech only
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, m := meteredPipeline(t, t.TempDir(), 10)
			p.Writer = shotsWriter{shots: []domain.Shot{
				{ID: "a", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineFourSec)},
				{ID: "b", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineShort, lineFourSec)},
			}}
			p.TargetSec = tc.target
			res, err := p.RunChapter(context.Background(), project(), 1)
			if got := errors.Is(err, domain.ErrOverTarget); got != tc.wantOver {
				t.Fatalf("ErrOverTarget: want %v, got %v", tc.wantOver, err)
			}
			if !tc.wantOver && err != nil {
				t.Fatal(err)
			}
			if m.calls != tc.wantCalls {
				t.Errorf("provider calls = %d, want %d", m.calls, tc.wantCalls)
			}
			if math.Abs(res.Runtime.TotalSec-11.6) > 1e-9 || res.Runtime.TargetSec != tc.target {
				t.Errorf("runtime = %+v, want 11.6s against %v", res.Runtime, tc.target)
			}
		})
	}
}

// A run that stops while voicing saves nothing, like any stopped run
// (ADR-0013), and the error names the uncast speaker.
func TestStoppedVoicingSavesNothing(t *testing.T) {
	root := t.TempDir()
	p := newPipeline(t, root)
	p.Speech = failingSpeech{err: errors.New("no voice cast for the speaker: char-1")}
	p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: []domain.Line{{CharacterID: "char-1", Text: lineFourSec}}}}}
	_, err := p.RunChapter(context.Background(), project(), 1)
	if err == nil || !strings.Contains(err.Error(), "char-1") {
		t.Fatalf("want an error naming char-1, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "demo", "project.json")); err == nil {
		t.Error("a stopped run saved project.json")
	}
}

// failingSpeech refuses every line, like ElevenLabs without a cast voice.
type failingSpeech struct {
	fake.Speech
	err error
}

func (f failingSpeech) Speak(context.Context, ports.SpeechRequest) (ports.Generated, error) {
	return ports.Generated{}, f.err
}

// shotEntries leaves out the chapter's LLM steps, which run before shots.
func shotEntries(l app.Ledger) []app.LedgerEntry {
	var out []app.LedgerEntry
	for _, e := range l.Entries {
		if e.ShotID != "" {
			out = append(out, e)
		}
	}
	return out
}

// A chapter stopped by its target has a way out that pays no LLM call
// again: the same flags plus AcceptLength take the script and the speech
// from the cache and render it as it is.
func TestAcceptLengthRendersStoppedChapterFromCache(t *testing.T) {
	root := t.TempDir()
	writer := &pricedWriter{shotsWriter: shotsWriter{shots: []domain.Shot{
		{ID: "a", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineFourSec)},
		{ID: "b", DurationSec: 4, Tier: domain.TierStillMotion, Dialogue: narrated(lineShort, lineFourSec)},
	}}}
	run := func(accept bool) (app.Result, error) {
		t.Helper()
		p := newPipeline(t, root)
		p.Writer = writer
		p.TargetSec = 8 // the chapter voices 11.6s
		p.AcceptLength = accept
		return p.RunChapter(context.Background(), project(), 1)
	}

	first, err := run(false)
	if !errors.Is(err, domain.ErrOverTarget) {
		t.Fatalf("want ErrOverTarget, got %v", err)
	}
	if writer.calls != 1 || stepSpend(first.Ledger, app.StepScenes) != writerUSD {
		t.Fatalf("first run: %d screenwriter calls, scenes booked at $%v", writer.calls, stepSpend(first.Ledger, app.StepScenes))
	}
	again, err := run(false)
	if !errors.Is(err, domain.ErrOverTarget) || again.Ledger.Total() != 0 {
		t.Fatalf("a plain rerun stops again for free: got %v, $%v", err, again.Ledger.Total())
	}

	res, err := run(true)
	if err != nil {
		t.Fatalf("rerun with AcceptLength: %v", err)
	}
	if writer.calls != 1 {
		t.Errorf("the screenwriter was paid again: %d calls", writer.calls)
	}
	var assembled bool
	for _, e := range res.Ledger.Entries {
		// Assembly is new on this rerun (the stopped run never reached it)
		// and bills nothing. Everything else new is a keyframe.
		if e.Step == app.StepAssemble {
			assembled = true
			if e.Cached || e.CostUSD != 0 {
				t.Errorf("assemble entry %+v, want a new free cut", e)
			}
			continue
		}
		if !e.Cached && e.Step != "keyframe" {
			t.Errorf("rerun paid for %s; only the keyframes are new", e.Step)
		}
	}
	if !assembled {
		t.Error("AcceptLength rendered the chapter but did not assemble it")
	}
	if math.Abs(res.Runtime.TotalSec-11.6) > 1e-9 || len(res.Scenes) != 1 {
		t.Errorf("rendered %+v, runtime %+v", res.Scenes, res.Runtime)
	}
}

// writerUSD is what pricedWriter bills per call, like a real LLM.
const writerUSD = 0.5

// pricedWriter is a paid screenwriter that counts its calls.
type pricedWriter struct {
	shotsWriter
	calls int
}

func (w *pricedWriter) EstimateScenes(context.Context, ports.ScenesRequest) (float64, error) {
	return writerUSD, nil
}

func (w *pricedWriter) WriteScenes(ctx context.Context, req ports.ScenesRequest) ([]domain.Scene, ports.LLMCall, error) {
	w.calls++
	scenes, call, err := w.shotsWriter.WriteScenes(ctx, req)
	call.Attempts = []ports.LLMAttempt{{CostUSD: writerUSD}}
	return scenes, call, err
}

// A speech call that failed after the provider may have billed it is booked
// at its estimate as a rejected, estimated attempt: the ledger and the
// budget see the money, and the run stops.
func TestMaybeBilledSpeechIsBooked(t *testing.T) {
	errCut := errors.New("connection dropped mid-answer")
	p := newPipeline(t, t.TempDir())
	p.Speech = maybeBilledSpeech{err: errCut, usd: 0.15}
	p.Writer = shotsWriter{shots: []domain.Shot{{ID: "sh", DurationSec: 4, Dialogue: narrated(lineShort)}}}
	res, err := p.RunChapter(context.Background(), project(), 1)
	if !errors.Is(err, errCut) {
		t.Fatalf("want the speech error, got %v", err)
	}
	shots := shotEntries(res.Ledger)
	if len(shots) != 1 {
		t.Fatalf("shot ledger %+v, want the one failed speech", shots)
	}
	if e := shots[0]; e.Step != "speech" || e.CostUSD != 0.15 || !e.Rejected || !e.Estimated {
		t.Errorf("booked %+v, want a rejected estimated $0.15", e)
	}
	if got := res.Ledger.Total(); got != 0.15 {
		t.Errorf("ledger total $%v, want $0.15", got)
	}
}

// maybeBilledSpeech fails like a dropped connection after synthesis.
type maybeBilledSpeech struct {
	fake.Speech
	err error
	usd float64
}

func (s maybeBilledSpeech) Speak(context.Context, ports.SpeechRequest) (ports.Generated, error) {
	return ports.Generated{Provider: "cut-tts", CostUSD: s.usd, Estimated: true}, s.err
}
