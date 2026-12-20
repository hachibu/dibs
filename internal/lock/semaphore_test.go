package lock_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

func newStore(t *testing.T, key string) lock.Store {
	t.Helper()

	srv := httptest.NewServer(s3test.NewServer())
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})

	return lock.NewStore(c, "test", key, "us-east-1")
}

func acquire(ctx context.Context, t *testing.T, sem lock.Semaphore, l lock.Lock) (int, error) {
	t.Helper()

	for {
		n, _, err := sem.TryAcquire(ctx, l)
		if !errors.Is(err, lock.ErrRace) {
			return n, err
		}
	}
}

func TestSemaphoreAdmitsExactlyN(t *testing.T) {
	ctx := context.Background()
	sem := lock.NewSemaphore(newStore(t, "locks/db"), 3)

	var (
		wg   sync.WaitGroup
		won  atomic.Int32
		full atomic.Int32
	)

	for i := range 12 {
		wg.Go(func() {
			_, err := acquire(
				ctx,
				t,
				sem,
				lock.Lock{Owner: fmt.Sprint("w", i), AcquiredAt: time.Now()},
			)

			var fe *lock.FullError
			switch {
			case err == nil:
				won.Add(1)
			case errors.As(err, &fe):
				full.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		})
	}

	wg.Wait()

	if won.Load() != 3 || full.Load() != 9 {
		t.Fatalf("won=%d full=%d, want 3 and 9", won.Load(), full.Load())
	}
}

func waitForSlot(ctx context.Context, t *testing.T, sem lock.Semaphore, owner string) {
	t.Helper()

	for {
		if _, err := acquire(
			ctx,
			t,
			sem,
			lock.Lock{Owner: owner, AcquiredAt: time.Now()},
		); err == nil {
			return
		}

		time.Sleep(time.Millisecond)
	}
}

// raise sets m to v if v is bigger.
func raise(m *atomic.Int32, v int32) {
	for p := m.Load(); v > p; p = m.Load() {
		if m.CompareAndSwap(p, v) {
			return
		}
	}
}

func TestSemaphoreNeverExceedsN(t *testing.T) {
	ctx := context.Background()
	sem := lock.NewSemaphore(newStore(t, "locks/db"), 2)

	var (
		wg           sync.WaitGroup
		inside, peak atomic.Int32
		done         atomic.Int32
	)

	for i := range 8 {
		wg.Go(func() {
			owner := fmt.Sprint("w", i)

			for range 5 {
				waitForSlot(ctx, t, sem, owner)
				raise(&peak, inside.Add(1))

				time.Sleep(2 * time.Millisecond)
				inside.Add(-1)

				if _, err := sem.Release(ctx, owner, false); err != nil {
					t.Errorf("release: %v", err)
				}

				done.Add(1)
			}
		})
	}

	wg.Wait()

	if peak.Load() > 2 || done.Load() != 40 {
		t.Fatalf("peak=%d done=%d, want peak <= 2 and 40 done", peak.Load(), done.Load())
	}
}

func TestExpiredSlotsAreTakenOver(t *testing.T) {
	ctx := context.Background()
	sem := lock.NewSemaphore(newStore(t, "locks/pool"), 2)

	// Two slots taken 2s ago with a 1s lease have expired; the third is live.
	old := time.Now().Add(-2 * time.Second)
	for _, o := range []string{"a", "b"} {
		if _, err := acquire(
			ctx,
			t,
			sem,
			lock.Lock{Owner: o, AcquiredAt: old, TTLSeconds: 1},
		); err != nil {
			t.Fatal(err)
		}
	}

	// Both slots are expired, so the next two calls take them over...
	for _, o := range []string{"c", "d"} {
		if _, err := acquire(
			ctx,
			t,
			sem,
			lock.Lock{Owner: o, AcquiredAt: time.Now(), TTLSeconds: 1},
		); err != nil {
			t.Fatalf("%s should take over an expired slot: %v", o, err)
		}
	}

	// ...and the semaphore is now full until those leases run out.
	_, err := acquire(ctx, t, sem, lock.Lock{Owner: "e", AcquiredAt: time.Now(), TTLSeconds: 1})

	var fe *lock.FullError
	if !errors.As(err, &fe) {
		t.Fatalf("want FullError, got %v", err)
	}

	if d := fe.NextFree(); d <= 0 || d > time.Second {
		t.Fatalf("NextFree = %s, want within the 1s lease", d)
	}
}

func TestReleaseOnlyYourOwnSlot(t *testing.T) {
	ctx := context.Background()
	sem := lock.NewSemaphore(newStore(t, "locks/db"), 2)

	if _, err := acquire(
		ctx,
		t,
		sem,
		lock.Lock{Owner: "alice", AcquiredAt: time.Now()},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := sem.Release(ctx, "bob", false); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("bob released alice's slot: %v", err)
	}

	if n, err := sem.Release(ctx, "alice", false); err != nil || n != 1 {
		t.Fatalf("alice release: n=%d err=%v", n, err)
	}

	held, err := sem.Held(ctx)
	if err != nil || len(held) != 0 {
		t.Fatalf("held=%v err=%v, want empty", held, err)
	}
}
