package lock_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

// lossyStore returns a store whose first request matching match lands on the
// server but loses its reply, so the SDK's own retryer sends it again (backoff
// capped so the test is quick), and a plain store on the same bucket.
func lossyStore(
	t *testing.T,
	key string,
	match func(*http.Request) bool,
) (lock.Store, lock.Store, *s3test.LoseReplies) {
	t.Helper()

	srv := httptest.NewServer(s3test.New())
	t.Cleanup(srv.Close)

	mk := func(hc aws.HTTPClient) *s3.Client {
		return s3.New(s3.Options{
			BaseEndpoint: aws.String(srv.URL),
			UsePathStyle: true,
			Region:       "us-east-1",
			Credentials:  aws.AnonymousCredentials{},
			HTTPClient:   hc,
			Retryer:      retry.AddWithMaxBackoffDelay(retry.NewStandard(), time.Millisecond),
		})
	}

	lr := &s3test.LoseReplies{Next: srv.Client().Transport, Match: match, Lose: 1}
	mine := lock.NewStore(mk(&http.Client{Transport: lr}), "test", key, "us-east-1")
	other := lock.NewStore(mk(srv.Client()), "test", key, "us-east-1")

	return mine, other, lr
}

// wantResent checks that the lost request really was sent again by the SDK.
func wantResent(t *testing.T, lr *s3test.LoseReplies) {
	t.Helper()

	if lr.Lost() != 1 || lr.Matched() < 2 {
		t.Fatalf("lost %d replies, %d matching requests; want 1 lost and the request resent",
			lr.Lost(), lr.Matched())
	}
}

// A create PUT that lands but whose reply is lost is resent by the SDK and
// gets PreconditionFailed: the object there is the caller's own. That is a win,
// not a lock held by someone else.
func TestCreateWhoseReplyIsLostIsAWin(t *testing.T) {
	ctx := context.Background()
	mine, other, lr := lossyStore(t, "k", s3test.IsCreate)

	l := lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60}

	prev, err := mine.TryAcquire(ctx, l)
	if err != nil || prev != nil {
		t.Fatalf("TryAcquire = %v, %v; want nil, nil (the lock that landed is ours)", prev, err)
	}

	wantResent(t, lr)

	cur, _, err := other.Get(ctx)
	if err != nil || *cur != l {
		t.Fatalf("lock = %v, %v; want %v", cur, err, l)
	}
}

// A takeover PUT that lands but whose reply is lost is resent and gets
// PreconditionFailed (the ETag is now that of the caller's own write). That is
// a win that took over the expired lock, not ErrRace.
func TestTakeoverWhoseReplyIsLostIsAWin(t *testing.T) {
	ctx := context.Background()
	mine, other, lr := lossyStore(t, "k", s3test.IsSwap)

	old := lock.Lock{Owner: "bob", AcquiredAt: time.Now().Add(-time.Hour).UTC(), TTLSeconds: 1}
	if _, err := other.TryAcquire(ctx, old); err != nil {
		t.Fatal(err)
	}

	l := lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60}

	prev, err := mine.TryAcquire(ctx, l)
	if err != nil || prev == nil || *prev != old {
		t.Fatalf("TryAcquire = %v, %v; want bob's expired lock, nil", prev, err)
	}

	wantResent(t, lr)

	cur, _, err := other.Get(ctx)
	if err != nil || *cur != l {
		t.Fatalf("lock = %v, %v; want %v", cur, err, l)
	}
}

// A lost create reply in a semaphore pass must not make the pass go on to a
// second slot, leaving the first one orphaned in the caller's name.
func TestSemaphoreLostReplyTakesOneSlot(t *testing.T) {
	ctx := context.Background()
	mine, other, lr := lossyStore(t, "sem", s3test.IsCreate)
	sem := lock.NewSemaphore(mine, 2)

	l := lock.Lock{Owner: "alice", AcquiredAt: time.Now().UTC(), TTLSeconds: 60}

	n, _, err := sem.TryAcquire(ctx, l)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}

	wantResent(t, lr)

	held, err := lock.NewSemaphore(other, 2).Held(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(held) != 1 || held[n] != l {
		t.Fatalf("held slots = %v; want only slot %d, held by alice", held, n)
	}
}

// Only the exact lock the caller wrote, after its PUT was retried, counts as
// its own: another lock under the same owner name (an earlier acquire, say) is
// still held, and so is an identical lock when the PUT was sent only once (it
// failed, so someone else wrote that lock).
func TestSameOwnerOtherLockIsStillHeld(t *testing.T) {
	ctx := context.Background()
	st, _ := countingStore(t, "k")

	now := time.Now().UTC()
	first := lock.Lock{Owner: "alice", AcquiredAt: now, TTLSeconds: 60}

	if _, err := st.TryAcquire(ctx, first); err != nil {
		t.Fatal(err)
	}

	for _, l := range []lock.Lock{
		first,
		{Owner: "alice", AcquiredAt: now.Add(time.Nanosecond), TTLSeconds: 60},
		{Owner: "alice", AcquiredAt: now, TTLSeconds: 30},
	} {
		_, err := st.TryAcquire(ctx, l)

		var he *lock.HeldError
		if !errors.As(err, &he) || he.Holder != first {
			t.Fatalf("TryAcquire(%v) = %v; want HeldError naming %v", l, err, first)
		}
	}
}
