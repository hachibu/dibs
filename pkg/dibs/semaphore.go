package dibs

import (
	"context"
	"errors"

	"github.com/hachibu/dibs/internal/lock"
)

// Semaphore lets up to N holders in at once. Each slot is its own lock at
// KEY/slot-0 … KEY/slot-(N-1), so `dibs status KEY --slots N` and
// `dibs watch` work on it too. Everyone using a key must agree on N.
type Semaphore struct {
	c   *Client
	sem lock.Semaphore
	o   lockOpts
}

// Semaphore returns a semaphore with n slots at key.
func (c *Client) Semaphore(key string, n int, opts ...LockOption) *Semaphore {
	return &Semaphore{c: c, sem: lock.NewSemaphore(c.st.At(key), n), o: newLockOpts(opts)}
}

func (s *Semaphore) try(ctx context.Context, owner string) (lock.Store, int, error) {
	n, _, err := s.sem.TryAcquire(ctx, newLock(s.sem.Now(), owner, s.o.ttl))
	if err != nil {
		return lock.Store{}, 0, heldErr(s.sem.Key(), s.sem.Now(), err)
	}

	return s.sem.Slot(n), n, nil
}

// TryAcquire takes a free slot, or returns a *HeldError (matching ErrHeld)
// if all are held.
func (s *Semaphore) TryAcquire(ctx context.Context) (*Lease, error) {
	owner := s.c.leaseOwner()

	for {
		st, n, err := s.try(ctx, owner)
		if errors.Is(err, lock.ErrRace) {
			continue
		}

		if err != nil {
			return nil, err
		}

		return newLease(ctx, st, owner, s.o.ttl, n), nil
	}
}

// Acquire waits for a slot or for ctx to end.
func (s *Semaphore) Acquire(ctx context.Context) (*Lease, error) {
	owner := s.c.leaseOwner()

	var slot int

	st, err := waitFor(ctx, s.c.poll, func(ctx context.Context) (lock.Store, error) {
		st, n, err := s.try(ctx, owner)
		slot = n

		return st, err
	})
	if err != nil {
		return nil, err
	}

	return newLease(ctx, st, owner, s.o.ttl, slot), nil
}

// Do waits for a slot, runs fn, and releases the slot. fn's context is
// cancelled (with cause ErrLeaseLost) if the lease is lost while it runs.
func (s *Semaphore) Do(ctx context.Context, fn func(context.Context) error) error {
	l, err := s.Acquire(ctx)
	if err != nil {
		return err
	}

	return do(ctx, l, fn)
}
