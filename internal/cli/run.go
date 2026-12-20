package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// Run takes the lock, runs the command with your terminal attached, keeps the
// lease renewed, then releases. It exits with the command's exit code.
//
// With --slots, the command gets DIBS_SLOT=N in its
// environment, the 0-based slot it holds, so a pool of N things (boards, GPUs,
// ports) can be handed out one each.
//
// With --slots, st becomes whichever slot was won.
func Run(st lock.Store, req Options) int {
	base := st

	st, code := acquire(st, req, os.Stderr)
	if code != 0 {
		return code
	}

	cmd := exec.CommandContext(context.Background(), req.Argv[0], req.Argv[1:]...) //nolint:gosec // running the user's command is the point
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	if n, ok := slotOf(base, st, req); ok { // tell the command which slot it won
		cmd.Env = append(os.Environ(), "DIBS_SLOT="+strconv.Itoa(n))
	}

	sig := make(chan os.Signal, 2) // forward Ctrl+C / SIGTERM so we still get to release

	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	err := cmd.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dibs:", err)

		code = 127
	} else {
		stop := make(chan struct{})
		go renewLoop(st, req, stop)

		done := make(chan error, 1)

		go func() { done <- cmd.Wait() }()

		var err error

	wait:
		for {
			select {
			case s := <-sig:
				_ = cmd.Process.Signal(s)
			case err = <-done:
				break wait
			}
		}

		close(stop)

		code = exitCode(err)
	}

	ctx, cancel := ctx30()
	defer cancel()

	if _, err := st.Release(ctx, req.Owner, false); err != nil {
		fmt.Fprintln(os.Stderr, "dibs: lock NOT released:", err)

		if code == 0 {
			code = 1
		}
	} else {
		fmt.Fprintf(os.Stderr, "released %s\n", st.Key())
	}

	return code
}

func renewLoop(st lock.Store, req Options, stop <-chan struct{}) {
	t := time.NewTicker(req.TTL / 3)
	defer t.Stop()

	for {
		select {
		case <-stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if _, err := st.Renew(ctx, req.Owner, req.TTL, false); err != nil {
				fmt.Fprintln(os.Stderr, "dibs: lease renewal failed:", err)
			}

			cancel()
		}
	}
}

// slotOf reports which slot of the semaphore at base got is, if req is one.
func slotOf(base, got lock.Store, req Options) (int, bool) {
	if req.Slots == 0 {
		return 0, false
	}

	n, err := strconv.Atoi(strings.TrimPrefix(got.Key(), base.Key()+"/slot-"))

	return n, err == nil
}
