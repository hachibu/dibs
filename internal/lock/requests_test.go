package lock_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

// countingStore is like newStore but keeps the fake so tests can read its
// request counters.
func countingStore(t *testing.T, key string) (lock.Store, *s3test.Server) {
	t.Helper()

	fake := s3test.NewServer()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})

	return lock.NewStore(c, "test", key, "us-east-1"), fake
}

func wantRequests(t *testing.T, fake *s3test.Server, want map[string]int) {
	t.Helper()

	got := fake.Requests()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s requests = %d, want %d (all: %v)", k, got[k], v, got)
		}
	}

	for k, v := range got {
		if _, ok := want[k]; !ok && v != 0 {
			t.Errorf("unexpected %s requests = %d (all: %v)", k, v, got)
		}
	}
}

func TestMutexAcquireRequests(t *testing.T) {
	ctx := context.Background()
	st, fake := countingStore(t, "locks/m")

	// Free lock: one create-only PUT wins it; nothing is read first.
	if _, err := st.TryAcquire(ctx, lock.Lock{Owner: "a", AcquiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	wantRequests(t, fake, map[string]int{"PUT-conditional": 1})
}

func TestMutexReleaseRequests(t *testing.T) {
	ctx := context.Background()
	st, fake := countingStore(t, "locks/m")

	if _, err := st.TryAcquire(ctx, lock.Lock{Owner: "a", AcquiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	fake.ResetRequests()

	// One GET to read the owner and ETag, then one DELETE guarded by If-Match.
	if _, err := st.Release(ctx, "a", false); err != nil {
		t.Fatal(err)
	}

	wantRequests(t, fake, map[string]int{"GET": 1, "DELETE-conditional": 1})
}

func TestMutexContendedRequests(t *testing.T) {
	ctx := context.Background()
	st, fake := countingStore(t, "locks/m")

	if _, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "a", AcquiredAt: time.Now(), TTLSeconds: 60},
	); err != nil {
		t.Fatal(err)
	}

	fake.ResetRequests()

	// Refused create-only PUT, then one GET to describe the live holder.
	_, err := st.TryAcquire(ctx, lock.Lock{Owner: "b", AcquiredAt: time.Now()})

	var he *lock.HeldError
	if !errors.As(err, &he) {
		t.Fatalf("want HeldError, got %v", err)
	}

	wantRequests(t, fake, map[string]int{"PUT-conditional": 1, "GET": 1})
}

func TestMutexTakeoverRequests(t *testing.T) {
	ctx := context.Background()
	st, fake := countingStore(t, "locks/m")

	old := lock.Lock{Owner: "a", AcquiredAt: time.Now().Add(-time.Minute), TTLSeconds: 1}
	if _, err := st.TryAcquire(ctx, old); err != nil {
		t.Fatal(err)
	}

	fake.ResetRequests()

	// Refused create-only PUT, GET to see it expired, then an If-Match PUT to
	// take it over: 2 conditional PUTs and 1 GET.
	prev, err := st.TryAcquire(ctx, lock.Lock{Owner: "b", AcquiredAt: time.Now(), TTLSeconds: 1})
	if err != nil || prev == nil {
		t.Fatalf("want takeover, got prev=%v err=%v", prev, err)
	}

	wantRequests(t, fake, map[string]int{"PUT-conditional": 2, "GET": 1})
}

func TestSemaphoreRequests(t *testing.T) {
	ctx := context.Background()

	const n = 4

	t.Run("free", func(t *testing.T) {
		st, fake := countingStore(t, "locks/s")
		sem := lock.NewSemaphore(st, n)

		// The first slot tried is free: one create-only PUT, whichever slot
		// the random start picks.
		if _, _, err := sem.TryAcquire(
			ctx,
			lock.Lock{Owner: "a", AcquiredAt: time.Now()},
		); err != nil {
			t.Fatal(err)
		}

		wantRequests(t, fake, map[string]int{"PUT-conditional": 1})
	})

	t.Run("full", func(t *testing.T) {
		st, fake := countingStore(t, "locks/s")
		sem := lock.NewSemaphore(st, n)

		for range n {
			if _, _, err := sem.TryAcquire(
				ctx,
				lock.Lock{Owner: "a", AcquiredAt: time.Now(), TTLSeconds: 60},
			); err != nil {
				t.Fatal(err)
			}
		}

		fake.ResetRequests()

		// Every slot costs a refused PUT plus a GET to read its holder, so a
		// failed attempt is 2N requests (N PUTs + N GETs), not N.
		_, _, err := sem.TryAcquire(ctx, lock.Lock{Owner: "z", AcquiredAt: time.Now()})

		var fe *lock.FullError
		if !errors.As(err, &fe) {
			t.Fatalf("want FullError, got %v", err)
		}

		wantRequests(t, fake, map[string]int{"PUT-conditional": n, "GET": n})
	})

	t.Run("takeover", func(t *testing.T) {
		st, fake := countingStore(t, "locks/s")
		sem := lock.NewSemaphore(st, 1)

		old := lock.Lock{Owner: "a", AcquiredAt: time.Now().Add(-time.Minute), TTLSeconds: 1}
		if _, _, err := sem.TryAcquire(ctx, old); err != nil {
			t.Fatal(err)
		}

		fake.ResetRequests()

		// Same as the mutex: create-only PUT refused, GET, If-Match PUT.
		_, prev, err := sem.TryAcquire(
			ctx,
			lock.Lock{Owner: "b", AcquiredAt: time.Now(), TTLSeconds: 1},
		)
		if err != nil || prev == nil {
			t.Fatalf("want takeover, got prev=%v err=%v", prev, err)
		}

		wantRequests(t, fake, map[string]int{"PUT-conditional": 2, "GET": 1})
	})
}
