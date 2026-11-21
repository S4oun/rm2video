package domain

import (
	"errors"
	"fmt"
)

// RuntimeTolerance is how far, as a fraction of the target, a chapter may
// run over its target length before rendering is refused.
const RuntimeTolerance = 0.10

// ErrOverTarget means a chapter's voiced shots run longer than the project's
// target allows. The keyframes and clips are not made: the cheap fix is a
// shorter script, not paying for footage that will be cut.
var ErrOverTarget = errors.New("chapter runs over its target length")

// Runtime is how long a chapter's shots last, against the project target.
type Runtime struct {
	TotalSec  float64 `json:"total_sec"`
	TargetSec float64 `json:"target_sec"` // 0 means no target
}

// ChapterRuntime sums the shot durations. Called once every shot is voiced,
// it is the length of the finished video.
func ChapterRuntime(scenes []Scene, targetSec float64) Runtime {
	r := Runtime{TargetSec: targetSec}
	for _, sc := range scenes {
		for _, s := range sc.Shots {
			r.TotalSec += s.DurationSec
		}
	}
	return r
}

// Check returns ErrOverTarget if the chapter runs more than
// RuntimeTolerance past a set target. A shorter chapter passes: it is
// reported, not refused.
func (r Runtime) Check() error {
	if r.TargetSec > 0 && r.TotalSec > r.TargetSec*(1+RuntimeTolerance) {
		return fmt.Errorf("%w: %.1fs against a target of %.0fs (+%.0f%% allowed)",
			ErrOverTarget, r.TotalSec, r.TargetSec, RuntimeTolerance*100)
	}
	return nil
}
