// Package clocktest is a manually advanced clock for tests that would
// otherwise sleep to let a lease expire.
package clocktest

import (
	"slices"
	"sync"
	"time"
)

// Clock is a fake clock. It is safe for concurrent use.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
}

type timer struct {
	at time.Time
	c  chan time.Time
}

// New starts a clock at a fixed instant.
func New() *Clock {
	return &Clock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
}

// Now is the clock's current time; pass it (as c.Now) wherever a clock is injected.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// Advance moves the clock forward by d, firing every timer that comes due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
	c.timers = slices.DeleteFunc(c.timers, func(t *timer) bool {
		if t.at.After(c.now) {
			return false
		}

		t.c <- c.now // buffered, and each timer fires once

		return true
	})
}

// After is time.After on this clock: the channel receives the time once the
// clock has been advanced by d. The function stops the timer, like
// time.Timer.Stop, reporting whether it was still pending.
func (c *Clock) After(d time.Duration) (<-chan time.Time, func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	t := &timer{at: c.now.Add(d), c: make(chan time.Time, 1)}
	if d <= 0 {
		t.c <- c.now

		return t.c, func() bool { return false }
	}

	c.timers = append(c.timers, t)

	return t.c, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		n := len(c.timers)
		c.timers = slices.DeleteFunc(c.timers, func(o *timer) bool { return o == t })

		return len(c.timers) < n
	}
}

// Pending is how many timers are waiting: made by After, not yet fired or stopped.
// A test can wait for it to rise to know that a goroutine has gone back to sleep.
func (c *Clock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.timers)
}
