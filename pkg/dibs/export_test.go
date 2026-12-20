package dibs

import (
	"context"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// StealForTest does what `dibs release --force` followed by someone else's
// acquire would: the current holder loses the lock.
func StealForTest(ctx context.Context, c *Client, key string) error {
	st := c.st.At(key)
	if _, err := st.Release(ctx, "", true); err != nil {
		return err
	}

	_, err := st.TryAcquire(ctx, lock.Lock{Owner: "thief", AcquiredAt: time.Now().UTC(), TTLSeconds: 60})

	return err
}

// SetPollForTest makes waiters retry more often than the default 2s.
func SetPollForTest(c *Client, d time.Duration) { c.poll = d }
