package dibs

import (
	"context"
	"time"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
)

// StealForTest does what `dibs release --force` followed by someone else's
// acquire would: the current holder loses the lock.
func StealForTest(ctx context.Context, c *Client, key string) error {
	st := c.st.At(key)
	if _, err := st.Release(ctx, "", true); err != nil {
		return err
	}

	_, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "thief", AcquiredAt: st.Now().UTC(), TTLSeconds: 60},
	)

	return err
}

// SetPollForTest makes waiters retry more often than the default 2s.
func SetPollForTest(c *Client, d time.Duration) { c.poll = d }

// SetClockForTest makes c (and the mutexes and semaphores made from it after
// this call) read the time from now, so tests can expire a lease by advancing
// a fake clock instead of sleeping. Its leases never wake to renew or run out
// on their own, like a holder that has frozen.
func SetClockForTest(c *Client, now func() time.Time) {
	c.st = c.st.WithClock(now).WithTimers(neverFires)
}

func neverFires(time.Duration) (<-chan time.Time, func() bool) {
	return nil, func() bool { return true }
}

// SetFakeClockForTest is SetClockForTest that also drives the leases'
// renewal and expiry timers from clk, so advancing clk is all it takes to make
// a lease renew or run out.
func SetFakeClockForTest(c *Client, clk *clocktest.Clock) {
	c.st = c.st.WithClock(clk.Now).WithTimers(clk.After)
}

// LeaseAsleepForTest reports whether l's renewal goroutine is waiting for its
// next renewal or deadline, rather than working.
func LeaseAsleepForTest(l *Lease) bool { return l.asleep.Load() }
