// Package cli implements the minimal, scriptable commands: plain text, no TUI.
package cli

// Minimal, scriptable commands: plain text, no TUI. The pretty stuff lives in `watch`.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hachibu/dibs/internal/config"
	"github.com/hachibu/dibs/internal/lock"
)

func ctx30() (context.Context, context.CancelFunc) { //nolint:gosec // the caller owns the cancel func
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func errf(format string, a ...any) int {
	_, _ = fmt.Fprintf(os.Stderr, "dibs: "+format+"\n", a...)
	return 1
}

func exitCode(err error) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	}

	return 1
}

// Acquire tries once, or keeps retrying with --wait. Messages go to out.
func Acquire(st lock.Store, req Options, out io.Writer) int {
	start, announced := time.Now(), false

	for {
		ctx, cancel := ctx30()
		l := lock.Lock{Owner: req.Owner, AcquiredAt: time.Now().UTC(), TTLSeconds: int(req.TTL.Seconds())}
		prev, err := st.TryAcquire(ctx, l)

		cancel()

		var he *lock.HeldError
		switch {
		case err == nil:
			msg := fmt.Sprintf("acquired %s as %s", st.Key(), req.Owner)
			if req.TTL > 0 {
				msg += fmt.Sprintf(" (lease %s)", lock.Dur(req.TTL))
			}

			if prev != nil {
				msg += ", took over expired lock from " + prev.Owner
			}

			_, _ = fmt.Fprintln(out, msg)

			return 0
		case errors.Is(err, lock.ErrRace):
			continue
		case errors.As(err, &he):
			if !req.Wait {
				return errf("%s is held by %s", st.Key(), lock.Describe(he.Holder))
			}

			if req.Timeout > 0 && time.Since(start) > req.Timeout {
				return errf("timed out after %s waiting for %s", lock.Dur(time.Since(start)), st.Key())
			}

			if !announced {
				fmt.Fprintf(os.Stderr, "dibs: waiting for %s, held by %s\n", st.Key(), lock.Describe(he.Holder))

				announced = true
			}

			time.Sleep(req.Poll)
		default:
			return errf("%v", err)
		}
	}
}

// Release drops the lock if you own it (or with --force, whoever does).
func Release(st lock.Store, req Options) int {
	ctx, cancel := ctx30()
	defer cancel()

	l, err := st.Release(ctx, req.Owner, req.Force)

	var he *lock.HeldError
	switch {
	case err == nil:
		fmt.Printf("released %s (was held by %s for %s)\n", st.Key(), l.Owner, lock.Dur(l.Age()))
		return 0
	case errors.Is(err, lock.ErrNotHeld):
		return errf("%s is not held", st.Key())
	case errors.As(err, &he):
		return errf("%s is held by %s, not you (use --force)", st.Key(), he.Holder.Owner)
	}

	return errf("%v", err)
}

// Renew restarts the lease on a lock.
func Renew(st lock.Store, req Options) int {
	ctx, cancel := ctx30()
	defer cancel()

	l, err := st.Renew(ctx, req.Owner, req.TTL, req.Force)

	var he *lock.HeldError
	switch {
	case err == nil:
		fmt.Printf("renewed %s (lease %s)\n", st.Key(), lock.Dur(l.TTL()))
		return 0
	case errors.Is(err, lock.ErrNotHeld):
		return errf("%s is not held", st.Key())
	case errors.As(err, &he):
		return errf("%s is held by %s, not you (use --force)", st.Key(), he.Holder.Owner)
	}

	return errf("%v", err)
}

// Status exits 0 when the lock is free and 1 when it is held.
func Status(st lock.Store) int {
	ctx, cancel := ctx30()
	defer cancel()

	l, _, err := st.Get(ctx)
	switch {
	case errors.Is(err, lock.ErrNotHeld):
		fmt.Printf("%s is free\n", st.Key())
		return 0
	case err != nil:
		return errf("%v", err)
	}

	fmt.Printf("%s is held by %s\n", st.Key(), lock.Describe(*l))

	return 1
}

// List prints every lock under prefix.
func List(st lock.Store, prefix string) int {
	ctx, cancel := ctx30()
	defer cancel()

	es, err := st.List(ctx, prefix)
	if err != nil {
		return errf("%v", err)
	}

	if len(es) == 0 {
		fmt.Printf("no locks under s3://%s/%s\n", st.Bucket(), prefix)
		return 0
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tOWNER\tAGE\tLEASE")

	for _, e := range es {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Key, e.Lock.Owner, lock.Dur(e.Lock.Age()), lock.LeaseText(e.Lock))
	}

	_ = tw.Flush()

	return 0
}

// Init creates the bucket (if needed) and saves it as the default.
func Init(st lock.Store) int {
	ctx, cancel := ctx30()
	defer cancel()

	switch err := st.CreateBucket(ctx); {
	case err == nil:
		fmt.Printf("created bucket %s (%s)\n", st.Bucket(), st.Region())
	case lock.IsCode(err, "BucketAlreadyOwnedByYou"):
		fmt.Printf("bucket %s already exists\n", st.Bucket())
	case lock.IsCode(err, "BucketAlreadyExists"):
		return errf("bucket name %q is taken (names are global); pick another with -b", st.Bucket())
	default:
		return errf("%v", err)
	}

	err := config.Save(st.Bucket(), st.Region())
	if err != nil {
		fmt.Fprintln(os.Stderr, "dibs: couldn't save default bucket:", err)
	}

	return 0
}

// Clean deletes buckets named prefix*, after asking unless yes is set.
func Clean(st lock.Store, prefix string, force, yes bool) int {
	ctx, cancel := ctx30()
	items, err := st.ListBuckets(ctx, prefix)

	cancel()

	if err != nil {
		return errf("%v", err)
	}

	if len(items) == 0 {
		fmt.Printf("no buckets named %s* in %s\n", prefix, st.Region())
		return 0
	}

	for _, b := range items {
		fmt.Printf("  %s  (%s)\n", b.Name, contents(b))
	}

	if !yes {
		fmt.Printf("delete %d bucket(s)? [y/N] ", len(items))

		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Println("cancelled, nothing deleted")
			return 1
		}
	}

	code := 0

	for _, b := range items {
		if b.Objects > 0 && !force {
			fmt.Printf("skipped %s (not empty, use --force)\n", b.Name)

			code = 1

			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		if b.Objects > 0 {
			err = st.EmptyBucket(ctx, b.Name)
		}

		if err == nil {
			err = st.DeleteBucket(ctx, b.Name)
		}

		cancel()

		if err != nil {
			fmt.Printf("failed %s: %v\n", b.Name, err)

			code = 1

			continue
		}

		fmt.Printf("deleted %s\n", b.Name)

		if b.Name == config.DefaultBucket() && os.Getenv("DIBS_BUCKET") == "" {
			_ = os.Remove(config.Path()) // the saved default no longer exists
		}
	}

	return code
}

func contents(b lock.BucketInfo) string {
	switch {
	case b.Objects == 0:
		return "empty"
	case b.More:
		return fmt.Sprintf("%d+ objects", b.Objects)
	}

	return fmt.Sprintf("%d objects", b.Objects)
}
