package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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

// renewLoop renews the lease until ctx is done. A failed renewal is retried on
// the next tick, unless the lock is gone, someone else holds it, or no renewal
// has succeeded for a whole lease (by the Store's clock, from the acquired_at
// last written): then it sends why on lost and returns.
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

	if every <= 0 { // no lease to renew
		<-ctx.Done()
		return
	}

	t := time.NewTicker(every)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		rctx, cancel := context.WithTimeout(ctx, renewTimeout)
		n, err := st.Renew(rctx, req.Owner, req.TTL, false)

		cancel()

		var he *lock.HeldError

		switch {
		case err == nil && n != nil:
			held = *n
		case ctx.Err() != nil:
			return
		case errors.As(err, &he):
			lost <- "taken over by " + he.Holder.Owner
			return
		case errors.Is(err, lock.ErrNotHeld):
			lost <- "deleted"
			return
		case !st.Now().Before(held.AcquiredAt.Add(held.TTL())):
			lost <- "expired"
			return
		default:
			_, _ = fmt.Fprintln(r.stderr, "dibs: lease renewal failed:", err)
		}
	}
}
