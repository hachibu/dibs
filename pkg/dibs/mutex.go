package dibs

import (
	"context"
	"errors"

	"github.com/hachibu/dibs/internal/lock"
)

// Mutex is a global lock: one holder at a time, across every process that
// uses the same bucket and key.
type Mutex struct {
	c  *Client
	st lock.Store
	o  lockOpts
}

// Mutex returns a lock at key (for example "migrate").
func (c *Client) Mutex(key string, opts ...LockOption) *Mutex {
	return &Mutex{c: c, st: c.st.At(key), o: newLockOpts(opts)}
}

// TryAcquire takes the lock if it's free (or its lease has expired). If not, it
// returns a *HeldError, which matches ErrHeld.
func (m *Mutex) TryAcquire(ctx context.Context) (*Lease, error) {
	owner := m.c.leaseOwner()

	for {
		st, err := m.try(ctx, owner)
		if errors.Is(err, lock.ErrRace) {
			continue
		}

		if err != nil {
			return nil, err
		}

		return newLease(ctx, st, owner, m.o.ttl, -1), nil
	}
}

// Acquire waits until it gets the lock or ctx ends.
func (m *Mutex) Acquire(ctx context.Context) (*Lease, error) {
	owner := m.c.leaseOwner()

	st, err := waitFor(
		ctx,
		m.c.poll,
		func(ctx context.Context) (lock.Store, error) { return m.try(ctx, owner) },
	)
	if err != nil {
		return nil, err
	}

	return newLease(ctx, st, owner, m.o.ttl, -1), nil
}

// Do waits for the lock, runs fn, and releases. fn's context is cancelled
// (with cause ErrLeaseLost) if the lease is lost while it runs.
func (m *Mutex) Do(ctx context.Context, fn func(context.Context) error) error {
	l, err := m.Acquire(ctx)
	if err != nil {
		return err
	}

	return do(ctx, l, fn)
}

func (m *Mutex) try(ctx context.Context, owner string) (lock.Store, error) {
	_, err := m.st.TryAcquire(ctx, newLock(m.st.Now(), owner, m.o.ttl))
	if err != nil {
		return lock.Store{}, heldErr(m.st.Key(), m.st.Now(), err)
	}

	return m.st, nil
}
