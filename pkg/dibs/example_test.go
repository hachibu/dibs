package dibs_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/hachibu/dibs/pkg/dibs"
)

func ExampleMutex_Do() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c, err := dibs.NewFromEnv(ctx, dibs.WithOwner("nightly-migrate"))
	if err != nil {
		log.Fatal(err)
	}

	// Only one migration runs at a time, however many machines start one.
	// runMigration's ctx is cancelled if the lease is lost, e.g. if the
	// network drops for longer than the 30s lease.
	err = c.Mutex("locks/migrate").Do(ctx, runMigration)
	if err != nil {
		log.Fatal(err)
	}
}

func ExampleMutex_TryLock() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c, err := dibs.NewFromEnv(ctx)
	if err != nil {
		log.Fatal(err)
	}

	lease, err := c.Mutex("locks/deploy", dibs.WithTTL(5*time.Minute)).TryLock(ctx)

	if held, ok := errors.AsType[*dibs.HeldError](err); ok {
		fmt.Println("deploy in progress by", held.Holders[0].Owner)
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

	c, err := dibs.NewFromEnv(ctx)
	if err != nil {
		log.Fatal(err)
	}

	// At most 4 training jobs share the GPUs, cluster-wide.
	gpus := c.Semaphore("locks/gpu", 4)

	err = gpus.Do(ctx, train)
	if err != nil {
		log.Fatal(err)
	}
}

func ExampleRateLimiter_Wait() { //nolint:testableexamples // needs a real bucket
	ctx := context.Background()

	c, err := dibs.NewFromEnv(ctx)
	if err != nil {
		log.Fatal(err)
	}

	// Every crawler, on every machine, shares 5 requests per 2 seconds to this site.
	lim := c.RateLimiter("crawl/example.com", 5, 2*time.Second)

	for _, url := range []string{"https://example.com/", "https://example.com/about"} {
		if err := lim.Wait(ctx); err != nil {
			log.Fatal(err)
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			log.Print(err)
			continue
		}

		_ = resp.Body.Close()
	}
}

func runMigration(context.Context) error { return nil }

func train(context.Context) error { return nil }
