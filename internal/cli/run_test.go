package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"go.uber.org/goleak"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

// The test binary doubles as the command `run` runs: with helperEnv set it acts
// as the helper instead of running the tests.
const (
	helperEnv      = "DIBS_RUN_HELPER"       // "wait", or "ignore-term" to also ignore SIGTERM
	helperReadyEnv = "DIBS_RUN_HELPER_READY" // the helper creates this file once it is set up
	helperDoneEnv  = "DIBS_RUN_HELPER_DONE"  // the helper exits with helperCode once this exists
	helperCode     = 7

	runKey   = "locks/run"
	runOwner = "runner"
	runTTL   = 30 * time.Second
	patience = 10 * time.Second // how long a test waits for something that should happen
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(helper(mode))
	}

	goleak.VerifyTestMain(m)
}

// helper is the long-running command: it waits for the done file, then exits
// with helperCode. It gives up after a minute so a broken test can't orphan it.
func helper(mode string) int {
	if mode == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	}

	//nolint:gosec // the path comes from the test that started this helper
	if err := os.WriteFile(os.Getenv(helperReadyEnv), nil, 0o600); err != nil {
		return 98
	}

	for range 60_000 {
		//nolint:gosec // the path comes from the test that started this helper
		if _, err := os.Stat(os.Getenv(helperDoneEnv)); err == nil {
			return helperCode
		}

		time.Sleep(time.Millisecond)
	}

	return 99
}

// flakyS3 is the fake S3, but it can answer 503 to this owner's renewals.
type flakyS3 struct {
	fake    *s3test.Server
	failing atomic.Bool
	failed  atomic.Int32 // renewals answered with 503
	renewed atomic.Int32 // renewals passed on to the fake
}

func (f *flakyS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && r.Header.Get("If-Match") != "" {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		r.Body = io.NopCloser(bytes.NewReader(body))

		if bytes.Contains(body, []byte(`"`+runOwner+`"`)) {
			if f.failing.Load() {
				f.failed.Add(1)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")

				return
			}

			defer f.renewed.Add(1)
		}
	}

	f.fake.ServeHTTP(w, r)
}

// syncBuffer is a bytes.Buffer safe to write from run while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.String()
}

type runEnv struct {
	t      *testing.T
	s3     *flakyS3
	client *s3.Client
	clock  *clocktest.Clock // the runner's clock
	st     lock.Store       // the runner's store
	out    *syncBuffer
	done   chan int
	ready  string
	finish string
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()

	f := &flakyS3{fake: s3test.New()}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	client := s3.New(s3.Options{
		BaseEndpoint:     aws.String(srv.URL),
		UsePathStyle:     true,
		Region:           "us-east-1",
		Credentials:      aws.AnonymousCredentials{},
		RetryMaxAttempts: 1, // a 503 should reach dibs, not be retried by the SDK
	})
	clk := clocktest.New()
	dir := t.TempDir()

	return &runEnv{
		t:      t,
		s3:     f,
		client: client,
		clock:  clk,
		st:     lock.NewStore(client, "test", runKey, "us-east-1").WithClock(clk.Now),
		out:    &syncBuffer{},
		done:   make(chan int, 1),
		ready:  filepath.Join(dir, "ready"),
		finish: filepath.Join(dir, "finish"),
	}
}

// start runs the helper under run and returns once it holds the lock and the
// helper is up. Cleanup lets the helper finish and waits for run to return.
func (e *runEnv) start(mode string, grace time.Duration) {
	e.t.Helper()
	e.t.Setenv(helperEnv, mode)
	e.t.Setenv(helperReadyEnv, e.ready)
	e.t.Setenv(helperDoneEnv, e.finish)

	r := runner{every: 5 * time.Millisecond, grace: grace, stderr: e.out}
	req := Options{Owner: runOwner, TTL: runTTL, Argv: []string{os.Args[0]}}

	go func() { e.done <- r.run(e.st, req) }()

	e.t.Cleanup(func() {
		e.finishHelper()

		select {
		case <-e.done:
		case <-time.After(patience):
			e.t.Error("run did not return after the command was told to finish")
		}
	})

	e.eventually("the helper to start", func() bool {
		_, err := os.Stat(e.ready)
		return err == nil
	})
}

func (e *runEnv) finishHelper() {
	if err := os.WriteFile(e.finish, nil, 0o600); err != nil {
		e.t.Error(err)
	}
}

func (e *runEnv) eventually(what string, cond func() bool) {
	e.t.Helper()

	for deadline := time.Now().Add(patience); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s; run's stderr:\n%s", what, e.out.String())
		}
	}
}

// exitCode waits for run to return, failing if it doesn't within patience.
func (e *runEnv) exitCode(why string) int {
	e.t.Helper()

	select {
	case code := <-e.done:
		e.done <- code // for Cleanup

		return code
	case <-time.After(patience):
		e.t.Fatalf("run kept the command running %s; stderr:\n%s", why, e.out.String())
	}

	return 0
}

func (e *runEnv) stillRunning(why string) {
	e.t.Helper()

	select {
	case code := <-e.done:
		e.done <- code

		e.t.Fatalf("run returned %d %s, want the command still running; stderr:\n%s",
			code, why, e.out.String())
	default:
	}
}

func (e *runEnv) deletes() int {
	r := e.s3.fake.Requests()
	return r["DELETE"] + r["DELETE-conditional"]
}

// other is a second client, on its own clock, that wants the same lock.
func (e *runEnv) other() (lock.Store, *clocktest.Clock) {
	clk := clocktest.New()
	return lock.NewStore(e.client, "test", runKey, "us-east-1").WithClock(clk.Now), clk
}

func (e *runEnv) wantOutput(subs ...string) {
	e.t.Helper()

	for _, s := range subs {
		if !strings.Contains(e.out.String(), s) {
			e.t.Errorf("stderr lacks %q; got:\n%s", s, e.out.String())
		}
	}
}

func TestRunStopsTheCommandWhenTheLockIsTakenOver(t *testing.T) {
	e := newRunEnv(t)
	e.start("wait", killGrace)

	// Another client whose clock says our lease has run out takes the lock over.
	other, clk := e.other()
	clk.Advance(runTTL + time.Second)

	prev, err := other.TryAcquire(t.Context(),
		lock.Lock{Owner: "other", AcquiredAt: clk.Now(), TTLSeconds: int(runTTL.Seconds())})
	if err != nil || prev == nil || prev.Owner != runOwner {
		t.Fatalf("takeover: prev %v, err %v; want to take it over from %s", prev, err, runOwner)
	}

	deletes := e.deletes()

	if code := e.exitCode("after the lock was taken over"); code != ExitLostLock {
		t.Fatalf("run = %d, want %d", code, ExitLostLock)
	}

	e.wantOutput("dibs: lost the lock on " + runKey + " (taken over by other); stopping ")

	cur, _, err := other.Get(t.Context())
	if err != nil || cur.Owner != "other" {
		t.Fatalf("after run: lock %v, err %v; want other's lock left alone", cur, err)
	}

	if d := e.deletes(); d != deletes {
		t.Fatalf("run sent %d DELETEs after losing the lock, want none", d-deletes)
	}
}

func TestRunStopsTheCommandWhenTheLockIsDeleted(t *testing.T) {
	e := newRunEnv(t)
	e.start("wait", killGrace)

	other, _ := e.other()
	if _, err := other.Release(t.Context(), "other", true); err != nil {
		t.Fatal(err)
	}

	deletes := e.deletes()

	if code := e.exitCode("after the lock was deleted"); code != ExitLostLock {
		t.Fatalf("run = %d, want %d", code, ExitLostLock)
	}

	e.wantOutput("dibs: lost the lock on " + runKey + " (deleted); stopping ")

	if d := e.deletes(); d != deletes {
		t.Fatalf("run sent %d DELETEs after losing the lock, want none", d-deletes)
	}
}

func TestRunStopsTheCommandWhenRenewalsFailForAWholeLease(t *testing.T) {
	e := newRunEnv(t)
	e.start("wait", killGrace)

	e.s3.failing.Store(true)
	e.eventually("3 failed renewals", func() bool { return e.s3.failed.Load() >= 3 })
	e.stillRunning("after a few failed renewals within the lease")

	e.clock.Advance(runTTL)

	if code := e.exitCode("after its lease expired"); code != ExitLostLock {
		t.Fatalf("run = %d, want %d", code, ExitLostLock)
	}

	e.wantOutput("dibs: lost the lock on " + runKey + " (expired); stopping ")

	if d := e.deletes(); d != 0 {
		t.Fatalf("run sent %d DELETEs after losing the lock, want none", d)
	}
}

func TestRunRidesOutTransientRenewalFailures(t *testing.T) {
	e := newRunEnv(t)
	e.start("wait", killGrace)

	// Fail for most of a lease, then let one renewal through: the lease now
	// counts from that renewal, so failing for most of another lease is fine too.
	for range 2 {
		e.s3.failing.Store(true)
		e.clock.Advance(runTTL - time.Second)

		failed := e.s3.failed.Load()
		e.eventually(
			"3 more failed renewals",
			func() bool { return e.s3.failed.Load() >= failed+3 },
		)
		e.stillRunning("after renewals failed within the lease")

		renewed := e.s3.renewed.Load()
		e.s3.failing.Store(false)
		e.eventually("a renewal", func() bool { return e.s3.renewed.Load() > renewed })
	}

	e.finishHelper()

	if code := e.exitCode("after it finished"); code != helperCode {
		t.Fatalf("run = %d, want the command's own %d; stderr:\n%s", code, helperCode, e.out)
	}

	if _, _, err := e.st.Get(t.Context()); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("after run: Get = %v, want ErrNotHeld (released)", err)
	}

	e.wantOutput("released " + runKey)
}

func TestRunKillsACommandThatIgnoresSIGTERM(t *testing.T) {
	const grace = 50 * time.Millisecond

	e := newRunEnv(t)
	e.start("ignore-term", grace)

	other, _ := e.other()
	if _, err := other.Release(t.Context(), "other", true); err != nil {
		t.Fatal(err)
	}

	if code := e.exitCode("after the lock was deleted"); code != ExitLostLock {
		t.Fatalf("run = %d, want %d", code, ExitLostLock)
	}

	e.wantOutput("(deleted); stopping ", "still running after "+grace.String()+"; killing it")
}
