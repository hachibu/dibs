package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hachibu/dibs/internal/lock"
)

// Run takes the lock, runs the command with your terminal attached, keeps the
// lease renewed, then releases. It exits with the command's exit code.
//
// With --slots (but not --rate), the command gets DIBS_SLOT=N in its
// environment, the 0-based slot it holds, so a pool of N things (boards, GPUs,
// ports) can be handed out one each.
//
// With --slots, st becomes whichever slot was won. With --rate the permit is
// neither renewed nor released: it simply expires at the end of its window.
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

	var tail *tailBuf
	if req.Share { // tee output so `dibs watch` can show it (the command sees a pipe, not a TTY)
		tail = newTailBuf("$ "+strings.Join(req.Argv, " "), 16<<10)
		cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, tail), io.MultiWriter(os.Stderr, tail)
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

		if tail != nil {
			go shareLoop(st, tail, stop)
		}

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

		if tail != nil {
			publish(st, tail, true)
		}

		code = exitCode(err)
	}

	if req.Rate {
		return code // the permit stays until its window ends; that's what limits the rate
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
	if req.Rate {
		return // a rate permit must run out on schedule, never be extended
	}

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

// tailBuf keeps the command line plus the most recent output, capped in size.
type tailBuf struct {
	mu      sync.Mutex
	head    string
	buf     []byte
	max     int
	changed bool
}

func newTailBuf(head string, limit int) *tailBuf {
	return &tailBuf{head: head, max: limit, changed: true}
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}

	t.changed = true

	return len(p), nil
}

// snapshot returns the text to publish, and whether it differs from the last one.
func (t *tailBuf) snapshot(force bool) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	ch := t.changed || force
	t.changed = false

	return t.head + "\n" + string(t.buf), ch
}

func publish(st lock.Store, t *tailBuf, force bool) {
	text, ch := t.snapshot(force)
	if !ch {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_ = st.PutOutput(ctx, text) // best effort: sharing must never break the command
}

func shareLoop(st lock.Store, t *tailBuf, stop <-chan struct{}) {
	publish(st, t, true) // show the command right away

	tk := time.NewTicker(time.Second)
	defer tk.Stop()

	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			publish(st, t, false)
		}
	}
}

// slotOf reports which slot of the semaphore at base got is, if req is one.
func slotOf(base, got lock.Store, req Options) (int, bool) {
	if req.Slots == 0 || req.Rate {
		return 0, false
	}

	n, err := strconv.Atoi(strings.TrimPrefix(got.Key(), base.Key()+"/slot-"))

	return n, err == nil
}
