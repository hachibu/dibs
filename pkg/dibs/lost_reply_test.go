package dibs_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
	"github.com/hachibu/dibs/pkg/dibs"
)

// lossyClient is newClient, except that the first create PUT lands on the
// server but its reply is lost, so the SDK's retryer sends it again (backoff
// capped so the test is quick). It also returns a plain store on the bucket.
func lossyClient(t *testing.T) (*dibs.Client, lock.Store, *s3test.LoseReplies) {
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

	lr := &s3test.LoseReplies{Next: srv.Client().Transport, Match: s3test.IsCreate, Lose: 1}
	cl := dibs.New(mk(&http.Client{Transport: lr}), "test", dibs.WithOwner("tester"))
	dibs.SetPollForTest(cl, 50*time.Millisecond)

	return cl, lock.NewStore(mk(srv.Client()), "test", "", "us-east-1"), lr
}

// wantResent checks that the lost request really was sent again by the SDK.
func wantResent(t *testing.T, lr *s3test.LoseReplies) {
	t.Helper()

	if lr.Lost() != 1 || lr.Matched() < 2 {
		t.Fatalf("lost %d replies, %d matching requests; want 1 lost and the request resent",
			lr.Lost(), lr.Matched())
	}
}

// A semaphore acquire whose create reply is lost holds one slot, the one it
// reports, and releasing it leaves no slot behind in the caller's name.
func TestSemaphoreLostReplyLeavesNoOrphan(t *testing.T) {
	ctx := t.Context()
	c, plain, lr := lossyClient(t)

	l, err := c.Semaphore("locks/s", 2).TryAcquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	wantResent(t, lr)

	held, err := lock.NewSemaphore(plain.At("locks/s"), 2).Held(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := held[l.Slot()]; len(held) != 1 || !ok {
		t.Fatalf("held slots = %v; want only slot %d", held, l.Slot())
	}

	if err = l.Release(ctx); err != nil {
		t.Fatal(err)
	}

	if held, err = lock.NewSemaphore(plain.At("locks/s"), 2).Held(ctx); err != nil ||
		len(held) != 0 {
		t.Fatalf("after release: held = %v, %v; want no slots", held, err)
	}
}

// A mutex acquire whose create reply is lost returns the lease at once,
// instead of waiting for its own lock's lease to run out.
func TestMutexLostReplyDoesNotWaitOnItself(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c, plain, lr := lossyClient(t)

	l, err := c.Mutex("locks/m", dibs.WithTTL(time.Minute)).Acquire(ctx)
	if err != nil {
		t.Fatalf("Acquire = %v; want the lease (the lock that landed is ours)", err)
	}

	wantResent(t, lr)

	if err = l.Release(ctx); err != nil {
		t.Fatal(err)
	}

	if cur, _, err := plain.At("locks/m").Get(ctx); err == nil {
		t.Fatalf("after release: lock %v still there", cur)
	}
}
