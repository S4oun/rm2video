package domain

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

func bible() StoryBible {
	return StoryBible{
		Version:    1,
		Characters: []Character{{ID: "c1", Name: "Аки"}, {ID: "c2", Name: "Рен"}},
		Locations:  []Location{{ID: "l1", Name: "Школа"}},
	}
}

func TestProjectRequiresDeclaredRights(t *testing.T) {
	base := Project{
		ID: "p1", Source: SourceRanobe, Mode: ModeRecap, Aspect: AspectVertical,
		Chapters: []Chapter{{ID: "p1-ch001", Index: 1, Text: "..."}},
	}
	tests := []struct {
		name         string
		rights       RightsBasis
		wantInvalid  bool
		wantRequired bool
	}{
		{"own", RightsOwn, false, false},
		{"licensed", RightsLicensed, false, false},
		{"public domain", RightsPublicDomain, false, false},
		{"not declared", "", true, true},
		{"unknown basis", "fair_use", true, false},
		{"wrong case", "Own", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Rights = tc.rights
			err := p.Validate()
			if got := errors.Is(err, ErrInvalid); got != tc.wantInvalid {
				t.Fatalf("ErrInvalid: want %v, got error %v", tc.wantInvalid, err)
			}
			if got := errors.Is(err, ErrRightsRequired); got != tc.wantRequired {
				t.Fatalf("ErrRightsRequired: want %v, got error %v", tc.wantRequired, err)
			}
		})
	}
}

func TestProjectRequiresFrameFormat(t *testing.T) {
	for _, tc := range []struct {
		aspect AspectRatio
		valid  bool
	}{
		{AspectVertical, true}, {AspectHorizontal, true}, {AspectSquare, true},
		{"", false}, {"9x16", false}, {"4:3", false},
	} {
		p := Project{
			ID: "p1", Source: SourceRanobe, Mode: ModeRecap, Rights: RightsOwn, Aspect: tc.aspect,
			Chapters: []Chapter{{ID: "p1-ch001", Index: 1, Text: "..."}},
		}
		if err := p.Validate(); (err == nil) != tc.valid || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("aspect %q: valid=%v, got error %v", tc.aspect, tc.valid, err)
		}
	}
}

func TestStoryBibleRejectsDuplicateIDs(t *testing.T) {
	b := bible()
	b.Locations = append(b.Locations, Location{ID: "c1", Name: "dup"})
	if err := b.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

func TestShotValidate(t *testing.T) {
	base := Shot{ID: "s1", SceneID: "sc1", DurationSec: 4, Tier: TierStillMotion, Status: ShotPlanned}
	tests := []struct {
		name    string
		mutate  func(*Shot)
		wantErr bool
	}{
		{"ok", func(*Shot) {}, false},
		{"unknown tier", func(s *Shot) { s.Tier = "T9" }, true},
		{"zero duration", func(s *Shot) { s.DurationSec = 0 }, true},
		{"too long", func(s *Shot) { s.DurationSec = 30 }, true},
		{"unknown character", func(s *Shot) { s.Characters = []string{"ghost"} }, true},
		{"unknown speaker", func(s *Shot) { s.Dialogue = []Line{{CharacterID: "ghost", Text: "..."}} }, true},
		{"narrator line", func(s *Shot) { s.Dialogue = []Line{{Text: "Тем временем..."}} }, false},
		{"dialogue a shot can hold", func(s *Shot) {
			s.Dialogue = []Line{{Text: strings.Repeat("а", MaxShotSpeechRunes-100)}, {Text: strings.Repeat("б", 100)}}
		}, false},
		{"dialogue over a shot's speech", func(s *Shot) {
			s.Dialogue = []Line{{Text: strings.Repeat("а", MaxShotSpeechRunes-100)}, {Text: strings.Repeat("б", 101)}}
		}, true},
		{"unknown location", func(s *Shot) { s.LocationID = "nowhere" }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.mutate(&s)
			err := s.Validate(bible())
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got %v", tc.wantErr, err)
			}
		})
	}
}

// voiced returns a shot of the tier that has just been voiced.
func voiced(t *testing.T, tier RenderTier) Shot {
	t.Helper()
	s := Shot{ID: "s1", Tier: tier, DurationSec: 4, Status: ShotPlanned}
	if err := s.MarkVoiced(nil); err != nil {
		t.Fatal(err)
	}
	return s
}

// The lifecycle follows ADR-0009: speech first, because it fixes the
// duration the keyframe and the clip are made for.
func TestShotLifecycleFollowsTier(t *testing.T) {
	tests := []struct {
		name string
		tier RenderTier
		path []ShotStatus
	}{
		{"T0 panel", TierMotionComic, []ShotStatus{ShotKeyframed, ShotApproved}},
		{"T1 still", TierStillMotion, []ShotStatus{ShotKeyframed, ShotApproved}},
		{"T2 clip", TierI2V, []ShotStatus{ShotKeyframed, ShotAnimated, ShotApproved}},
		{"T3 hero", TierHero, []ShotStatus{ShotKeyframed, ShotAnimated, ShotApproved}},
		{"rejected after review", TierI2V, []ShotStatus{ShotKeyframed, ShotAnimated, ShotApproved, ShotRejected, ShotPlanned}},
		{"rejected on audio", TierStillMotion, []ShotStatus{ShotRejected, ShotPlanned}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := voiced(t, tc.tier)
			for _, to := range tc.path {
				if err := s.Transition(to); err != nil {
					t.Fatalf("legal transition failed: %v", err)
				}
			}
		})
	}
}

func TestShotRejectsIllegalTransitions(t *testing.T) {
	tests := []struct {
		name string
		tier RenderTier
		from ShotStatus
		to   ShotStatus
	}{
		{"keyframe before speech", TierStillMotion, ShotPlanned, ShotKeyframed},
		{"clip before speech", TierI2V, ShotPlanned, ShotAnimated},
		{"clip before keyframe", TierI2V, ShotVoiced, ShotAnimated},
		{"voiced without durations", TierStillMotion, ShotPlanned, ShotVoiced},
		{"approve unrendered", TierStillMotion, ShotVoiced, ShotApproved},
		{"animate a still tier", TierStillMotion, ShotKeyframed, ShotAnimated},
		{"animate a panel", TierMotionComic, ShotKeyframed, ShotAnimated},
		{"approve T2 without clip", TierI2V, ShotKeyframed, ShotApproved},
		{"approve T3 without clip", TierHero, ShotKeyframed, ShotApproved},
		{"planned to approved", TierStillMotion, ShotPlanned, ShotApproved},
		{"re-voice a keyframed shot", TierStillMotion, ShotKeyframed, ShotVoiced},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := Shot{ID: "s1", Tier: tc.tier, DurationSec: 4, Status: tc.from}
			if err := s.Transition(tc.to); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s -> %s on %s: want ErrInvalid, got %v", tc.from, tc.to, tc.tier, err)
			}
			if s.Status != tc.from {
				t.Fatalf("a refused transition changed the status to %s", s.Status)
			}
		})
	}
}

// audioOf voices each length as a line with a made-up key.
func audioOf(lineSec ...float64) []LineAudio {
	out := make([]LineAudio, len(lineSec))
	for i, sec := range lineSec {
		out[i] = LineAudio{Key: fmt.Sprintf("speech/%d", i), DurationSec: sec}
	}
	return out
}

func linesOf(n int) []Line {
	return slices.Repeat([]Line{{Text: "..."}}, n)
}

func TestMarkVoicedFixesDuration(t *testing.T) {
	tests := []struct {
		name    string
		planned float64
		lineSec []float64
		want    float64
	}{
		{"silent shot keeps the plan", 4, nil, 4},
		{"short silent shot keeps the plan", 0.4, nil, 0.4},
		{"one line plus padding", 10, []float64{2.6}, 3.1},
		{"two lines plus gap and padding", 3, []float64{2, 3.15}, 6},
		{"rounded up to a tenth", 4, []float64{2.01}, 2.6},
		{"exact tenth stays", 4, []float64{2.5}, 3},
		{"short line gets the floor", 4, []float64{0.4}, MinShotSec},
		{"longest line that fits", 4, []float64{MaxShotSec - SpeechPadSec}, MaxShotSec},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := Shot{ID: "s1", Tier: TierI2V, DurationSec: tc.planned, Dialogue: linesOf(len(tc.lineSec)), Status: ShotPlanned}
			if err := s.MarkVoiced(audioOf(tc.lineSec...)); err != nil {
				t.Fatal(err)
			}
			if math.Abs(s.DurationSec-tc.want) > 1e-9 {
				t.Errorf("duration = %v, want %v", s.DurationSec, tc.want)
			}
			if s.Status != ShotVoiced {
				t.Errorf("status = %s, want %s", s.Status, ShotVoiced)
			}
		})
	}
}

// Line timings are what subtitles and assembly (task 0.8) read.
func TestMarkVoicedTimesEachLine(t *testing.T) {
	writers := []Line{{CharacterID: "c1", Text: "Раз."}, {Text: "Два."}, {CharacterID: "c2", Text: "Три."}}
	s := Shot{ID: "s1", Tier: TierStillMotion, DurationSec: 4, Dialogue: writers, Status: ShotPlanned}
	if err := s.MarkVoiced(audioOf(1, 2, 0.5)); err != nil {
		t.Fatal(err)
	}
	want := []struct{ start, dur float64 }{{0.25, 1}, {1.55, 2}, {3.85, 0.5}}
	for i, w := range want {
		l := s.Dialogue[i]
		if math.Abs(l.StartSec-w.start) > 1e-9 || l.DurationSec != w.dur || l.AudioKey != fmt.Sprintf("speech/%d", i) {
			t.Errorf("line %d: start %v, length %v, key %q; want %v, %v", i+1, l.StartSec, l.DurationSec, l.AudioKey, w.start, w.dur)
		}
	}
	// 0.25 + 1 + 0.3 + 2 + 0.3 + 0.5 + 0.25 = 4.6
	if last := s.Dialogue[2]; last.StartSec+last.DurationSec+SpeechPadSec/2 > s.DurationSec+1e-9 {
		t.Errorf("last line ends after the shot: %v > %v", last.StartSec+last.DurationSec, s.DurationSec)
	}
	if math.Abs(s.DurationSec-4.6) > 1e-9 {
		t.Errorf("duration = %v, want 4.6", s.DurationSec)
	}
	if writers[0].AudioKey != "" {
		t.Error("MarkVoiced wrote into the screenwriter's slice")
	}
}

func TestMarkVoicedRejectsBadSpeech(t *testing.T) {
	tests := []struct {
		name    string
		status  ShotStatus
		lines   int
		audio   []LineAudio
		tooLong bool
	}{
		{"longer than a shot", ShotPlanned, 1, audioOf(MaxShotSec), true},
		{"many lines add up", ShotPlanned, 3, audioOf(7, 7, 6), true},
		{"missing audio", ShotPlanned, 2, audioOf(2), false},
		{"extra audio", ShotPlanned, 0, audioOf(2), false},
		{"zero-length audio", ShotPlanned, 1, audioOf(0), false},
		{"negative length", ShotPlanned, 1, audioOf(-1), false},
		{"NaN length", ShotPlanned, 1, audioOf(math.NaN()), false},
		{"infinite length", ShotPlanned, 1, audioOf(math.Inf(1)), false},
		{"no audio key", ShotPlanned, 1, []LineAudio{{DurationSec: 2}}, false},
		{"already keyframed", ShotKeyframed, 1, audioOf(2), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := Shot{ID: "s1", Tier: TierStillMotion, DurationSec: 4, Dialogue: linesOf(tc.lines), Status: tc.status}
			err := s.MarkVoiced(tc.audio)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
			if got := errors.Is(err, ErrSpeechTooLong); got != tc.tooLong {
				t.Fatalf("ErrSpeechTooLong: want %v, got error %v", tc.tooLong, err)
			}
			if s.Status != tc.status || s.DurationSec != 4 {
				t.Fatalf("a refused MarkVoiced changed the shot: %s, %vs", s.Status, s.DurationSec)
			}
			for _, l := range s.Dialogue {
				if l.AudioKey != "" || l.DurationSec != 0 {
					t.Fatalf("a refused MarkVoiced timed a line: %+v", l)
				}
			}
		})
	}
}

func TestChapterRuntimeAgainstTarget(t *testing.T) {
	scenes := []Scene{
		{Shots: []Shot{{DurationSec: 20}, {DurationSec: 25}}},
		{Shots: []Shot{{DurationSec: 20.5}}},
	}
	tests := []struct {
		target float64
		over   bool
	}{
		{0, false},  // no target
		{60, false}, // 65.5s is within +10%
		{59, true},  // 65.5 > 64.9
		{120, false},
	}
	for _, tc := range tests {
		r := ChapterRuntime(scenes, tc.target)
		if r.TotalSec != 65.5 || r.TargetSec != tc.target {
			t.Fatalf("runtime %+v", r)
		}
		if got := errors.Is(r.Check(), ErrOverTarget); got != tc.over {
			t.Errorf("target %v: over = %v, want %v (%v)", tc.target, got, tc.over, r.Check())
		}
	}
}

func TestVoiceCast(t *testing.T) {
	c := VoiceCast{Narrator: "n", Characters: map[string]string{"c1": "v1"}}
	if c.Voice("") != "n" || c.Voice("c1") != "v1" || c.Voice("c2") != "" {
		t.Fatalf("cast lookup: %q %q %q", c.Voice(""), c.Voice("c1"), c.Voice("c2"))
	}
}

func TestProjectValidatesCast(t *testing.T) {
	base := Project{
		ID: "p1", Source: SourceRanobe, Mode: ModeRecap, Rights: RightsOwn, Aspect: AspectVertical,
		Chapters: []Chapter{{ID: "p1-ch001", Index: 1, Text: "..."}},
	}
	tests := []struct {
		name    string
		mutate  func(*Project)
		wantErr bool
	}{
		{"defaults", func(*Project) {}, false},
		{"cast", func(p *Project) {
			p.Voices = VoiceCast{Narrator: "n", Characters: map[string]string{"c1": "v"}}
		}, false},
		{"blank voice", func(p *Project) { p.Voices.Characters = map[string]string{"c1": " "} }, true},
		{"blank character", func(p *Project) { p.Voices.Characters = map[string]string{"": "v"} }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.mutate(&p)
			if err := p.Validate(); (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Fatalf("wantErr=%v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestShotRendered(t *testing.T) {
	tests := []struct {
		tier   RenderTier
		status ShotStatus
		want   bool
	}{
		{TierStillMotion, ShotVoiced, false},
		{TierStillMotion, ShotKeyframed, true},
		{TierMotionComic, ShotKeyframed, true},
		{TierI2V, ShotKeyframed, false},
		{TierHero, ShotAnimated, true},
		{TierI2V, ShotApproved, true},
		{TierI2V, ShotRejected, false},
	}
	for _, tc := range tests {
		s := Shot{Tier: tc.tier, Status: tc.status}
		if got := s.Rendered(); got != tc.want {
			t.Errorf("%s in %s: Rendered() = %v, want %v", tc.tier, tc.status, got, tc.want)
		}
	}
}

func TestTierCapabilities(t *testing.T) {
	if TierMotionComic.NeedsKeyframe() {
		t.Error("T0 reuses panels, no keyframe")
	}
	if !TierI2V.NeedsVideoModel() || TierStillMotion.NeedsVideoModel() {
		t.Error("only T2/T3 need a video model")
	}
}

func TestRejectedShotStartsNewTake(t *testing.T) {
	s := Shot{ID: "s1", Status: ShotVoiced, Dialogue: []Line{{Text: "...", AudioKey: "speech/1", StartSec: 0.25, DurationSec: 2}}, Assets: []AssetRef{
		{Kind: AssetPanel, Key: "panel/1"}, {Kind: AssetKeyframe, Key: "keyframe/1"}, {Kind: AssetSpeech, Key: "speech/1"},
	}}
	if err := s.Transition(ShotRejected); err != nil {
		t.Fatal(err)
	}
	if err := s.Transition(ShotPlanned); err != nil {
		t.Fatal(err)
	}
	if s.Take != 1 {
		t.Fatalf("want take 1, got %d", s.Take)
	}
	if len(s.Assets) != 1 || s.Assets[0].Kind != AssetPanel {
		t.Fatalf("retake must keep only source assets, got %+v", s.Assets)
	}
	if l := s.Dialogue[0]; l.AudioKey != "" || l.StartSec != 0 || l.DurationSec != 0 || l.Text != "..." {
		t.Fatalf("retake must drop line timings and keep the text, got %+v", l)
	}
}

// The analyzer cannot add, change or drop reference images.
func TestKeepRefImages(t *testing.T) {
	user := []AssetRef{{Kind: AssetRefImage, Key: "user/aki.png"}}
	prev := StoryBible{Version: 1, Characters: []Character{{ID: "c1", Name: "Аки", RefImages: user}, {ID: "c2", Name: "Рен"}}}
	fromLLM := StoryBible{Version: 2, Characters: []Character{
		{ID: "c1", Name: "Аки"}, // dropped the user's reference
		{ID: "c2", Name: "Рен", RefImages: []AssetRef{{Kind: AssetRefImage, Key: "invented.png"}}},
		{ID: "c3", Name: "Мия", RefImages: []AssetRef{{Kind: AssetRefImage, Key: "charsheet/x"}}},
	}}
	got := fromLLM.KeepRefImages(prev)
	want := map[string]int{"c1": 1, "c2": 0, "c3": 0}
	for _, c := range got.Characters {
		if len(c.RefImages) != want[c.ID] {
			t.Errorf("%s: refs %+v", c.ID, c.RefImages)
		}
	}
	if got.Characters[0].RefImages[0] != user[0] {
		t.Errorf("c1 lost the user reference: %+v", got.Characters[0].RefImages)
	}
	if len(fromLLM.Characters[1].RefImages) != 1 {
		t.Error("KeepRefImages must not modify its receiver")
	}
}

func TestWithoutRefImages(t *testing.T) {
	b := StoryBible{Version: 1, Characters: []Character{
		{ID: "c1", Name: "Аки", Appearance: "red scarf", RefImages: []AssetRef{{Kind: AssetRefImage, Key: "charsheet/a"}}},
	}}
	got := b.WithoutRefImages()
	if len(got.Characters) != 1 || got.Characters[0].RefImages != nil || got.Characters[0].Appearance != "red scarf" {
		t.Fatalf("want the bible without references only, got %+v", got)
	}
	if len(b.Characters[0].RefImages) != 1 {
		t.Error("WithoutRefImages must not modify its receiver")
	}
}
