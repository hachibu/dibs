package dibs_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
	"github.com/hachibu/dibs/pkg/dibs"
)

// These tests check that a lease ends when other clients may take it over:
// at the acquired_at written to S3 plus the TTL. acquired_at is read from the
// clock before the request that writes it, so a lease must not be timed from
// when the response arrives, and Lost must close at that deadline rather than
// at the next renewal tick after it.

const leaseTTL = time.Hour // renewals every 20m

// rig is a client on s3test whose leases run on a fake clock, with a hook that
// sees every S3 request before s3test does. The hook can advance the clock
// (the request takes that long) or fail the request with a 503.
type rig struct {
	c   *dibs.Client
	clk *clocktest.Clock
	raw lock.Store // reads the lock without going through the hook

	mu   sync.Mutex
	hook func(*http.Request) bool // true fails the request
}

func newRig(t *testing.T) *rig {
	t.Helper()

	fake := s3test.New()
	r := &rig{clk: clocktest.New()}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.intercept(req) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, "<Error><Code>ServiceUnavailable</Code></Error>")

			return
		}

		fake.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)

	direct := httptest.NewServer(fake)
	t.Cleanup(direct.Close)

	r.c = dibs.New(s3Client(srv.URL), "test", dibs.WithOwner("tester"))
	dibs.SetFakeClockForTest(r.c, r.clk)
	r.raw = lock.NewStore(s3Client(direct.URL), "test", "locks/m", "us-east-1")

	return r
}

// s3Client talks to url without retrying, so a failed request fails at once.
func s3Client(url string) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(url),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
		Retryer:      aws.NopRetryer{},
	})
}

func (r *rig) setHook(h func(*http.Request) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.hook = h
}

func (r *rig) intercept(req *http.Request) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.hook != nil && r.hook(req)
}

// acquire takes locks/m and releases it when the test ends.
func (r *rig) acquire(t *testing.T) *dibs.Lease {
	t.Helper()

	l, err := r.c.Mutex("locks/m", dibs.WithTTL(leaseTTL)).TryAcquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Release(context.Background()) })

	return l
}

// settle waits until the lease's goroutine is asleep on its one timer, or has
// stopped because the lease was lost.
func (r *rig) settle(t *testing.T, l *dibs.Lease) {
	t.Helper()

	give := time.Now().Add(10 * time.Second)
	for !isLost(l) && (!dibs.LeaseAsleepForTest(l) || r.clk.Pending() != 1) {
		if time.Now().After(give) {
			t.Fatal("the lease's goroutine never went back to sleep")
		}

		time.Sleep(50 * time.Microsecond)
	}
}

// lostAfter advances the clock a minute at a time until Lost closes, and
// returns how long after start that was (or -1 if not within 2 TTLs).
func (r *rig) lostAfter(t *testing.T, l *dibs.Lease, start time.Time) time.Duration {
	t.Helper()

	r.settle(t, l)

	for {
		at := r.clk.Now().Sub(start)

		switch {
		case isLost(l):
			return at
		case at >= 2*leaseTTL:
			return -1
		}

		r.clk.Advance(time.Minute)
		r.settle(t, l)
	}
}

func isLost(l *dibs.Lease) bool {
	select {
	case <-l.Lost():
		return true
	default:
		return false
	}
}

func isCreate(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*"
}

func isSwap(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("If-Match") != ""
}

func failAll(*http.Request) bool { return true }

func wantLostAt(t *testing.T, got, want time.Duration) {
	t.Helper()

	if got != want {
		t.Fatalf("Lost closed %v after the lock's acquired_at, want %v "+
			"(acquired_at + TTL, when other clients may take it over)", got, want)
	}
}

func TestLeaseEndsAtDeadlineAfterSlowAcquire(t *testing.T) {
	r := newRig(t)
	t0 := r.clk.Now()

	// The create PUT takes 10m: acquired_at is t0, the response comes at t0+10m.
	r.setHook(func(req *http.Request) bool {
		if isCreate(req) {
			r.clk.Advance(10 * time.Minute)
		}

		return false
	})

	l := r.acquire(t)

	r.setHook(failAll) // no renewal gets through

	wantLostAt(t, r.lostAfter(t, l, t0), leaseTTL)
}

func TestLeaseEndsAtDeadlineAfterSlowTakeover(t *testing.T) {
	r := newRig(t)
	t0 := r.clk.Now()

	crashed := lock.Lock{Owner: "crashed", AcquiredAt: t0.Add(-2 * leaseTTL), TTLSeconds: 3600}
	if _, err := r.raw.TryAcquire(t.Context(), crashed); err != nil {
		t.Fatal(err)
	}

	// A takeover is a create PUT, a GET and a swap PUT, 5m each. acquired_at
	// is read before the first, so the lease is 15m old when it's granted.
	r.setHook(func(*http.Request) bool {
		r.clk.Advance(5 * time.Minute)

		return false
	})

	l := r.acquire(t)

	r.setHook(failAll)

	wantLostAt(t, r.lostAfter(t, l, t0), leaseTTL)
}

func TestLeaseEndsAtDeadlineAfterSlowRenewal(t *testing.T) {
	r := newRig(t)
	t0 := r.clk.Now()
	l := r.acquire(t)

	// The renewal at t0+20m writes acquired_at t0+20m, but its PUT takes 5m.
	// Every request after it fails.
	renewed := false

	r.setHook(func(req *http.Request) bool {
		if renewed {
			return true
		}

		if isSwap(req) {
			renewed = true

			r.clk.Advance(5 * time.Minute)
		}

		return false
	})

	wantLostAt(t, r.lostAfter(t, l, t0), 20*time.Minute+leaseTTL)
}

func TestLeaseEndsAtDeadlineAfterFailedRenewals(t *testing.T) {
	r := newRig(t)
	t0 := r.clk.Now()
	l := r.acquire(t)

	// The renewal at t0+20m reads the lock for a minute, so it writes
	// acquired_at t0+21m, off the 20m renewal ticks. Every renewal after it
	// fails, so the lease runs out at t0+81m, not at the next tick (t0+100m).
	var renewed bool

	r.setHook(func(req *http.Request) bool {
		switch {
		case renewed:
			return true
		case req.Method == http.MethodGet:
			r.clk.Advance(time.Minute)
		case isSwap(req):
			renewed = true
		}

		return false
	})

	wantLostAt(t, r.lostAfter(t, l, t0), 21*time.Minute+leaseTTL)
}

// TestLeaseNeverOutlivesItsDeadline gives requests random latencies and
// failures, and checks at every request and every step of the clock that a
// lease whose Lost is still open is one other clients see as live: the lock is
// ours and now is before its acquired_at + TTL.
func TestLeaseNeverOutlivesItsDeadline(t *testing.T) {
	for seed := range uint64(40) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) { leaseTrial(t, seed) })
	}
}

// leaseTrial is one run of TestLeaseNeverOutlivesItsDeadline: every request
// takes 0-15s, and once the lease is held a random share of them fail.
func leaseTrial(t *testing.T, seed uint64) {
	t.Helper()

	const ttl = time.Minute // renewals every 20s

	rnd := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // reproducible test input
	failRate := rnd.Float64()
	r := newRig(t)

	var (
		l       *dibs.Lease // set once acquired; read and written under r.mu
		problem string
	)

	check := func() {
		if l != nil && problem == "" {
			problem = r.liveOrLost(t, l, ttl)
		}
	}

	r.setHook(func(*http.Request) bool {
		check()
		r.clk.Advance(time.Duration(rnd.IntN(16)) * time.Second)
		check()

		return l != nil && rnd.Float64() < failRate
	})

	got, err := r.c.Mutex("locks/m", dibs.WithTTL(ttl)).TryAcquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = got.Release(context.Background()) })

	r.mu.Lock()
	l = got
	r.mu.Unlock()

	for range 600 {
		r.settle(t, got)

		r.mu.Lock()
		check()

		msg := problem

		r.mu.Unlock()

		if msg != "" {
			t.Fatalf("seed %d, failure rate %.2f: %s", seed, failRate, msg)
		}

		if isLost(got) {
			return
		}

		r.clk.Advance(time.Second)
	}
}

// liveOrLost returns "" if l's Lost is closed (waiting a moment for it if the
// clock has just passed the deadline), or if the lock in S3 is ours and still
// live. Otherwise it describes the problem.
func (r *rig) liveOrLost(t *testing.T, l *dibs.Lease, ttl time.Duration) string {
	t.Helper()

	if isLost(l) {
		return ""
	}

	cur, _, err := r.raw.Get(t.Context())
	if err != nil {
		return "Lost is open but the lock can't be read: " + err.Error()
	}

	now := r.clk.Now()

	if !strings.HasPrefix(cur.Owner, "tester") {
		return "Lost is open but the lock belongs to " + cur.Owner
	}

	over := now.Sub(cur.AcquiredAt.Add(ttl))
	if over < 0 {
		return ""
	}

	// The deadline's timer has fired; Lost closes as soon as the lease's
	// goroutine runs. It can't be waiting on a renewal: this request is it.
	select {
	case <-l.Lost():
		return ""
	case <-time.After(2 * time.Second):
		return fmt.Sprintf("Lost is still open %v after acquired_at + TTL", over)
	}
}
