// Package dibs gives Go programs global locks, semaphores and rate limits
// that work across processes and machines, with nothing to run but an S3
// bucket.
//
// Each lock is a small object in S3. S3's conditional writes (If-None-Match
// to create, If-Match to replace or delete) make sure exactly one caller wins
// each race. Leases expire, so a crashed holder can't block everyone forever,
// and the SDK renews them in the background while you hold them.
//
//	c, err := dibs.NewFromEnv(ctx) // AWS credentials as usual, bucket from DIBS_BUCKET
//
//	// One at a time, anywhere:
//	err = c.Mutex("locks/migrate").Do(ctx, func(ctx context.Context) error {
//		return migrate(ctx)
//	})
//
//	// Up to 4 at a time:
//	err = c.Semaphore("locks/gpu", 4).Do(ctx, train)
//
//	// At most 10 calls per second, shared by every process:
//	lim := c.RateLimiter("rate/partner-api", 10, time.Second)
//	if err := lim.Wait(ctx); err != nil { ... }
//
// Locks taken through the SDK and through the dibs command line are the same
// objects, so `dibs list` and `dibs watch` show both.
package dibs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	dibsconfig "github.com/hachibu/dibs/internal/config"
	"github.com/hachibu/dibs/internal/lock"
)

var (
	// ErrHeld is matched (with errors.Is) by a *HeldError: someone else holds
	// the lock, or every slot.
	ErrHeld = errors.New("dibs: held by someone else")
	// ErrLeaseLost means a lease expired or was taken over before it was
	// released, so whatever it protected may have run alongside someone else.
	ErrLeaseLost = errors.New("dibs: lease lost")
	// ErrNoBucket means NewFromEnv found no bucket to use.
	ErrNoBucket = errors.New("dibs: no bucket: set DIBS_BUCKET or run `dibs init`")
)

// Holder describes who holds a lock or a slot.
type Holder struct {
	Owner      string
	AcquiredAt time.Time     // when it was taken or last renewed
	TTL        time.Duration // zero: the lease never expires
}

// Expires is when the lease runs out (zero if it never does).
func (h Holder) Expires() time.Time {
	if h.TTL == 0 {
		return time.Time{}
	}

	return h.AcquiredAt.Add(h.TTL)
}

func holderOf(l lock.Lock) Holder {
	return Holder{Owner: l.Owner, AcquiredAt: l.AcquiredAt, TTL: l.TTL()}
}

// HeldError is returned by the Try methods when they can't get in.
type HeldError struct {
	Key     string
	Holders []Holder
	// RetryAfter is when the first lease is due to expire, or zero if every
	// holder must release it.
	RetryAfter time.Duration
}

func (e *HeldError) Error() string {
	if len(e.Holders) == 1 {
		return fmt.Sprintf("dibs: %s is held by %s", e.Key, e.Holders[0].Owner)
	}

	return fmt.Sprintf("dibs: all %d slots of %s are held", len(e.Holders), e.Key)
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

// WithPollInterval caps how long a waiter sleeps between tries (default 2s).
// Waiters wake earlier when a lease is due to expire sooner.
func WithPollInterval(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.poll = d
		}
	}
}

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

// NewFromEnv loads AWS settings the usual way (environment, ~/.aws, SSO,
// instance roles) and uses the bucket in DIBS_BUCKET, else the one saved by
// `dibs init`.
func NewFromEnv(ctx context.Context, opts ...Option) (*Client, error) {
	bucket := dibsconfig.DefaultBucket()
	if bucket == "" {
		return nil, ErrNoBucket
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}

	if sb, sr := dibsconfig.Saved(); bucket == sb && sr != "" {
		cfg.Region = sr
	}

	return New(s3.NewFromConfig(cfg), bucket, opts...), nil
}

// Bucket is the bucket this client uses.
func (c *Client) Bucket() string { return c.st.Bucket() }

// leaseOwner makes a unique owner string for one lease.
func (c *Client) leaseOwner() string {
	var b [3]byte

	_, _ = rand.Read(b[:])

	return c.owner + " #" + hex.EncodeToString(b[:])
}

// LockOption configures a Mutex or Semaphore.
type LockOption func(*lockOpts)

type lockOpts struct{ ttl time.Duration }

// DefaultTTL is the lease length unless WithTTL says otherwise.
const DefaultTTL = 30 * time.Second

// WithTTL sets the lease length (whole seconds, at least 1s). While you hold
// the lock it's renewed every TTL/3; if your process dies, others can take it
// over once the lease runs out. Zero means the lease never expires, which
// risks a lock that stays held forever if the holder crashes.
func WithTTL(d time.Duration) LockOption { return func(o *lockOpts) { o.ttl = d } }

func newLockOpts(opts []LockOption) lockOpts {
	o := lockOpts{ttl: DefaultTTL}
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
