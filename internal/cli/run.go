package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// ExitLostLock is run's exit code when it stops COMMAND because it lost the lock
// (EX_TEMPFAIL from sysexits.h: trying again later may work).
const ExitLostLock = 75

// killGrace is how long run waits after SIGTERM before it kills COMMAND.
const killGrace = 10 * time.Second

// renewTimeout bounds one renewal attempt.
const renewTimeout = 10 * time.Second

// runner is Run with its timings and output injectable, so tests need not sleep.
// Its clock is the Store's.
type runner struct {
	every  time.Duration // renewal interval; 0 means a third of the lease
	grace  time.Duration // SIGTERM to SIGKILL
	stderr io.Writer
	asleep *atomic.Bool
}

// Run takes the lock, runs the command with your terminal attached, keeps the
// lease renewed, then releases. It exits with the command's exit code. If the
// lock is lost while the command runs (taken over, deleted, or no renewal
// succeeded for a whole lease), it stops the command and returns ExitLostLock
// without releasing.
func Run(st lock.Store, req Options) int {
	return runner{grace: killGrace, stderr: os.Stderr}.run(st, req)
}

func (r runner) run(st lock.Store, req Options) int {
	st, held, code := acquire(st, req, r.stderr)
	if code != 0 {
		return code
	}

	//nolint:gosec // running the user's command is the point
	cmd := exec.CommandContext(context.Background(), req.Argv[0], req.Argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	sig := make(chan os.Signal, 2) // forward Ctrl+C / SIGTERM so we still get to release

	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintln(r.stderr, "dibs:", err)

		return r.release(st, req, 127)
	}

	ctx, stopRenewing := context.WithCancel(context.Background())
	lost := make(chan string, 1)
	renewed := make(chan struct{})

	go func() {
		defer close(renewed)

		r.renewLoop(ctx, st, req, held, lost)
	}()

	code, why := r.wait(cmd, sig, lost, req.Argv[0], st.Key())

	stopRenewing()
	<-renewed

	if why != "" {
		return ExitLostLock // not ours any more, so nothing to release
	}

	return r.release(st, req, code)
}

// wait forwards signals to cmd until it exits. If the lock is lost first, it
// stops cmd and returns why the lock was lost.
func (r runner) wait(
	cmd *exec.Cmd,
	sig <-chan os.Signal,
	lost <-chan string,
	name, key string,
) (int, string) {
	done := make(chan error, 1)

	go func() { done <- cmd.Wait() }()

	var (
		why  string
		kill <-chan time.Time
	)

	for {
		select {
		case s := <-sig:
			_ = cmd.Process.Signal(s)
		case why = <-lost:
			_, _ = fmt.Fprintf(
				r.stderr,
				"dibs: lost the lock on %s (%s); stopping %s\n",
				key,
				why,
				name,
			)

			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				_ = cmd.Process.Kill() // no SIGTERM on Windows
			}

			kill = time.After(r.grace)
		case <-kill:
			_, _ = fmt.Fprintf(
				r.stderr,
				"dibs: %s still running after %s; killing it\n",
				name,
				r.grace,
			)

			_ = cmd.Process.Kill()
		case err := <-done:
			return exitCode(err), why
		}
	}
}

func (r runner) release(st lock.Store, req Options, code int) int {
	ctx, cancel := ctx30()
	defer cancel()

	if _, err := st.Release(ctx, req.Owner, false); err != nil {
		_, _ = fmt.Fprintln(r.stderr, "dibs: lock NOT released:", err)

		if code == 0 {
			code = 1
		}
	} else {
		_, _ = fmt.Fprintf(r.stderr, "released %s\n", st.Key())
	}

	return code
}

// renewLoop renews the lease until ctx is done, every interval (a third of the
// lease by default) on the Store's clock. A failed renewal is retried an
// interval later. It sends why on lost and returns if the lock is gone, if
// someone else holds it, or at the deadline other clients go by: the
// acquired_at last written, plus the TTL. It wakes at that deadline even
// between renewals or while one is still waiting for S3.
func (r runner) renewLoop(
	ctx context.Context,
	st lock.Store,
	req Options,
	held lock.Lock,
	lost chan<- string,
) {
	every := r.every
	if every <= 0 {
		every = held.TTL() / 3
	}

	if held.TTL() <= 0 || every <= 0 { // no lease to renew
		<-ctx.Done()
		return
	}

	deadline := held.AcquiredAt.Add(held.TTL())
	next := held.AcquiredAt.Add(every)

	for {
		if !r.sleepUntil(ctx, st, earlier(next, deadline)) {
			return
		}

		if !st.Now().Before(deadline) {
			lost <- "expired" // no renewal got through in time
			return
		}

		n, err := r.renew(ctx, st, req, deadline, lost)

		var he *lock.HeldError

		switch {
		case err == nil:
			deadline = n.AcquiredAt.Add(n.TTL())
			next = n.AcquiredAt.Add(every)
		case ctx.Err() != nil:
			return
		case errors.As(err, &he):
			lost <- "taken over by " + he.Holder.Owner
			return
		case errors.Is(err, lock.ErrNotHeld):
			lost <- "deleted"
			return
		case errors.Is(err, errExpired): // renew has already said so
			return
		case !st.Now().Before(deadline):
			lost <- "expired"
			return
		default:
			_, _ = fmt.Fprintln(r.stderr, "dibs: lease renewal failed:", err)

			next = st.Now().Add(every) // try again, unless the deadline comes first
		}
	}
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}

	return a
}

// sleepUntil waits until t on the Store's clock. It returns false if ctx is
// done first.
func (r runner) sleepUntil(ctx context.Context, st lock.Store, t time.Time) bool {
	c, stop := st.After(t.Sub(st.Now()))
	defer stop()

	if r.asleep != nil {
		r.asleep.Store(true)
		defer r.asleep.Store(false)
	}

	select {
	case <-ctx.Done():
		return false
	case <-c:
		return true
	}
}

var errExpired = errors.New("lease ran out while renewing")

// renew renews the lock once. If the deadline passes on the Store's clock
// first, it sends "expired" on lost right then, even though the request hasn't
// returned, and gives up with errExpired.
func (r runner) renew(
	ctx context.Context,
	st lock.Store,
	req Options,
	deadline time.Time,
	lost chan<- string,
) (*lock.Lock, error) {
	ctx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()

	type result struct {
		n   *lock.Lock
		err error
	}

	done := make(chan result, 1)

	go func() {
		n, err := st.Renew(ctx, req.Owner, req.TTL, false)
		done <- result{n, err}
	}()

	expired, stop := st.After(deadline.Sub(st.Now()))
	defer stop()

	select {
	case res := <-done:
		return res.n, res.err
	case <-expired:
		lost <- "expired"
	}

	cancel()
	<-done

	return nil, errExpired
}
