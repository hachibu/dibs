package dibs_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/pkg/dibs"
)

// exampleClient is the one-time setup every example shares.
func exampleClient(ctx context.Context, opts ...dibs.Option) *dibs.Client {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatal(err)
	}

	return dibs.New(s3.NewFromConfig(cfg), "my-bucket", opts...)
}

func ExampleMutex_Do() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c := exampleClient(ctx, dibs.WithOwner("nightly-migrate"))

	// Only one migration runs at a time, however many machines start one.
	// runMigration's ctx is cancelled if the lease is lost, e.g. if the
	// network drops for longer than the 30s lease.
	err := c.Mutex("locks/migrate").Do(ctx, runMigration)
	if err != nil {
		log.Fatal(err)
	}
}

func ExampleMutex_TryAcquire() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c := exampleClient(ctx)

	lease, err := c.Mutex("locks/deploy", dibs.WithTTL(5*time.Minute)).TryAcquire(ctx)

	if held, ok := errors.AsType[*dibs.HeldError](err); ok {
		fmt.Println("deploy in progress by", held.Owners[0])
		return
	}

	if err != nil {
		log.Fatal(err)
	}

	defer func() { _ = lease.Release(ctx) }()

	// ... deploy ...
}

func ExampleSemaphore_Do() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c := exampleClient(ctx)

	// At most 4 training jobs share the GPUs, cluster-wide.
	gpus := c.Semaphore("locks/gpu", 4)

	err := gpus.Do(ctx, train)
	if err != nil {
		log.Fatal(err)
	}
}

func runMigration(context.Context) error { return nil }

func train(context.Context) error { return nil }
