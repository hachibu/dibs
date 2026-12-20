package dibs

import (
	"context"
	"errors"

	"github.com/hachibu/dibs/internal/lock"
)

// Semaphore lets up to N holders in at once. Each slot is its own lock at
// KEY/slot-0 … KEY/slot-(N-1), so `dibs status --slots N -k KEY` and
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

// Key is the semaphore's base key.
func (s *Semaphore) Key() string { return s.sem.Key() }

// Size is the number of slots.
func (s *Semaphore) Size() int { return s.sem.Size() }

func (s *Semaphore) try(ctx context.Context, owner string) (lock.Store, error) {
	n, _, err := s.sem.TryAcquire(ctx, newLock(owner, s.o.ttl))
	if err != nil {
		return lock.Store{}, heldErr(s.sem.Key(), err)
	}

	return s.sem.Slot(n), nil
}

// TryAcquire takes a free slot, or returns a *HeldError (matching ErrHeld)
// if all are held.
func (s *Semaphore) TryAcquire(ctx context.Context) (*Lease, error) {
	owner := s.c.leaseOwner()

	for {
		st, err := s.try(ctx, owner)
		if errors.Is(err, lock.ErrRace) {
			continue
		}

		if err != nil {
			return nil, err
		}

		return newLease(ctx, st, owner, s.o.ttl), nil
	}
}

// Acquire waits for a slot or for ctx to end.
func (s *Semaphore) Acquire(ctx context.Context) (*Lease, error) {
	owner := s.c.leaseOwner()

	st, err := waitFor(ctx, s.c.poll, func(ctx context.Context) (lock.Store, error) { return s.try(ctx, owner) })
	if err != nil {
		return nil, err
	}

	return newLease(ctx, st, owner, s.o.ttl), nil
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

// Holders lists the slots currently held with a live lease.
func (s *Semaphore) Holders(ctx context.Context) ([]Holder, error) {
	held, err := s.sem.Held(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]Holder, 0, len(held))

	for i := range s.sem.Size() {
		if l, ok := held[i]; ok && !l.Expired() {
			out = append(out, holderOf(l))
		}
	}

	return out, nil
}
