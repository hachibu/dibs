package dibs_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/s3test"
	"github.com/hachibu/dibs/pkg/dibs"
)

func newClient(t *testing.T) *dibs.Client {
	t.Helper()

	srv := httptest.NewServer(s3test.NewServer())
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})

	cl := dibs.New(c, "test", dibs.WithOwner("tester"))
	dibs.SetPollForTest(cl, 50*time.Millisecond)

	return cl
}

func TestMutexIsExclusive(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)

	a, err := c.Mutex("locks/m").TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Mutex("locks/m").TryAcquire(ctx)

	var he *dibs.HeldError
	if !errors.Is(err, dibs.ErrHeld) || !errors.As(err, &he) || len(he.Owners) != 1 ||
		!strings.HasPrefix(he.Owners[0], "tester") {
		t.Fatalf("second TryAcquire: %v, want a HeldError naming the first holder", err)
	}

	if err = a.Release(ctx); err != nil {
		t.Fatal(err)
	}

	b, err := c.Mutex("locks/m").TryAcquire(ctx)
	if err != nil {
		t.Fatalf("after release: %v, want the lock to be free", err)
	}

	_ = b.Release(ctx)
}

func TestAcquireWaitsForRelease(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	m := c.Mutex("locks/m")

	a, err := m.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(200 * time.Millisecond)

		_ = a.Release(context.Background())
	}()

	start := time.Now()

	b, err := m.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = b.Release(ctx) }()

	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("got the lock after %s, before it was released", d)
	}
}

func TestLockHonorsContext(t *testing.T) {
	c := newClient(t)

	a, err := c.Mutex("locks/m").Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = a.Release(context.Background()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	if _, err := c.Mutex("locks/m").Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want DeadlineExceeded", err)
	}
}

func TestLeaseIsRenewedWhileHeld(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	m := c.Mutex("locks/m", dibs.WithTTL(time.Second))

	a, err := m.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(2500 * time.Millisecond) // 2.5 TTLs: only renewal keeps it alive

	if _, err := m.TryAcquire(ctx); !errors.Is(err, dibs.ErrHeld) {
		t.Fatalf("lock was lost despite renewal: %v", err)
	}

	select {
	case <-a.Lost():
		t.Fatal("lease reported lost")
	default:
	}

	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
}

var errNeverCancelled = errors.New("fn was never cancelled")

func TestDoCancelsWhenLeaseIsLost(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	m := c.Mutex("locks/m", dibs.WithTTL(time.Second))

	err := m.Do(ctx, func(ctx context.Context) error {
		// An operator force-releases our lock and someone else takes it.
		if err := dibs.StealForTest(ctx, c, "locks/m"); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(3 * time.Second):
			return errNeverCancelled
		}
	})

	if !errors.Is(err, dibs.ErrLeaseLost) {
		t.Fatalf("Do returned %v, want ErrLeaseLost", err)
	}
}

func TestSemaphoreDoLimitsConcurrency(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	sem := c.Semaphore("locks/s", 3)

	var (
		wg           sync.WaitGroup
		inside, peak atomic.Int32
	)

	for range 9 {
		wg.Go(func() {
			err := sem.Do(ctx, func(context.Context) error {
				n := inside.Add(1)
				for p := peak.Load(); n > p; p = peak.Load() {
					if peak.CompareAndSwap(p, n) {
						break
					}
				}

				time.Sleep(100 * time.Millisecond)
				inside.Add(-1)

				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()

	if peak.Load() != 3 {
		t.Fatalf("peak concurrency %d, want 3", peak.Load())
	}
}

func TestLeaseSlot(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)

	m, err := c.Mutex("locks/m").TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = m.Release(context.Background()) }()

	if m.Slot() != -1 {
		t.Fatalf("mutex slot = %d, want -1", m.Slot())
	}

	sem := c.Semaphore("locks/s", 2)

	a, err := sem.TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = a.Release(context.Background()) }()

	b, err := sem.TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = b.Release(context.Background()) }()

	if a.Slot() == b.Slot() || a.Slot() < 0 || a.Slot() > 1 || b.Slot() < 0 || b.Slot() > 1 {
		t.Fatalf("slots %d and %d, want 0 and 1 in some order", a.Slot(), b.Slot())
	}
}

// newClockClient is newClient with a fake clock, so a lease can be expired by
// advancing the clock. Leases use a one hour TTL so the real-time renewal
// ticker (TTL/3) never fires during the test.
func newClockClient(t *testing.T) (*dibs.Client, *clocktest.Clock) {
	t.Helper()

	c := newClient(t)
	clk := clocktest.New()
	dibs.SetClockForTest(c, clk.Now)

	return c, clk
}

func TestExpiredLeaseIsTakenOver(t *testing.T) {
	ctx := t.Context()
	c, clk := newClockClient(t)
	ttl := dibs.WithTTL(time.Hour)

	a, err := c.Mutex("locks/m", ttl).TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	clk.Advance(30 * time.Minute)

	_, err = c.Mutex("locks/m", ttl).TryAcquire(ctx)

	var he *dibs.HeldError
	if !errors.As(err, &he) || he.RetryAfter != 30*time.Minute {
		t.Fatalf("half way: %v, want held with RetryAfter 30m", err)
	}

	clk.Advance(31 * time.Minute)

	b, err := c.Mutex("locks/m", ttl).
		Acquire(ctx)
		// waits for nothing: the lease is already expired
	if err != nil {
		t.Fatal(err)
	}

	if err := a.Release(ctx); !errors.Is(err, dibs.ErrLeaseLost) {
		t.Fatalf("old holder Release = %v, want ErrLeaseLost", err)
	}

	if err := b.Release(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFullSemaphoreFreesUpWhenALeaseExpires(t *testing.T) {
	ctx := t.Context()
	c, clk := newClockClient(t)
	sem := c.Semaphore("locks/s", 2, dibs.WithTTL(time.Hour))

	for range 2 {
		l, err := sem.TryAcquire(ctx)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = l.Release(context.Background()) }() // the first is lost by then

		clk.Advance(10 * time.Minute)
	}

	// Slots were taken 20m and 10m ago: the first runs out in 40m.
	_, err := sem.TryAcquire(ctx)

	var he *dibs.HeldError
	if !errors.As(err, &he) || he.RetryAfter != 40*time.Minute {
		t.Fatalf("full: %v, want held with RetryAfter 40m", err)
	}

	clk.Advance(41 * time.Minute)

	l, err := sem.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_ = l.Release(ctx)
}
