package domain

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// srtCueTime is HH:MM:SS,mmm --> HH:MM:SS,mmm. Hours may grow past 99.
var srtCueTime = regexp.MustCompile(`^(\d{2,}):(\d{2}):(\d{2}),(\d{3}) --> (\d{2,}):(\d{2}):(\d{2}),(\d{3})$`)

// TestChapterSRTMatchesLineTimings checks the file a player would read:
// one block per spoken line, numbered from 1, cue times equal to the
// timings MarkVoiced stored (shot offset + StartSec, length DurationSec),
// including the pauses between lines, the spoken text, and a blank line
// between blocks.
func TestChapterSRTMatchesLineTimings(t *testing.T) {
	first := Shot{
		ID: "s1", Tier: TierStillMotion, DurationSec: 4, Status: ShotPlanned,
		Dialogue: []Line{{CharacterID: "c1", Text: "Раз."}, {Text: "Два."}},
	}
	if err := first.MarkVoiced(audioOf(1, 2)); err != nil {
		t.Fatal(err)
	}
	// The gap MarkVoiced left between these two lines is the pause the
	// subtitles have to keep. A clock that abuts cues would drop it.
	pause := first.Dialogue[1].StartSec - (first.Dialogue[0].StartSec + first.Dialogue[0].DurationSec)
	if math.Abs(pause-LineGapSec) > 1e-9 {
		t.Fatalf("voiced lines lost the pause between them: %v", pause)
	}
	// No dialogue: the picture is still held, and later cues start later.
	quiet := Shot{ID: "s2", Tier: TierStillMotion, DurationSec: 2, Status: ShotVoiced}
	// Long enough that the next line starts past one hour.
	hold := Shot{ID: "s3", Tier: TierStillMotion, DurationSec: 3600, Status: ShotVoiced}
	third := Shot{
		ID: "s4", Tier: TierStillMotion, DurationSec: 4, Status: ShotPlanned,
		Dialogue: []Line{{CharacterID: "c2", Text: "Три."}},
	}
	if err := third.MarkVoiced(audioOf(0.5)); err != nil {
		t.Fatal(err)
	}

	scenes := []Scene{
		{ID: "sc1", Shots: []Shot{first, quiet}},
		{ID: "sc2", Shots: []Shot{hold, third}},
	}
	got := ChapterSRT(scenes)

	var lines []Line
	var start []float64
	var at float64
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			for _, l := range s.Dialogue {
				lines = append(lines, l)
				start = append(start, at+l.StartSec)
			}
			at += s.DurationSec
		}
	}
	if len(lines) == 0 {
		t.Fatal("chapter has no lines to subtitle")
	}

	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("srt must end with a newline, got %q", got)
	}
	body := strings.TrimSuffix(got, "\n")
	if strings.HasSuffix(body, "\n") {
		t.Fatalf("blank line after the last block:\n%s", got)
	}
	blocks := strings.Split(body, "\n\n")
	if len(blocks) != len(lines) {
		t.Fatalf("blocks = %d, lines = %d\n%s", len(blocks), len(lines), got)
	}
	for i, block := range blocks {
		parts := strings.Split(block, "\n")
		if len(parts) != 3 {
			t.Fatalf("block %d: want number, time, text; got %q", i+1, block)
		}
		if parts[0] != strconv.Itoa(i+1) {
			t.Errorf("block %d number = %q, want %d", i+1, parts[0], i+1)
		}
		wantStart := start[i]
		wantEnd := start[i] + lines[i].DurationSec
		gotStart, gotEnd, err := parseSRTSpan(parts[1])
		if err != nil {
			t.Fatalf("block %d time %q: %v", i+1, parts[1], err)
		}
		if gotStart != srtMillis(wantStart) || gotEnd != srtMillis(wantEnd) {
			t.Errorf("block %d time %q is %d --> %d ms, want %d --> %d (line start %.3f dur %.3f)",
				i+1, parts[1], gotStart, gotEnd, srtMillis(wantStart), srtMillis(wantEnd), lines[i].StartSec, lines[i].DurationSec)
		}
		if parts[2] != lines[i].Text {
			t.Errorf("block %d text = %q, want %q", i+1, parts[2], lines[i].Text)
		}
	}

	// The pause is visible in the cue times, not only in the stored fields.
	endFirst, err := cueEndMillis(blocks[0])
	if err != nil {
		t.Fatal(err)
	}
	startSecond, err := cueStartMillis(blocks[1])
	if err != nil {
		t.Fatal(err)
	}
	if startSecond-endFirst != srtMillis(pause) {
		t.Errorf("pause between the first two cues = %d ms, want %d", startSecond-endFirst, srtMillis(pause))
	}
}

func TestSRTClock(t *testing.T) {
	tests := []struct {
		sec  float64
		want string
	}{
		{0, "00:00:00,000"},
		{0.25, "00:00:00,250"},
		{61, "00:01:01,000"},
		{3600, "01:00:00,000"},
		{-2, "00:00:00,000"},
	}
	for _, tc := range tests {
		if got := srtClock(tc.sec); got != tc.want {
			t.Errorf("srtClock(%v) = %s, want %s", tc.sec, got, tc.want)
		}
	}
}

func TestChapterSRTEmpty(t *testing.T) {
	scenes := []Scene{{Shots: []Shot{
		{ID: "s1", DurationSec: 4},
		{ID: "s2", DurationSec: 1.5},
	}}}
	if got := ChapterSRT(scenes); got != "" {
		t.Fatalf("a chapter with no lines wants no cues, got %q", got)
	}
	if got := ChapterSRT(nil); got != "" {
		t.Fatalf("no scenes wants no cues, got %q", got)
	}
}

func parseSRTSpan(s string) (int64, int64, error) {
	m := srtCueTime.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, fmt.Errorf("want HH:MM:SS,mmm --> HH:MM:SS,mmm")
	}
	start, err := clockMillis(m[1], m[2], m[3], m[4])
	if err != nil {
		return 0, 0, err
	}
	end, err := clockMillis(m[5], m[6], m[7], m[8])
	if err != nil {
		return 0, 0, err
	}
	return start, end, nil
}

func clockMillis(hh, mm, ss, mmm string) (int64, error) {
	h, err := strconv.Atoi(hh)
	if err != nil {
		return 0, err
	}
	min, err := strconv.Atoi(mm)
	if err != nil {
		return 0, err
	}
	sec, err := strconv.Atoi(ss)
	if err != nil {
		return 0, err
	}
	ms, err := strconv.Atoi(mmm)
	if err != nil {
		return 0, err
	}
	return int64(h)*3_600_000 + int64(min)*60_000 + int64(sec)*1000 + int64(ms), nil
}

func srtMillis(sec float64) int64 { return int64(math.Round(sec * 1000)) }

func cueStartMillis(block string) (int64, error) {
	parts := strings.Split(block, "\n")
	start, _, err := parseSRTSpan(parts[1])
	return start, err
}

func cueEndMillis(block string) (int64, error) {
	parts := strings.Split(block, "\n")
	_, end, err := parseSRTSpan(parts[1])
	return end, err
}
