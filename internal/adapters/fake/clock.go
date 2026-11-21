package fake

import (
	"sync"
	"time"
)

// Clock is a deterministic ports.Clock: the first Now returns Start, and
// every later call returns Step more than the previous one.
type Clock struct {
	Start time.Time
	Step  time.Duration

	mu    sync.Mutex
	calls int
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Start.Add(time.Duration(c.calls) * c.Step)
	c.calls++
	return now
}
