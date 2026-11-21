// Package sysclock implements ports.Clock with the system clock. Only the
// composition root uses it; tests use fake.Clock.
package sysclock

import "time"

// Clock reads the system time in UTC.
type Clock struct{}

func (Clock) Now() time.Time { return time.Now().UTC() }
