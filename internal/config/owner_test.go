package config

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

// fakeGit answers git config lookups from a map.
func fakeGit(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDefaultOwner(t *testing.T) {
	email := fakeGit(map[string]string{"user.email": "ray@example.com", "user.name": "Ray"})
	name := fakeGit(map[string]string{"user.name": "Ray"})
	none := fakeGit(nil)

	for _, tc := range []struct {
		git        func(string) string
		user, host string
		want       string
	}{
		{email, "ray", "laptop", "ray@example.com (laptop)"},
		{email, "ray", "laptop.local", "ray@example.com (laptop)"},
		{email, "ray", "", "ray@example.com"},
		{name, "ray", "ci-runner-7.internal", "Ray (ci-runner-7)"},
		{none, "ray", "laptop.local", "ray@laptop.local"},
	} {
		if got := defaultOwner(tc.git, tc.user, tc.host); got != tc.want {
			t.Errorf("defaultOwner(%q, %q) = %q, want %q", tc.user, tc.host, got, tc.want)
		}
	}
}

// The regression test for NoStaleDelete with the CLI's default owner (spec/README.md): the
// same person on two machines must get two different owner names.
func TestDefaultOwnerDiffersAcrossMachines(t *testing.T) {
	git := fakeGit(map[string]string{"user.email": "ray@example.com"})

	a, b := defaultOwner(git, "ray", "laptop"), defaultOwner(git, "ray", "ci-runner-7")
	if a == b {
		t.Fatalf("both machines default to %q", a)
	}
}

// TLC's shortest counterexample to NoStaleDelete (spec/README.md), with each client's owner
// from the default-owner logic on its own machine: TTL 2, B's clock one tick ahead. B takes
// over A's expired lock; A's late renew and release must then fail and leave B's lock alone.
// See internal/lock/shared_owner_test.go for the same run with a shared name.
func TestDefaultOwnersCannotTouchASuccessorsLock(t *testing.T) {
	ctx := context.Background()
	st := fakeStore(t)

	clkA, clkB := clocktest.New(), clocktest.New()
	clkB.Advance(time.Second)

	a, b := st.WithClock(clkA.Now), st.WithClock(clkB.Now)

	git := fakeGit(map[string]string{"user.email": "ray@example.com"})
	ownerA, ownerB := defaultOwner(git, "ray", "laptop"), defaultOwner(git, "ray", "ci-runner-7")

	const ttl = 2

	if _, err := a.TryAcquire(
		ctx,
		lock.Lock{Owner: ownerA, AcquiredAt: a.Now(), TTLSeconds: ttl},
	); err != nil {
		t.Fatal(err)
	}

	clkA.Advance(2 * time.Second) // A at 2: its lease is not over yet, so it renews
	clkB.Advance(2 * time.Second) // B at 3: the lease looks expired

	prev, err := b.TryAcquire(ctx, lock.Lock{Owner: ownerB, AcquiredAt: b.Now(), TTLSeconds: ttl})
	if err != nil || prev == nil {
		t.Fatalf("B's takeover: prev=%v err=%v", prev, err)
	}

	_, etag, err := b.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var he *lock.HeldError

	if _, err = a.Renew(ctx, ownerA, 0, false); !errors.As(err, &he) {
		t.Errorf("A's late renew: %v, want a HeldError", err)
	}

	if _, err = a.Release(ctx, ownerA, false); !errors.As(err, &he) {
		t.Errorf("A's late release: %v, want a HeldError", err)
	}

	after, etag2, err := b.Get(ctx)
	if err != nil {
		t.Fatalf("B's lock after A's renew and release: %v, want it untouched", err)
	}

	if after.Owner != ownerB || etag2 != etag {
		t.Fatalf("B's lock changed: %+v (ETag %s, was %s)", after, etag2, etag)
	}
}

// fakeStore is a lock store on an in-memory S3.
func fakeStore(t *testing.T) lock.Store {
	t.Helper()

	srv := httptest.NewServer(s3test.New())
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})

	return lock.NewStore(c, "test", "k", "us-east-1")
}
