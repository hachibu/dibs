// Package lock implements a mutex on S3 using conditional writes.
package lock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
)

// Lock is the JSON document stored in the S3 object.
type Lock struct {
	Owner      string    `json:"owner"`
	AcquiredAt time.Time `json:"acquired_at"`
	TTLSeconds int       `json:"ttl_seconds,omitempty"`
}

// TTL is the lease length (zero means the lock never expires).
func (l Lock) TTL() time.Duration { return time.Duration(l.TTLSeconds) * time.Second }

// Age is how long ago the lock was taken or last renewed.
func (l Lock) Age() time.Duration { return l.AgeAt(time.Now()) }

// AgeAt is Age as of now.
func (l Lock) AgeAt(now time.Time) time.Duration { return now.Sub(l.AcquiredAt) }

// Expired reports whether the lease has run out.
func (l Lock) Expired() bool { return l.ExpiredAt(time.Now()) }

// ExpiredAt is Expired as of now.
func (l Lock) ExpiredAt(now time.Time) bool { return l.TTLSeconds > 0 && l.AgeAt(now) > l.TTL() }

// Remaining is the time left on the lease (negative once expired).
func (l Lock) Remaining() time.Duration { return l.RemainingAt(time.Now()) }

// RemainingAt is Remaining as of now.
func (l Lock) RemainingAt(now time.Time) time.Duration { return l.TTL() - l.AgeAt(now) }

var (
	// ErrNotHeld means there is no lock at the key.
	ErrNotHeld = errors.New("lock is not held")
	// ErrRace means the lock changed while acquiring; retry immediately.
	ErrRace = errors.New("lock changed while acquiring")
	// ErrNoLease means renew was asked for a lock that has no TTL and none was given.
	ErrNoLease = errors.New("lock has no lease; pass --ttl to set one")
	// ErrRenewRace means the lock changed between reading and renewing it.
	ErrRenewRace = errors.New("lock changed while renewing, try again")
	// ErrReleaseRace means the lock kept changing between reading and deleting it.
	ErrReleaseRace = errors.New("lock changed while releasing, try again")
)

// HeldError means someone else currently holds a live lock.
type HeldError struct{ Holder Lock }

func (e *HeldError) Error() string { return "lock held by " + e.Holder.Owner }

// Store is one lock key in one bucket.
type Store struct {
	c                   *s3.Client
	bucket, key, region string
	now                 func() time.Time                                    // nil means time.Now
	after               func(time.Duration) (<-chan time.Time, func() bool) // nil: time.NewTimer
}

// NewStore points a Store at one lock key in a bucket.
func NewStore(c *s3.Client, bucket, key, region string) Store {
	return Store{c: c, bucket: bucket, key: key, region: region}
}

// WithClock returns a Store that reads the time from now instead of time.Now.
// It decides when leases expire, so tests can advance a fake clock instead of
// sleeping.
func (s Store) WithClock(now func() time.Time) Store { s.now = now; return s }

// Now is the Store's current time (time.Now unless WithClock was used).
func (s Store) Now() time.Time {
	if s.now != nil {
		return s.now()
	}

	return time.Now()
}

// WithTimers returns a Store whose After uses after instead of time.NewTimer,
// so tests can fire the timers of a fake clock (pass it with WithClock too).
func (s Store) WithTimers(after func(time.Duration) (<-chan time.Time, func() bool)) Store {
	s.after = after
	return s
}

// After returns a channel that receives once d has passed on the Store's
// clock, and a function that stops the timer (see time.Timer.Stop).
func (s Store) After(d time.Duration) (<-chan time.Time, func() bool) {
	if s.after != nil {
		return s.after(d)
	}

	t := time.NewTimer(d)

	return t.C, t.Stop
}

// Bucket is the S3 bucket holding the locks.
func (s Store) Bucket() string { return s.bucket }

// Key is the lock's object key.
func (s Store) Key() string { return s.key }

// Region is the bucket's region.
func (s Store) Region() string { return s.region }

// Get returns the current lock and its ETag, or ErrNotHeld.
func (s Store) Get(ctx context.Context) (*Lock, string, error) {
	return s.get(ctx, false)
}

// TryAcquire makes one attempt. On success it returns nil, or the expired lock
// that was taken over. It returns *HeldError if a live lock exists.
//
// A conditional PUT can land and still fail: if its reply is lost, the SDK's
// retryer sends it again, and the retry gets PreconditionFailed because the
// object is now l itself. So a PUT that was retried and failed is a win when
// the object there is exactly l (see sameLock).
func (s Store) TryAcquire(ctx context.Context, l Lock) (*Lock, error) {
	retried, err := s.tryPut(ctx, l, aws.String("*"), nil) // create-only
	if err == nil {
		return nil, nil //nolint:nilnil // nil, nil means acquired, with no expired lock taken over
	}

	if !IsCode(err, "PreconditionFailed", "ConditionalRequestConflict") {
		return nil, err
	}

	cur, etag, err := s.Get(ctx)
	if errors.Is(err, ErrNotHeld) {
		return nil, ErrRace
	}

	if err != nil {
		return nil, err
	}

	if retried && sameLock(*cur, l) {
		return nil, nil //nolint:nilnil // our create landed; only its reply was lost
	}

	if !cur.ExpiredAt(s.Now()) {
		return nil, &HeldError{*cur}
	}
	// Stale lease: compare-and-swap so exactly one contender wins the takeover.
	retried, err = s.tryPut(ctx, l, nil, aws.String(etag))
	if err == nil {
		return cur, nil
	}

	if !IsCode(err, "PreconditionFailed", "ConditionalRequestConflict", "NoSuchKey") {
		return nil, err
	}

	if !retried {
		return nil, ErrRace
	}

	now, _, err := s.Get(ctx)
	if err == nil && sameLock(*now, l) {
		return cur, nil // our takeover landed; only its reply was lost
	}

	if err != nil && !errors.Is(err, ErrNotHeld) {
		return nil, err
	}

	return nil, ErrRace
}

// sameLock reports whether a is exactly the lock b: same owner, same
// acquired_at (to the nanosecond) and same TTL. TryAcquire asks only after its
// own PUT was sent more than once, to tell its own write from anyone else's.
// Another acquire can only write the same lock if it shares the owner name,
// and clients that share a name are already one holder to dibs (renew and
// release check only the name).
func sameLock(a, b Lock) bool {
	return a.Owner == b.Owner && a.TTLSeconds == b.TTLSeconds && a.AcquiredAt.Equal(b.AcquiredAt)
}

// ErrNotLock means an object exists but is not a dibs lock.
var ErrNotLock = errors.New("object is not a dibs lock")

// Release deletes the lock if we own it (or force), and only if unchanged since read.
// If the lock changes between the read and the delete, it is read again and
// the result reported as if it had been read that way: ErrNotHeld if it is
// gone, a *HeldError if someone else holds it. A lock that is still ours (it
// was renewed) is deleted once more.
func (s Store) Release(ctx context.Context, owner string, force bool) (*Lock, error) {
	const attempts = 2

	for range attempts {
		cur, etag, err := s.Get(ctx)
		if err != nil {
			return nil, err
		}

		if cur.Owner != owner && !force {
			return cur, &HeldError{*cur}
		}

		_, err = s.c.DeleteObject(
			ctx,
			&s3.DeleteObjectInput{Bucket: &s.bucket, Key: &s.key, IfMatch: &etag},
		)

		switch {
		case err == nil:
			return cur, nil
		case IsCode(err, "NoSuchKey"):
			return nil, ErrNotHeld
		case IsCode(err, "PreconditionFailed", "ConditionalRequestConflict"):
			continue // changed under us: look again
		}

		return cur, err
	}

	return nil, ErrReleaseRace
}

// decode turns an object body into a Lock. In strict mode a body that is not
// lock JSON yields ErrNotLock; otherwise it is read as a legacy plain-text lock.
func decode(b []byte, strict bool) (*Lock, error) {
	var l Lock
	if json.Unmarshal(b, &l) != nil || (strict && l.Owner == "") {
		if strict {
			return nil, ErrNotLock
		}

		l = Lock{Owner: string(b)} // tolerate plain-text locks from older versions
	}

	return &l, nil
}

// CreateBucket creates the bucket in the store's region.
func (s Store) CreateBucket(ctx context.Context) error {
	in := &s3.CreateBucketInput{Bucket: &s.bucket}
	if s.region != "us-east-1" { // us-east-1 rejects a LocationConstraint
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(s.region),
		}
	}

	_, err := s.c.CreateBucket(ctx, in)

	return err
}

// List returns every lock object under prefix (capped at 200), skipping
// objects that are not dibs locks.
func (s Store) List(ctx context.Context, prefix string) ([]Entry, error) {
	var out []Entry

	pg := s3.NewListObjectsV2Paginator(
		s.c,
		&s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix},
	)
	for pg.HasMorePages() && len(out) < 200 {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, o := range page.Contents {
			k := aws.ToString(o.Key)

			l, _, err := s.At(k).get(ctx, true)
			if errors.Is(err, ErrNotHeld) || errors.Is(err, ErrNotLock) {
				continue // released while listing, or not a dibs object
			}

			if err != nil {
				return nil, err
			}

			out = append(out, Entry{k, *l})
		}
	}

	return out, nil
}

// IsCode reports whether err is an AWS API error with one of the given codes.
func IsCode(err error, codes ...string) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		if slices.Contains(codes, ae.ErrorCode()) {
			return true
		}
	}

	return false
}

// Renew restarts the lease clock (optionally with a new TTL) if we own the lock.
func (s Store) Renew(
	ctx context.Context,
	owner string,
	ttl time.Duration,
	force bool,
) (*Lock, error) {
	cur, etag, err := s.Get(ctx)
	if err != nil {
		return nil, err
	}

	if cur.Owner != owner && !force {
		return nil, &HeldError{*cur}
	}

	n := Lock{Owner: cur.Owner, AcquiredAt: s.Now().UTC(), TTLSeconds: cur.TTLSeconds}
	if ttl > 0 {
		n.TTLSeconds = int(ttl.Seconds())
	}

	if n.TTLSeconds == 0 {
		return nil, ErrNoLease
	}

	if err := s.put(ctx, n, nil, aws.String(etag)); err != nil {
		if IsCode(err, "PreconditionFailed", "ConditionalRequestConflict") {
			return nil, ErrRenewRace
		}

		return nil, err
	}

	return &n, nil
}

// Entry is one lock found by List.
type Entry struct {
	Key  string
	Lock Lock
}

// At returns a Store pointed at a different lock key in the same bucket.
func (s Store) At(key string) Store { s.key = key; return s }

func (s Store) put(ctx context.Context, l Lock, ifNoneMatch, ifMatch *string) error {
	_, err := s.tryPut(ctx, l, ifNoneMatch, ifMatch)
	return err
}

// tryPut is put, and also reports whether the SDK sent the request more than
// once (a retry after a lost reply, a timeout or a 5xx), in which case an
// earlier attempt may have landed.
func (s Store) tryPut(ctx context.Context, l Lock, ifNoneMatch, ifMatch *string) (bool, error) {
	body, err := json.Marshal(l)
	if err != nil {
		return false, err
	}

	var n attempts

	_, err = s.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         &s.key,
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		IfNoneMatch: ifNoneMatch,
		IfMatch:     ifMatch,
	}, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Finalize.Add(&n, middleware.After) // after Retry: once per attempt
		})
	})

	return n > 1, err
}

// attempts counts the times one call is sent, retries included.
type attempts int

func (*attempts) ID() string { return "dibsAttempts" }

func (n *attempts) HandleFinalize(
	ctx context.Context,
	in middleware.FinalizeInput,
	next middleware.FinalizeHandler,
) (middleware.FinalizeOutput, middleware.Metadata, error) {
	*n++

	return next.HandleFinalize(ctx, in)
}

// get reads the lock. In strict mode an object that is not lock JSON yields
// ErrNotLock instead of being read as a legacy plain-text lock.
func (s Store) get(ctx context.Context, strict bool) (*Lock, string, error) {
	got, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &s.key})
	if err != nil {
		if IsCode(err, "NoSuchKey") {
			return nil, "", ErrNotHeld
		}

		return nil, "", err
	}

	defer func() { _ = got.Body.Close() }()

	b, err := io.ReadAll(got.Body)
	if err != nil {
		return nil, "", err
	}

	l, err := decode(b, strict)
	if err != nil {
		return nil, "", err
	}

	return l, aws.ToString(got.ETag), nil
}
