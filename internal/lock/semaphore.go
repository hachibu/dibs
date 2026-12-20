package lock

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// Semaphore is a counting lock: up to Size holders at once.
//
// Each slot is an ordinary dibs lock stored at KEY/slot-0 … KEY/slot-(N-1), so a
// slot is won, expired, taken over and released exactly like a single lock, and
// `list`/`watch` show the slots without any changes.
//
// Acquire a slot, do the work, release it: at most N holders run at the same
// time.
//
// Every caller must agree on N: a caller using fewer slots only sees part of
// the semaphore, and one using more lets extra holders in.
type Semaphore struct {
	st   Store
	size int
}

// NewSemaphore makes a semaphore with size slots under st's key.
func NewSemaphore(st Store, size int) Semaphore {
	if size < 1 {
		size = 1
	}

	return Semaphore{st: st, size: size}
}

// Size is the number of slots.
func (s Semaphore) Size() int { return s.size }

// Key is the semaphore's base key; slots live under it.
func (s Semaphore) Key() string { return s.st.Key() }

// Now is the semaphore's current time (see Store.WithClock).
func (s Semaphore) Now() time.Time { return s.st.Now() }

// Slot returns the Store for slot i.
func (s Semaphore) Slot(i int) Store { return s.st.At(fmt.Sprintf("%s/slot-%d", s.st.Key(), i)) }

// FullError means every slot is held by a live lease.
type FullError struct {
	Holders []Lock
	// now is when the holders were read; zero means time.Now at NextFree.
	now time.Time
}

func (e *FullError) Error() string { return fmt.Sprintf("all %d slots are held", len(e.Holders)) }

// NextFree is how long until the soonest lease runs out, or 0 if none of the
// holders has an expiring lease (they'll have to release).
func (e *FullError) NextFree() time.Duration {
	var next time.Duration

	now := e.now
	if now.IsZero() {
		now = time.Now()
	}

	for _, h := range e.Holders {
		if h.TTLSeconds == 0 {
			continue
		}

		if r := max(h.RemainingAt(now), 0); next == 0 || r < next {
			next = r
		}
	}

	return next
}

// TryAcquire makes one pass over the slots, starting at a random one so
// contenders spread out. It returns the slot won and any expired lock it took
// over; *FullError if every slot is held; ErrRace if a slot changed under us
// (retry right away).
func (s Semaphore) TryAcquire(ctx context.Context, l Lock) (int, *Lock, error) {
	var (
		holders = make([]Lock, 0, s.size)
		raced   bool
		start   = rand.IntN(s.size) //nolint:gosec // spreading load, not security
	)

	for i := range s.size {
		n := (start + i) % s.size

		prev, err := s.Slot(n).TryAcquire(ctx, l)

		var he *HeldError
		switch {
		case err == nil:
			return n, prev, nil
		case errors.As(err, &he):
			holders = append(holders, he.Holder)
		case errors.Is(err, ErrRace):
			raced = true
		default:
			return -1, nil, err
		}
	}

	if raced {
		return -1, nil, ErrRace
	}

	return -1, nil, &FullError{Holders: holders, now: s.st.Now()}
}

// Held returns every slot currently held (expired leases included).
func (s Semaphore) Held(ctx context.Context) (map[int]Lock, error) {
	out := map[int]Lock{}

	for i := range s.size {
		l, _, err := s.Slot(i).Get(ctx)
		if errors.Is(err, ErrNotHeld) {
			continue
		}

		if err != nil {
			return nil, err
		}

		out[i] = *l
	}

	return out, nil
}

// Find returns the slot owner holds, or ErrNotHeld.
func (s Semaphore) Find(ctx context.Context, owner string) (int, error) {
	held, err := s.Held(ctx)
	if err != nil {
		return -1, err
	}

	for i := range s.size {
		if l, ok := held[i]; ok && l.Owner == owner {
			return i, nil
		}
	}

	return -1, ErrNotHeld
}

// Release drops owner's slot. With force it clears every slot instead and
// returns how many it released.
func (s Semaphore) Release(ctx context.Context, owner string, force bool) (int, error) {
	if !force {
		n, err := s.Find(ctx, owner)
		if err != nil {
			return 0, err
		}

		if _, err := s.Slot(n).Release(ctx, owner, false); err != nil {
			return 0, err
		}

		return 1, nil
	}

	released := 0

	for i := range s.size {
		_, err := s.Slot(i).Release(ctx, owner, true)

		switch {
		case err == nil:
			released++
		case errors.Is(err, ErrNotHeld):
		default:
			return released, err
		}
	}

	return released, nil
}

// Renew restarts the lease on owner's slot.
func (s Semaphore) Renew(
	ctx context.Context,
	owner string,
	ttl time.Duration,
) (int, *Lock, error) {
	n, err := s.Find(ctx, owner)
	if err != nil {
		return -1, nil, err
	}

	l, err := s.Slot(n).Renew(ctx, owner, ttl, false)

	return n, l, err
}
