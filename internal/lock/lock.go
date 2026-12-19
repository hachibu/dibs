// Package lock implements a mutex on S3 using conditional writes.
package lock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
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
func (l Lock) Age() time.Duration { return time.Since(l.AcquiredAt) }

// Expired reports whether the lease has run out.
func (l Lock) Expired() bool { return l.TTLSeconds > 0 && l.Age() > l.TTL() }

// Remaining is the time left on the lease (negative once expired).
func (l Lock) Remaining() time.Duration { return l.TTL() - l.Age() }

var (
	// ErrNotHeld means there is no lock at the key.
	ErrNotHeld = errors.New("lock is not held")
	// ErrRace means the lock changed while acquiring; retry immediately.
	ErrRace = errors.New("lock changed while acquiring")
	// ErrNoLease means renew was asked for a lock that has no TTL and none was given.
	ErrNoLease = errors.New("lock has no lease; pass --ttl to set one")
	// ErrRenewRace means the lock changed between reading and renewing it.
	ErrRenewRace = errors.New("lock changed while renewing, try again")
)

// HeldError means someone else currently holds a live lock.
type HeldError struct{ Holder Lock }

func (e *HeldError) Error() string { return "lock held by " + e.Holder.Owner }

// NewStore points a Store at one lock key in a bucket.
func NewStore(c *s3.Client, bucket, key, region string) Store {
	return Store{c: c, bucket: bucket, key: key, region: region}
}

// Bucket is the S3 bucket holding the locks.
func (s Store) Bucket() string { return s.bucket }

// Key is the lock's object key.
func (s Store) Key() string { return s.key }

// Region is the bucket's region.
func (s Store) Region() string { return s.region }

// Store is one lock key in one bucket.
type Store struct {
	c                   *s3.Client
	bucket, key, region string
}

func (s Store) put(ctx context.Context, l Lock, ifNoneMatch, ifMatch *string) error {
	body, err := json.Marshal(l)
	if err != nil {
		return err
	}

	_, err = s.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         &s.key,
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
		IfNoneMatch: ifNoneMatch,
		IfMatch:     ifMatch,
	})

	return err
}

// Get returns the current lock and its ETag, or ErrNotHeld.
func (s Store) Get(ctx context.Context) (*Lock, string, error) {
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

	var l Lock
	if json.Unmarshal(b, &l) != nil { // tolerate plain-text locks from older versions
		l = Lock{Owner: string(b)}
	}

	return &l, aws.ToString(got.ETag), nil
}

// TryAcquire makes one attempt. On success it returns nil, or the expired lock
// that was taken over. It returns *HeldError if a live lock exists.
func (s Store) TryAcquire(ctx context.Context, l Lock) (*Lock, error) {
	err := s.put(ctx, l, aws.String("*"), nil) // create-only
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

	if !cur.Expired() {
		return nil, &HeldError{*cur}
	}
	// Stale lease: compare-and-swap so exactly one contender wins the takeover.
	err = s.put(ctx, l, nil, aws.String(etag))
	if err == nil {
		return cur, nil
	}

	if IsCode(err, "PreconditionFailed", "ConditionalRequestConflict", "NoSuchKey") {
		return nil, ErrRace
	}

	return nil, err
}

// Release deletes the lock if we own it (or force), and only if unchanged since read.
func (s Store) Release(ctx context.Context, owner string, force bool) (*Lock, error) {
	cur, etag, err := s.Get(ctx)
	if err != nil {
		return nil, err
	}

	if cur.Owner != owner && !force {
		return cur, &HeldError{*cur}
	}

	_, err = s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &s.key, IfMatch: &etag})
	if err == nil {
		s.DeleteOutput(ctx) // best effort: the shared output goes away with the lock
	}

	return cur, err
}

// outPrefix keeps shared output apart from the locks themselves.
const outPrefix = "out/"

func (s Store) outKey() string { return outPrefix + s.key }

// PutOutput publishes text (the holder's recent output) next to the lock.
func (s Store) PutOutput(ctx context.Context, text string) error {
	_, err := s.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.bucket, Key: aws.String(s.outKey()),
		Body: strings.NewReader(text), ContentType: aws.String("text/plain; charset=utf-8"),
	})

	return err
}

// GetOutput returns the shared output, or "" if the holder isn't sharing.
func (s Store) GetOutput(ctx context.Context) (string, error) {
	got, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(s.outKey())})
	if err != nil {
		if IsCode(err, "NoSuchKey") {
			return "", nil
		}

		return "", err
	}

	defer func() { _ = got.Body.Close() }()

	b, err := io.ReadAll(io.LimitReader(got.Body, 1<<20))

	return string(b), err
}

// DeleteOutput removes the shared output, ignoring errors.
func (s Store) DeleteOutput(ctx context.Context) {
	_, _ = s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: aws.String(s.outKey())})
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

// Entry is one lock found by List.
type Entry struct {
	Key  string
	Lock Lock
}

// List returns every lock object under prefix (capped at 200).
func (s Store) List(ctx context.Context, prefix string) ([]Entry, error) {
	var out []Entry

	pg := s3.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for pg.HasMorePages() && len(out) < 200 {
		page, err := pg.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			if strings.HasPrefix(k, outPrefix) {
				continue // shared output, not a lock
			}

			l, _, err := Store{c: s.c, bucket: s.bucket, key: k}.Get(ctx)
			if errors.Is(err, ErrNotHeld) {
				continue // released while listing
			}

			if err != nil {
				return nil, err
			}

			out = append(out, Entry{k, *l})
		}
	}

	return out, nil
}

// Renew restarts the lease clock (optionally with a new TTL) if we own the lock.
func (s Store) Renew(ctx context.Context, owner string, ttl time.Duration, force bool) (*Lock, error) {
	cur, etag, err := s.Get(ctx)
	if err != nil {
		return nil, err
	}

	if cur.Owner != owner && !force {
		return nil, &HeldError{*cur}
	}

	n := Lock{Owner: cur.Owner, AcquiredAt: time.Now().UTC(), TTLSeconds: cur.TTLSeconds}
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

// BucketInfo describes one candidate bucket for cleanup.
type BucketInfo struct {
	Name    string
	Objects int  // versions + delete markers seen (capped at 1000)
	More    bool // true if there are more than we counted
}

// ListBuckets returns this region's buckets whose names start with prefix.
func (s Store) ListBuckets(ctx context.Context, prefix string) ([]BucketInfo, error) {
	var (
		out []BucketInfo
		tok *string
	)

	for {
		r, err := s.c.ListBuckets(ctx, &s3.ListBucketsInput{BucketRegion: &s.region, Prefix: &prefix, ContinuationToken: tok})
		if err != nil {
			return nil, err
		}

		for _, b := range r.Buckets {
			name := aws.ToString(b.Name)
			if !strings.HasPrefix(name, prefix) {
				continue
			}

			v, err := s.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &name, MaxKeys: aws.Int32(1000)})
			if err != nil {
				return nil, fmt.Errorf("inspect %s: %w", name, err)
			}

			out = append(out, BucketInfo{name, len(v.Versions) + len(v.DeleteMarkers), aws.ToBool(v.IsTruncated)})
		}

		if tok = r.ContinuationToken; tok == nil {
			return out, nil
		}
	}
}

// EmptyBucket permanently deletes every object version and delete marker.
func (s Store) EmptyBucket(ctx context.Context, name string) error {
	for {
		v, err := s.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &name, MaxKeys: aws.Int32(1000)})
		if err != nil {
			return err
		}

		var ids []types.ObjectIdentifier
		for _, o := range v.Versions {
			ids = append(ids, types.ObjectIdentifier{Key: o.Key, VersionId: o.VersionId})
		}

		for _, o := range v.DeleteMarkers {
			ids = append(ids, types.ObjectIdentifier{Key: o.Key, VersionId: o.VersionId})
		}

		if len(ids) == 0 {
			return nil
		}

		del := &s3.DeleteObjectsInput{Bucket: &name, Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)}}
		if _, err := s.c.DeleteObjects(ctx, del); err != nil {
			return err
		}
	}
}

// DeleteBucket deletes an empty bucket.
func (s Store) DeleteBucket(ctx context.Context, name string) error {
	_, err := s.c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &name})
	return err
}

// At returns a Store pointed at a different lock key in the same bucket.
func (s Store) At(key string) Store { s.key = key; return s }
