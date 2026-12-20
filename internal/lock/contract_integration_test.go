//go:build integration

// This contract test checks that a real S3 bucket behaves the way the lock
// engine (and our in-process fake S3) assumes: conditional creates, conditional
// overwrites and conditional deletes, and the error codes they fail with.
//
// Without -dibs.bucket it runs against the in-process fake S3, so it needs no
// credentials and runs as part of `make test`:
//
//	go test -tags integration ./internal/lock -run Contract
//
// With -dibs.bucket it runs against a real bucket you own:
//
//	go test -tags integration ./internal/lock -run Contract -dibs.bucket YOUR_BUCKET
//
// Credentials, region and endpoint then come from the standard AWS config, so
// AWS_ENDPOINT_URL_S3 points it at another S3-compatible server too.
//
// Against a real bucket it creates a few small objects under dibs-contract-test/<random>/ in the
// bucket and deletes everything under that prefix when it finishes, even on
// failure. The bucket needs s3:PutObject, GetObject, DeleteObject and ListBucket.
package lock_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

var bucketFlag = flag.String(
	"dibs.bucket",
	"",
	"real S3 bucket for the contract test (empty: use the in-memory fake)",
)

// contractEnv is a client plus a private key prefix in the real bucket.
type contractEnv struct {
	c      *s3.Client
	bucket string
	prefix string
	region string
}

func (e contractEnv) store(key string) lock.Store {
	return lock.NewStore(e.c, e.bucket, e.prefix+key, e.region)
}

func newContractEnv(t *testing.T) contractEnv {
	t.Helper()

	ctx := context.Background()

	var (
		c      *s3.Client
		bucket = *bucketFlag
		region string
	)

	if bucket == "" {
		srv := httptest.NewServer(s3test.NewServer())
		t.Cleanup(srv.Close)

		t.Logf("contract test against: in-memory fake")

		bucket, region = "contract-test", "us-east-1"
		c = s3.New(s3.Options{
			Region:       region,
			BaseEndpoint: aws.String(srv.URL),
			UsePathStyle: true,
			Credentials:  credentials.NewStaticCredentialsProvider("dummy", "dummy", ""),
		})
	} else {
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}

		t.Logf("contract test against: real S3 bucket %s", bucket)

		region = cfg.Region
		c = s3.NewFromConfig(cfg, func(o *s3.Options) {
			// Custom endpoints (MinIO) usually need path-style addressing.
			o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL_S3") != ""
		})
	}

	e := contractEnv{
		c:      c,
		bucket: bucket,
		prefix: "dibs-contract-test/" + rand.Text() + "/",
		region: region,
	}

	t.Cleanup(func() { e.deleteAll(t) })

	return e
}

// deleteAll removes every object under the run's prefix.
func (e contractEnv) deleteAll(t *testing.T) {
	t.Helper()

	ctx := context.Background()
	pg := s3.NewListObjectsV2Paginator(
		e.c,
		&s3.ListObjectsV2Input{Bucket: &e.bucket, Prefix: &e.prefix},
	)

	for pg.HasMorePages() {
		page, err := pg.NextPage(ctx)
		if err != nil {
			t.Errorf("cleanup: list %s: %v", e.prefix, err)

			return
		}

		for _, o := range page.Contents {
			if _, err := e.c.DeleteObject(
				ctx,
				&s3.DeleteObjectInput{Bucket: &e.bucket, Key: o.Key},
			); err != nil {
				t.Errorf("cleanup: delete %s: %v", aws.ToString(o.Key), err)
			}
		}
	}
}

func apiCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}

	return fmt.Sprint(err)
}

func fresh(owner string) lock.Lock {
	return lock.Lock{Owner: owner, AcquiredAt: time.Now().UTC(), TTLSeconds: 300}
}

// race runs n goroutines at once and counts those whose result is nil.
func race(n int, f func(i int) error) int32 {
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		wins  atomic.Int32
	)

	for i := range n {
		wg.Go(func() {
			<-start

			if f(i) == nil {
				wins.Add(1)
			}
		})
	}

	close(start)
	wg.Wait()

	return wins.Load()
}

func TestContractCreate(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	st := e.store("create")

	// (1) create when absent succeeds.
	if _, err := st.TryAcquire(ctx, fresh("alice")); err != nil {
		t.Fatalf("create when absent: %v", err)
	}

	// (2) a second create is refused with HeldError. Also record the raw status.
	_, err := st.TryAcquire(ctx, fresh("bob"))
	if !isHeld(err) {
		t.Fatalf("second create = %v, want HeldError", err)
	}

	_, rawErr := e.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      &e.bucket,
		Key:         aws.String(st.Key()),
		Body:        bytes.NewReader([]byte("{}")),
		IfNoneMatch: aws.String("*"),
	})
	if rawErr == nil {
		t.Fatal("raw create over an existing object succeeded; If-None-Match: * is not honoured")
	}

	t.Logf("create over existing object failed with code %q: %v", apiCode(rawErr), rawErr)

	if !lock.IsCode(rawErr, "PreconditionFailed", "ConditionalRequestConflict") {
		t.Errorf("code %q is not one the engine maps to a lost race", apiCode(rawErr))
	}

	// (3) many concurrent creates: exactly one wins.
	cc := e.store("concurrent")

	var held atomic.Int32

	won := race(16, func(i int) error {
		_, err := cc.TryAcquire(ctx, fresh(fmt.Sprint("w", i)))
		if isHeld(err) || errors.Is(err, lock.ErrRace) {
			held.Add(1)
		}

		return err
	})
	if won != 1 {
		t.Fatalf("%d of 16 concurrent creates won, want exactly 1", won)
	}

	t.Logf("16 concurrent creates: 1 won, %d lost cleanly", held.Load())
}

func TestContractRenew(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	st := e.store("renew")

	old := fresh("alice")
	old.AcquiredAt = time.Now().UTC().Add(-time.Minute)

	if _, err := st.TryAcquire(ctx, old); err != nil {
		t.Fatal(err)
	}

	// (4) renew by the holder succeeds (If-Match on the ETag), by a stranger is refused.
	renewed, err := st.Renew(ctx, "alice", 0, false)
	if err != nil {
		t.Fatalf("renew by holder: %v", err)
	}

	got, _, err := st.Get(ctx)
	if err != nil || got.Age() > 30*time.Second || renewed.Age() > 30*time.Second {
		t.Fatalf("renewed lock not stored: %+v, %v", got, err)
	}

	if _, err := st.Renew(ctx, "mallory", 0, false); !isHeld(err) {
		t.Fatalf("renew by non-holder = %v, want HeldError", err)
	}
}

func TestContractTakeover(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	st := e.store("takeover")

	// (5) an expired lease can be taken over, and exactly one taker wins.
	stale := lock.Lock{Owner: "old", AcquiredAt: time.Now().UTC().Add(-time.Hour), TTLSeconds: 60}
	if _, err := st.TryAcquire(ctx, stale); err != nil {
		t.Fatal(err)
	}

	took := race(8, func(i int) error {
		prev, err := st.TryAcquire(ctx, fresh(fmt.Sprint("taker", i)))
		if err == nil && (prev == nil || prev.Owner != "old") {
			t.Errorf("taker %d won but reports previous lock %+v", i, prev)
		}

		return err
	})
	if took != 1 {
		t.Fatalf("%d of 8 concurrent takeovers won, want exactly 1", took)
	}

	cur, _, err := st.Get(ctx)
	if err != nil || cur.Owner == "old" {
		t.Fatalf("after takeover lock = %+v, %v", cur, err)
	}
}

func TestContractRelease(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	st := e.store("release")

	if _, err := st.TryAcquire(ctx, fresh("alice")); err != nil {
		t.Fatal(err)
	}

	// (6) release by a non-holder is refused and leaves the lock; by the holder it deletes.
	if _, err := st.Release(ctx, "mallory", false); !isHeld(err) {
		t.Fatalf("release by non-holder = %v, want HeldError", err)
	}

	if _, _, err := st.Get(ctx); err != nil {
		t.Fatalf("lock vanished after refused release: %v", err)
	}

	if _, err := st.Release(ctx, "alice", false); err != nil {
		t.Fatalf("release by holder: %v", err)
	}

	if _, _, err := st.Get(ctx); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("after release Get = %v, want ErrNotHeld", err)
	}
}

func TestContractConditionalDelete(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	st := e.store("cond-delete")

	if _, err := st.TryAcquire(ctx, fresh("alice")); err != nil {
		t.Fatal(err)
	}

	_, stale, err := st.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = st.Renew(ctx, "alice", 0, false); err != nil { // changes the ETag
		t.Fatal(err)
	}

	// Deleting with the old ETag must fail and leave the object in place.
	_, err = e.c.DeleteObject(
		ctx,
		&s3.DeleteObjectInput{Bucket: &e.bucket, Key: aws.String(st.Key()), IfMatch: &stale},
	)
	if err == nil {
		t.Fatal("delete with a stale If-Match succeeded; conditional delete is not honoured")
	}

	t.Logf("delete with stale If-Match failed with code %q", apiCode(err))

	_, current, err := st.Get(ctx)
	if err != nil {
		t.Fatalf("object gone after a refused conditional delete: %v", err)
	}

	// Deleting with the current ETag works.
	if _, err := e.c.DeleteObject(
		ctx,
		&s3.DeleteObjectInput{Bucket: &e.bucket, Key: aws.String(st.Key()), IfMatch: &current},
	); err != nil {
		t.Fatalf("delete with the current If-Match: %v", err)
	}

	if _, _, err := st.Get(ctx); !errors.Is(err, lock.ErrNotHeld) {
		t.Fatalf("after matching delete Get = %v, want ErrNotHeld", err)
	}
}

func TestContractSemaphore(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()
	sem := lock.NewSemaphore(e.store("sem"), 3)

	// (7) 3 slots, 8 concurrent acquirers: exactly 3 get in.
	var full atomic.Int32

	won := race(8, func(i int) error {
		_, err := acquire(ctx, t, sem, fresh(fmt.Sprint("w", i)))

		var fe *lock.FullError
		if errors.As(err, &fe) {
			full.Add(1)
		}

		return err
	})
	if won != 3 || full.Load() != 5 {
		t.Fatalf("won=%d full=%d, want 3 and 5", won, full.Load())
	}
}

func TestContractList(t *testing.T) {
	e := newContractEnv(t)
	ctx := context.Background()

	if _, err := e.store("list/a").TryAcquire(ctx, fresh("alice")); err != nil {
		t.Fatal(err)
	}

	if _, err := e.store("list/b").TryAcquire(ctx, fresh("bob")); err != nil {
		t.Fatal(err)
	}

	if _, err := e.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &e.bucket,
		Key:    aws.String(e.prefix + "list/notes.txt"),
		Body:   bytes.NewReader([]byte("just text")),
	}); err != nil {
		t.Fatal(err)
	}

	// (8) List returns only the lock objects and skips the plain object.
	got, err := e.store("").List(ctx, e.prefix+"list/")
	if err != nil {
		t.Fatal(err)
	}

	owners := map[string]string{}
	for _, en := range got {
		owners[en.Key] = en.Lock.Owner
	}

	want := map[string]string{e.prefix + "list/a": "alice", e.prefix + "list/b": "bob"}
	if len(owners) != len(want) || owners[e.prefix+"list/a"] != "alice" ||
		owners[e.prefix+"list/b"] != "bob" {
		t.Fatalf("List = %v, want %v", owners, want)
	}
}
