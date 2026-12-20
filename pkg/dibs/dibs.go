// Package dibs gives Go programs global locks and semaphores
// that work across processes and machines, with nothing to run but an S3
// bucket.
//
// Each lock is a small object in S3. S3's conditional writes (If-None-Match
// to create, If-Match to replace or delete) make sure exactly one caller wins
// each race. Leases expire, so a crashed holder can't block everyone forever,
// and the SDK renews them in the background while you hold them.
//
//	cfg, err := config.LoadDefaultConfig(ctx) // AWS credentials as usual
//	c := dibs.New(s3.NewFromConfig(cfg), "my-bucket")
//
//	// One at a time, anywhere:
//	err = c.Mutex("locks/migrate").Do(ctx, func(ctx context.Context) error {
//		return migrate(ctx)
//	})
//
//	// Up to 4 at a time:
//	err = c.Semaphore("locks/gpu", 4).Do(ctx, train)
//
// Locks taken through the SDK and through the dibs command line are the same
// objects, so `dibs list` and `dibs watch` show both.
package dibs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
)

var (
	// ErrHeld is matched (with errors.Is) by a *HeldError: someone else holds
	// the lock, or every slot.
	ErrHeld = errors.New("dibs: held by someone else")
	// ErrLeaseLost means a lease expired or was taken over before it was
	// released, so whatever it protected may have run alongside someone else.
	ErrLeaseLost = errors.New("dibs: lease lost")
)

// HeldError is returned by the Try methods when they can't get in.
type HeldError struct {
	Key    string
	Owners []string // who holds it: one name for a mutex, one per slot for a full semaphore
	// RetryAfter is when the first lease is due to expire, or zero if every
	// holder must release it.
	RetryAfter time.Duration
}

func (e *HeldError) Error() string {
	if len(e.Owners) == 1 {
		return fmt.Sprintf("dibs: %s is held by %s", e.Key, e.Owners[0])
	}

	return fmt.Sprintf("dibs: all %d slots of %s are held", len(e.Owners), e.Key)
}

// Is makes errors.Is(err, ErrHeld) true.
func (e *HeldError) Is(target error) bool { return target == ErrHeld }

// Client talks to one bucket.
type Client struct {
	st    lock.Store
	owner string
	poll  time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithOwner names this caller in the locks it takes; `dibs list` shows it.
// The default is host (pid N). A short random tag is added to each lease so
// two leases from one process are never confused.
func WithOwner(owner string) Option { return func(c *Client) { c.owner = owner } }

// New uses your S3 client and bucket.
func New(client *s3.Client, bucket string, opts ...Option) *Client {
	host, _ := os.Hostname()

	c := &Client{
		st:    lock.NewStore(client, bucket, "", client.Options().Region),
		owner: fmt.Sprintf("%s (pid %d)", host, os.Getpid()),
		poll:  2 * time.Second,
	}

	for _, o := range opts {
		o(c)
	}

	return c
}

// leaseOwner makes a unique owner string for one lease.
func (c *Client) leaseOwner() string {
	var b [3]byte

	_, _ = rand.Read(b[:])

	return c.owner + " #" + hex.EncodeToString(b[:])
}

// LockOption configures a Mutex or Semaphore.
type LockOption func(*lockOpts)

type lockOpts struct{ ttl time.Duration }

// defaultTTL is the lease length unless WithTTL says otherwise.
const defaultTTL = 30 * time.Second

// WithTTL sets the lease length (whole seconds, at least 1s). While you hold
// the lock it's renewed every TTL/3; if your process dies, others can take it
// over once the lease runs out. Zero means the lease never expires, which
// risks a lock that stays held forever if the holder crashes.
func WithTTL(d time.Duration) LockOption { return func(o *lockOpts) { o.ttl = d } }

func newLockOpts(opts []LockOption) lockOpts {
	o := lockOpts{ttl: defaultTTL}
	for _, f := range opts {
		f(&o)
	}

	o.ttl = ceilSecond(o.ttl)

	return o
}

// ceilSecond rounds up to whole seconds, since leases are stored in seconds.
func ceilSecond(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}

	return (d + time.Second - 1).Truncate(time.Second)
}
