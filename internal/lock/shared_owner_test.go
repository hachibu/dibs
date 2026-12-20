package lock_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
)

// TestSharedOwnerNameCanRenewASuccessorsLock is a characterisation test of the protocol's
// limit, not a bug to fix here: ownership is checked by owner name only, so two clients that
// share a name can renew and release each other's lock. It plays TLC's shortest
// counterexample to NoStaleDelete (spec/README.md, MutexSharedOwner): TTL 2, B's clock one
// tick ahead of A's. The CLI avoids it by making default owners unique per machine (see
// internal/config/owner_test.go); `dibs run` and the SDK add a pid (and a random tag).
func TestSharedOwnerNameCanRenewASuccessorsLock(t *testing.T) {
	ctx := context.Background()
	st, _ := countingStore(t, "k")

	clkA, clkB := clocktest.New(), clocktest.New()
	clkB.Advance(time.Second)

	a, b := st.WithClock(clkA.Now), st.WithClock(clkB.Now)

	const shared, ttl = "ray@example.com", 2

	if _, err := a.TryAcquire(
		ctx,
		lock.Lock{Owner: shared, AcquiredAt: a.Now(), TTLSeconds: ttl},
	); err != nil {
		t.Fatal(err)
	}

	clkA.Advance(2 * time.Second) // A at 2: its lease is not over yet, so it renews
	clkB.Advance(2 * time.Second) // B at 3: the lease looks expired

	prev, err := b.TryAcquire(ctx, lock.Lock{Owner: shared, AcquiredAt: b.Now(), TTLSeconds: ttl})
	if err != nil || prev == nil {
		t.Fatalf("B's takeover: prev=%v err=%v", prev, err)
	}

	// A's late renew reads the lock, sees its own name, and extends B's lock.
	l, err := a.Renew(ctx, shared, 0, false)
	if err != nil || !l.AcquiredAt.Equal(a.Now()) {
		t.Fatalf("A's renew of B's lock: %v %v, want it to succeed (the hazard)", l, err)
	}

	// A's late release deletes B's lock, though B believes it holds it.
	if _, err := a.Release(ctx, shared, false); err != nil {
		t.Fatalf("A's release of B's lock: %v, want it to succeed (the hazard)", err)
	}

	if _, _, err := b.Get(ctx); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("B's lock after A's release: %v, want ErrNotHeld (deleted)", err)
	}
}
