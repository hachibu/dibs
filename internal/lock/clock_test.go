package lock_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
)

// clockStore is a store whose idea of "now" is the returned fake clock.
func clockStore(t *testing.T, key string) (lock.Store, *clocktest.Clock) {
	t.Helper()

	st, _ := countingStore(t, key)
	clk := clocktest.New()

	return st.WithClock(clk.Now), clk
}

func TestLeaseExpiresWhenTheClockAdvances(t *testing.T) {
	ctx := context.Background()
	st, clk := clockStore(t, "k")

	if _, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "a", AcquiredAt: clk.Now(), TTLSeconds: 10},
	); err != nil {
		t.Fatal(err)
	}

	clk.Advance(10 * time.Second) // exactly the TTL: not yet expired

	_, err := st.TryAcquire(ctx, lock.Lock{Owner: "b", AcquiredAt: clk.Now(), TTLSeconds: 10})

	var he *lock.HeldError
	if !errors.As(err, &he) || he.Holder.Owner != "a" {
		t.Fatalf("at the TTL: %v, want held by a", err)
	}

	clk.Advance(time.Millisecond)

	prev, err := st.TryAcquire(ctx, lock.Lock{Owner: "b", AcquiredAt: clk.Now(), TTLSeconds: 10})
	if err != nil || prev == nil || prev.Owner != "a" {
		t.Fatalf("past the TTL: prev=%v err=%v, want takeover from a", prev, err)
	}
}

func TestRenewUsesTheStoreClock(t *testing.T) {
	ctx := context.Background()
	st, clk := clockStore(t, "k")

	if _, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "a", AcquiredAt: clk.Now(), TTLSeconds: 10},
	); err != nil {
		t.Fatal(err)
	}

	clk.Advance(8 * time.Second)

	got, err := st.Renew(ctx, "a", 0, false)
	if err != nil || !got.AcquiredAt.Equal(clk.Now()) {
		t.Fatalf("Renew = %v, %v; want AcquiredAt = the fake now", got, err)
	}

	clk.Advance(8 * time.Second) // 16s after the first acquire, 8s after the renewal

	if _, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "b", AcquiredAt: clk.Now(), TTLSeconds: 10},
	); err == nil {
		t.Fatal("renewed lease was taken over")
	}
}

func TestSemaphoreFullErrorUsesTheStoreClock(t *testing.T) {
	ctx := context.Background()
	st, clk := clockStore(t, "s")
	sem := lock.NewSemaphore(st, 2)

	for _, ttl := range []int{30, 60} {
		if _, _, err := sem.TryAcquire(
			ctx,
			lock.Lock{Owner: "x", AcquiredAt: clk.Now(), TTLSeconds: ttl},
		); err != nil {
			t.Fatal(err)
		}
	}

	clk.Advance(10 * time.Second)

	_, _, err := sem.TryAcquire(ctx, lock.Lock{Owner: "y", AcquiredAt: clk.Now(), TTLSeconds: 5})

	var fe *lock.FullError
	if !errors.As(err, &fe) {
		t.Fatalf("got %v, want FullError", err)
	}

	if got := fe.NextFree(); got != 20*time.Second {
		t.Fatalf("NextFree = %s, want 20s", got)
	}
}
