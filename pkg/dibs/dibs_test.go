package dibs_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/fakes3"
	"github.com/hachibu/dibs/pkg/dibs"
)

func newClient(t *testing.T) *dibs.Client {
	t.Helper()

	srv := httptest.NewServer(fakes3.New())
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})

	return dibs.New(c, "test", dibs.WithPollInterval(50*time.Millisecond))
}

func TestMutexIsExclusive(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)

	a, err := c.Mutex("locks/m").TryLock(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Mutex("locks/m").TryLock(ctx)

	var he *dibs.HeldError
	if !errors.Is(err, dibs.ErrHeld) || !errors.As(err, &he) || he.Holders[0].Owner != a.Owner() {
		t.Fatalf("second TryLock: %v, want HeldError naming %s", err, a.Owner())
	}

	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}

	if h, err := c.Mutex("locks/m").Holder(ctx); err != nil || h != nil {
		t.Fatalf("after release: holder=%v err=%v, want free", h, err)
	}
}

func TestLockWaitsForRelease(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	m := c.Mutex("locks/m")

	a, err := m.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(200 * time.Millisecond)

		_ = a.Release(context.Background())
	}()

	start := time.Now()

	b, err := m.Lock(ctx)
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

	a, err := c.Mutex("locks/m").Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = a.Release(context.Background()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	if _, err := c.Mutex("locks/m").Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want DeadlineExceeded", err)
	}
}

func TestLeaseIsRenewedWhileHeld(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	m := c.Mutex("locks/m", dibs.WithTTL(time.Second))

	a, err := m.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(2500 * time.Millisecond) // 2.5 TTLs: only renewal keeps it alive

	if _, err := m.TryLock(ctx); !errors.Is(err, dibs.ErrHeld) {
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

func TestRateLimiterSpacesEvents(t *testing.T) {
	ctx := t.Context()
	c := newClient(t)
	lim := c.RateLimiter("rate/r", 2, time.Second)

	start := time.Now()

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		times []time.Duration
	)

	for range 6 {
		wg.Go(func() {
			if err := lim.Wait(ctx); err != nil {
				t.Error(err)
				return
			}

			mu.Lock()

			times = append(times, time.Since(start))
			mu.Unlock()
		})
	}

	wg.Wait()

	// 6 events at 2 per second: two now, two after ~1s, two after ~2s.
	if d := time.Since(start); d < 2*time.Second || d > 4*time.Second {
		t.Fatalf("6 events took %s, want about 2s (times %v)", d, times)
	}

	if ok, err := lim.Allow(ctx); err != nil || ok {
		t.Fatalf("Allow right after = %v, %v; want false, nil", ok, err)
	}
}
