package dibs

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// Lease is a lock or semaphore slot you hold. Release it when you're done;
// until then it's renewed in the background.
type Lease struct {
	st    lock.Store
	owner string
	ttl   time.Duration

	lost     chan struct{}
	lostOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
	release  sync.Once
	relErr   error
}

// newLease starts renewing in the background. Renewal keeps ctx's values but
// not its cancellation: the lease outlives the call that acquired it.
func newLease(ctx context.Context, st lock.Store, owner string, ttl time.Duration) *Lease {
	l := &Lease{
		st: st, owner: owner, ttl: ttl,
		lost: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{}),
	}

	go l.keepAlive(context.WithoutCancel(ctx))

	return l
}

// Key is the S3 key held: the lock's own key, or KEY/slot-N for a semaphore.
func (l *Lease) Key() string { return l.st.Key() }

// Owner is the owner string recorded in the lock.
func (l *Lease) Owner() string { return l.owner }

// Lost is closed if the lease is lost before Release: renewals failed for a
// whole TTL, or someone took the lock over. Stop the protected work when it
// closes. Do does this for you by cancelling its context.
func (l *Lease) Lost() <-chan struct{} { return l.lost }

func (l *Lease) markLost() { l.lostOnce.Do(func() { close(l.lost) }) }

func (l *Lease) keepAlive(parent context.Context) {
	defer close(l.done)

	if l.ttl == 0 {
		<-l.stop
		return
	}

	every := l.ttl / 3
	t := time.NewTicker(every)

	defer t.Stop()

	last := time.Now()

	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
		}

		ctx, cancel := context.WithTimeout(parent, every)
		_, err := l.st.Renew(ctx, l.owner, l.ttl, false)

		cancel()

		var he *lock.HeldError

		switch {
		case err == nil:
			last = time.Now()
		case errors.As(err, &he), errors.Is(err, lock.ErrNotHeld):
			l.markLost() // someone else has it now
			return
		case time.Since(last) >= l.ttl:
			l.markLost() // couldn't renew in time; it may have been taken over
			return
		}
	}
}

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
func waitFor(ctx context.Context, poll time.Duration, try func(context.Context) (lock.Store, error)) (lock.Store, error) {
	for {
		st, err := try(ctx)

		var he *HeldError

		switch {
		case err == nil:
			return st, nil
		case errors.Is(err, lock.ErrRace):
			continue
		case !errors.As(err, &he):
			return lock.Store{}, err
		}

		wait := poll
		if he.RetryAfter > 0 && he.RetryAfter < wait {
			wait = he.RetryAfter
		}

		wait += time.Duration(rand.Int64N(int64(100 * time.Millisecond))) //nolint:gosec // jitter, not security

		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()

			return lock.Store{}, context.Cause(ctx)
		case <-t.C:
		}
	}
}

// heldErr converts the engine's errors into a *HeldError.
func heldErr(key string, err error) error {
	var (
		he *lock.HeldError
		fe *lock.FullError
	)

	switch {
	case errors.As(err, &he):
		h := holderOf(he.Holder)

		var after time.Duration
		if h.TTL > 0 {
			after = max(he.Holder.Remaining(), 0)
		}

		return &HeldError{Key: key, Holders: []Holder{h}, RetryAfter: after}
	case errors.As(err, &fe):
		hs := make([]Holder, len(fe.Holders))
		for i, h := range fe.Holders {
			hs[i] = holderOf(h)
		}

		return &HeldError{Key: key, Holders: hs, RetryAfter: fe.NextFree()}
	}

	return err
}

func newLock(owner string, ttl time.Duration) lock.Lock {
	return lock.Lock{Owner: owner, AcquiredAt: time.Now().UTC(), TTLSeconds: int(ttl / time.Second)}
}
