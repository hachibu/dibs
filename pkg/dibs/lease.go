package dibs

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// Lease is a lock or semaphore slot you hold. Release it when you're done;
// until then it's renewed in the background.
type Lease struct {
	st    lock.Store
	owner string
	ttl   time.Duration
	slot  int // semaphore slot held, or -1 for a mutex

	lost     chan struct{}
	lostOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	release  sync.Once
	relErr   error
	asleep   atomic.Bool // keepAlive is waiting for its next renewal (tests wait for this)
}

// grant is a lock just won: the Store it's at, the lock written there, and
// the semaphore slot (-1 for a mutex).
type grant struct {
	st   lock.Store
	lock lock.Lock
	slot int
}

// newLease starts renewing in the background. Renewal keeps ctx's values but
// not its cancellation: the lease outlives the call that acquired it.
func newLease(ctx context.Context, g grant) *Lease {
	l := &Lease{
		st: g.st, owner: g.lock.Owner, ttl: g.lock.TTL(), slot: g.slot,
		lost: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{}),
	}

	go l.keepAlive(context.WithoutCancel(ctx), g.lock.AcquiredAt)

	return l
}

// Slot is which semaphore slot this lease holds (0 to N-1), or -1 for a mutex.
func (l *Lease) Slot() int { return l.slot }

// Lost is closed if the lease is lost before Release: it ran out because no
// renewal got through in time, or someone took the lock over. It runs out
// when other clients may take the lock over, a TTL after the lock was last
// written (timed from before that request). Stop the protected work when it
// closes. Do does this for you by cancelling its context.
func (l *Lease) Lost() <-chan struct{} { return l.lost }

// Release stops renewing and deletes the lock. It returns ErrLeaseLost if the
// lease had already expired or been taken over. Calling it again returns the
// same result.
func (l *Lease) Release(ctx context.Context) error {
	l.release.Do(func() {
		close(l.stop)
		<-l.done

		_, err := l.st.Release(ctx, l.owner, false)

		var he *lock.HeldError

		switch {
		case errors.As(err, &he), errors.Is(err, lock.ErrNotHeld):
			l.markLost()
			l.relErr = ErrLeaseLost
		case err != nil:
			l.relErr = err
		}
	})

	return l.relErr
}

func (l *Lease) markLost() { l.lostOnce.Do(func() { close(l.lost) }) }

// keepAlive renews the lease every TTL/3 until Release, and closes Lost at the
// deadline other clients go by: the acquired_at last written to S3, plus the
// TTL. acquired_at is read from the Store's clock before the request that
// writes it, so the deadline counts from then, not from when the response
// came back; and Lost closes at the deadline even while a renewal is still
// waiting for S3.
func (l *Lease) keepAlive(parent context.Context, acquiredAt time.Time) {
	defer close(l.done)

	if l.ttl == 0 {
		<-l.stop
		return
	}

	every := l.ttl / 3
	deadline := acquiredAt.Add(l.ttl)
	next := acquiredAt.Add(every)

	for {
		wake := next
		if deadline.Before(wake) {
			wake = deadline
		}

		if !l.sleepUntil(wake) {
			return // released
		}

		now := l.st.Now()
		if !now.Before(deadline) {
			l.markLost() // couldn't renew in time; it may have been taken over
			return
		}

		if now.Before(next) {
			continue
		}

		n, err := l.renew(parent, deadline)

		var he *lock.HeldError

		switch {
		case err == nil:
			deadline = n.AcquiredAt.Add(l.ttl)
			next = n.AcquiredAt.Add(every)
		case errors.As(err, &he), errors.Is(err, lock.ErrNotHeld):
			l.markLost() // someone else has it now
			return
		case errors.Is(err, errExpired):
			l.markLost()
			return
		case errors.Is(err, errReleased):
			return
		default:
			next = l.st.Now().Add(every) // try again, unless the deadline comes first
		}
	}
}

// sleepUntil waits until t on the Store's clock. It returns false if Release
// was called first.
func (l *Lease) sleepUntil(t time.Time) bool {
	c, stop := l.st.After(t.Sub(l.st.Now()))

	l.asleep.Store(true)
	defer l.asleep.Store(false)

	select {
	case <-l.stop:
		stop()
		return false
	case <-c:
		return true
	}
}

var (
	errExpired  = errors.New("lease ran out while renewing")
	errReleased = errors.New("lease released while renewing")
)

// renew renews the lock once. It gives up with errExpired if the deadline
// passes first, closing Lost right then, or with errReleased if Release is
// called.
func (l *Lease) renew(parent context.Context, deadline time.Time) (*lock.Lock, error) {
	ctx, cancel := context.WithTimeout(parent, l.ttl/3)
	defer cancel()

	type result struct {
		n   *lock.Lock
		err error
	}

	done := make(chan result, 1)

	go func() {
		n, err := l.st.Renew(ctx, l.owner, l.ttl, false)
		done <- result{n, err}
	}()

	expired, stop := l.st.After(deadline.Sub(l.st.Now()))
	defer stop()

	var err error

	select {
	case r := <-done:
		return r.n, r.err
	case <-expired:
		l.markLost()

		err = errExpired
	case <-l.stop:
		err = errReleased
	}

	cancel()
	<-done

	return nil, err
}

// do runs fn while holding l, cancels fn's context if the lease is lost, then
// releases.
func do(ctx context.Context, l *Lease, fn func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	go func() {
		select {
		case <-l.Lost():
			cancel(ErrLeaseLost)
		case <-ctx.Done():
		}
	}()

	ferr := fn(ctx)

	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer rcancel()

	return errors.Join(ferr, l.Release(rctx))
}

// waitFor retries try until it wins or ctx ends, sleeping until the next lease
// is due to expire (capped at poll), plus jitter.
func waitFor(
	ctx context.Context,
	poll time.Duration,
	try func(context.Context) (grant, error),
) (grant, error) {
	for {
		g, err := try(ctx)

		var he *HeldError

		switch {
		case err == nil:
			return g, nil
		case errors.Is(err, lock.ErrRace):
			continue
		case !errors.As(err, &he):
			return grant{}, err
		}

		wait := poll
		if he.RetryAfter > 0 && he.RetryAfter < wait {
			wait = he.RetryAfter
		}

		wait += time.Duration(rand.Int64N(int64(100 * time.Millisecond))) //nolint:gosec // jitter

		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()

			return grant{}, context.Cause(ctx)
		case <-t.C:
		}
	}
}

// heldErr converts the engine's errors into a *HeldError.
func heldErr(key string, now time.Time, err error) error {
	var (
		he *lock.HeldError
		fe *lock.FullError
	)

	switch {
	case errors.As(err, &he):
		var after time.Duration
		if he.Holder.TTL() > 0 {
			after = max(he.Holder.RemainingAt(now), 0)
		}

		return &HeldError{Key: key, Owners: []string{he.Holder.Owner}, RetryAfter: after}
	case errors.As(err, &fe):
		owners := make([]string, len(fe.Holders))
		for i, h := range fe.Holders {
			owners[i] = h.Owner
		}

		return &HeldError{Key: key, Owners: owners, RetryAfter: fe.NextFree()}
	}

	return err
}

func newLock(now time.Time, owner string, ttl time.Duration) lock.Lock {
	return lock.Lock{Owner: owner, AcquiredAt: now.UTC(), TTLSeconds: int(ttl / time.Second)}
}
