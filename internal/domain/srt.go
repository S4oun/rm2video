package domain

import (
	"fmt"
	"math"
	"strings"
)

// ChapterSRT is one chapter's subtitles, in SRT. It reads the timings
// MarkVoiced already stored on each line — StartSec and DurationSec — and
// the shot lengths the assembler holds each picture for. Shots play in
// slice order, scene by scene, the same order the pipeline hands to the
// assembler: a line starts StartSec into its shot, and the shot starts
// when the previous shots' DurationSec have elapsed. The pauses between
// lines (the lead-in, LineGapSec, the tail) are already in those fields,
// so this does not compute them again. A shot with no dialogue still
// advances the clock, and a chapter with no lines returns an empty string.
//
// A blank line separates SRT blocks, so cue text is cleaned first: CR is
// folded to LF, each line is trimmed, and empty lines are dropped. A line
// with nothing left is omitted. The next cue keeps its own index, starting
// from 1 with no gaps, and its own time: skipping a blank line does not
// move the neighbours.
func ChapterSRT(scenes []Scene) string {
	var b strings.Builder
	var at float64
	n := 0
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			for _, l := range s.Dialogue {
				text, ok := srtCueText(l.Text)
				if !ok {
					continue
				}
				n++
				if n > 1 {
					b.WriteByte('\n')
				}
				fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n",
					n, srtClock(at+l.StartSec), srtClock(at+l.StartSec+l.DurationSec), text)
			}
			at += s.DurationSec
		}
	}
	return b.String()
}

// srtCueText prepares one line for an SRT cue. ok is false when the line
// is empty or only whitespace after cleaning, and that line is not a cue.
func srtCueText(text string) (string, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return "", false
	}
	return strings.Join(kept, "\n"), true
}

// srtClock formats seconds as HH:MM:SS,mmm. The millisecond is
// math.Round(seconds×1000), the same rounding the assembler uses when it
// places a line's WAV on the timeline.
func srtClock(sec float64) string {
	ms := int64(math.Round(sec * 1000))
	if ms < 0 {
		ms = 0
	}
	h := ms / 3_600_000
	ms -= h * 3_600_000
	m := ms / 60_000
	ms -= m * 60_000
	s := ms / 1000
	ms -= s * 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}
