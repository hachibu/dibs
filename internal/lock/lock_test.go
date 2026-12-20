package lock_test

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

func TestListSkipsObjectsThatAreNotLocks(t *testing.T) {
	srv := httptest.NewServer(s3test.NewServer())
	t.Cleanup(srv.Close)

	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  aws.AnonymousCredentials{},
	})
	ctx := context.Background()

	if _, err := c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(
			"test",
		),
		Key:  aws.String("p/notes.txt"),
		Body: bytes.NewReader([]byte("just text")),
	}); err != nil {
		t.Fatal(err)
	}

	st := lock.NewStore(c, "test", "p/real", "us-east-1")
	if _, err := st.TryAcquire(
		ctx,
		lock.Lock{Owner: "me", AcquiredAt: time.Now(), TTLSeconds: 60},
	); err != nil {
		t.Fatal(err)
	}

	got, err := st.List(ctx, "p/")
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || got[0].Key != "p/real" || got[0].Lock.Owner != "me" {
		t.Fatalf("List = %+v, want only p/real", got)
	}
}
