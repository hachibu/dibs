package lock_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

// beforeDelete runs hook once, just before the first DELETE is forwarded.
type beforeDelete struct {
	next http.RoundTripper
	hook func()
	once sync.Once
	// always runs hook before every DELETE, not just the first.
	always bool
}

func (b *beforeDelete) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodDelete {
		if b.always {
			b.hook()
		} else {
			b.once.Do(b.hook)
		}
	}

	return b.next.RoundTrip(r)
}

// racingStores returns a store whose first DELETE is preceded by hook(other),
// and a second, plain store on the same bucket.
func racingStores(t *testing.T, hook func(other lock.Store)) (lock.Store, lock.Store) {
	t.Helper()

	return racingStoresAlways(t, false, hook)
}

// racingStoresAlways is racingStores, optionally running hook before every DELETE.
func racingStoresAlways(
	t *testing.T,
	always bool,
	hook func(other lock.Store),
) (lock.Store, lock.Store) {
	t.Helper()

	srv := httptest.NewServer(s3test.NewServer())
	t.Cleanup(srv.Close)

	mk := func(hc aws.HTTPClient) *s3.Client {
		return s3.New(s3.Options{
			BaseEndpoint: aws.String(srv.URL),
			UsePathStyle: true,
			Region:       "us-east-1",
			Credentials:  aws.AnonymousCredentials{},
			HTTPClient:   hc,
		})
	}

	other := lock.NewStore(mk(srv.Client()), "test", "k", "us-east-1")
	rt := &beforeDelete{next: http.DefaultTransport, hook: func() { hook(other) }, always: always}
	mine := lock.NewStore(mk(&http.Client{Transport: rt}), "test", "k", "us-east-1")

	return mine, other
}

func TestReleaseTakenOverBetweenReadAndDelete(t *testing.T) {
	ctx := context.Background()
	bob := lock.Lock{Owner: "bob", AcquiredAt: time.Now().UTC(), TTLSeconds: 60}

	mine, other := racingStores(t, func(o lock.Store) {
		if _, err := o.Release(ctx, "alice", true); err != nil {
			t.Errorf("competing release: %v", err)
		}

		if _, err := o.TryAcquire(ctx, bob); err != nil {
			t.Errorf("competing acquire: %v", err)
		}
	})

	if _, err := mine.TryAcquire(
		ctx,
		lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60},
	); err != nil {
		t.Fatal(err)
	}

	_, err := mine.Release(ctx, "alice", false)

	var he *lock.HeldError
	if !errors.As(err, &he) || he.Holder.Owner != "bob" {
		t.Fatalf("Release = %v, want HeldError naming bob", err)
	}

	cur, _, err := other.Get(ctx)
	if err != nil || cur.Owner != "bob" {
		t.Fatalf("lock after = %v, %v; want bob's lock untouched", cur, err)
	}
}

func TestReleaseDeletedBetweenReadAndDelete(t *testing.T) {
	ctx := context.Background()

	mine, other := racingStores(t, func(o lock.Store) {
		if _, err := o.Release(ctx, "alice", true); err != nil {
			t.Errorf("competing release: %v", err)
		}
	})

	if _, err := mine.TryAcquire(
		ctx,
		lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := mine.Release(ctx, "alice", false); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("Release = %v, want ErrNotHeld", err)
	}

	if _, _, err := other.Get(ctx); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("Get = %v, want ErrNotHeld", err)
	}
}

func TestReleaseKeepsLosingTheRace(t *testing.T) {
	ctx := context.Background()

	// The owner's lock is renewed before every delete, so both attempts lose.
	mine, _ := racingStoresAlways(t, true, func(o lock.Store) {
		if _, err := o.Renew(ctx, "alice", 0, false); err != nil {
			t.Errorf("competing renew: %v", err)
		}
	})

	if _, err := mine.TryAcquire(
		ctx,
		lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60},
	); err != nil {
		t.Fatal(err)
	}

	_, err := mine.Release(ctx, "alice", false)
	if !errors.Is(err, lock.ErrReleaseRace) {
		t.Fatalf("Release = %v, want ErrReleaseRace", err)
	}

	if want := "lock changed while releasing, try again"; err.Error() != want {
		t.Fatalf("message = %q, want %q", err, want)
	}
}
