# dibs

Call dibs on anything. 🔒 A global lock for the scripts, teammates and AI agents who all want
the same thing at the same time. No server, no database: the lock is a tiny file in S3, and S3 only
lets one of you create it.

## Demos

### A shared dev database

Three agents, one shared dev database, zero manners: they trample each other's test data until
`dibs run -k locks/devdb -- ./test.sh` teaches them to take turns.

![Three agents share one dev database: without a lock their tests clobber each other, with dibs they take turns](demo/devdb/devdb.gif)

### Rate limiting

Three crawlers, one website that allows 2 requests per second. With no limit they stampede it and
most requests get a 429. Give them a shared `dibs` rate limit (`crawler -rate 2/1s`) and the site
sees a steady 2 per second, no matter how many crawlers are running or where. The code is in
[`examples/crawler`](examples/crawler/main.go), and there's more on rate limits [below](#more-than-one-semaphores-and-rate-limits).

![Three crawlers hit one site: without a limit most requests get a 429, with a shared dibs rate limit the site sees a steady 2 per second](demo/crawler/crawler.gif)

### One lock per board

Four agents flash programs to three RISC-V boards. Flashing blind, they overwrite each other's
firmware and the tests fail. Give each board its own lock (`dibs run -k boards/riscv-N -- ./flash.sh`)
and each agent flashes a board nobody else is using. The fourth waits for the first one to be freed.

![Four agents share three boards: without locks they flash over each other, with one lock per board each gets its own](demo/boards/boards.gif)

## Install

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest
```

You need an S3 bucket: set `DIBS_BUCKET=<your-bucket>`, or run `dibs init` to create one. Run `dibs watch`
for a live dashboard of who holds what (it's the screen at the top of the demo).

## How it works

A lock is just a small file in your S3 bucket. If the file exists, someone has dibs. If it doesn't,
it's up for grabs.

The trick is that S3 can be told "only save this file if nothing is there yet." S3 checks that and
saves the file as a single step, so when ten agents try at the same moment, exactly one is told yes
and the other nine are told no, politely. The one that got a yes holds the lock. Releasing it means deleting
the file.

Locks also expire, so an agent that crashed (or wandered off) can't block everyone forever. The file records when the lock
was taken and for how long. Once that time is up, the next caller can take it over. To make sure only
one caller wins that takeover, it says "replace the file only if it is still the exact version I just
read," and S3 refuses everyone but the first.

```mermaid
flowchart TD
    A["Try to create the lock file<br/>(only if it doesn't exist)"] -->|"S3 says yes"| H(["You hold the lock"])
    A -->|"S3 says no: already there"| B["Read the file:<br/>who holds it, and until when?"]
    B -->|"someone released it meanwhile"| A
    B -->|"lease still valid"| W{"Waiting?"}
    W -->|"no"| X(["Give up: held by someone else"])
    W -->|"yes: wait 2s"| A
    B -->|"lease expired"| C["Replace the file<br/>(only if it is still the version you read)"]
    C -->|"S3 says yes"| H
    C -->|"S3 says no: someone was faster"| A
```

Under the hood these are S3's conditional writes: `If-None-Match: *` to create the lock, and
`If-Match` on the file's ETag (its version) to take over or delete it. Releasing also uses `If-Match`,
so a holder that stalled past its lease can't delete the lock of whoever took over.

One caveat: expiry depends on clocks, so a holder that freezes for longer than its lease may still
believe it holds the lock. For anything critical, also have the protected resource reject stale callers.

## Use it from Go

dibs is also a Go package, so a program can take locks itself instead of going through the CLI:

```sh
go get github.com/hachibu/dibs/pkg/dibs
```

```go
import "github.com/hachibu/dibs/pkg/dibs"

c, err := dibs.NewFromEnv(ctx) // usual AWS credentials; bucket from DIBS_BUCKET or `dibs init`

// One at a time, anywhere. ctx is cancelled if the lease is lost.
err = c.Mutex("locks/migrate").Do(ctx, migrate)

// Or hold it yourself.
lease, err := c.Mutex("locks/deploy", dibs.WithTTL(time.Minute)).TryLock(ctx) // ErrHeld if taken
defer lease.Release(ctx)

// Up to 4 at a time.
err = c.Semaphore("locks/gpu", 4).Do(ctx, train)

// At most 10 per second, across every process (like golang.org/x/time/rate, but global).
lim := c.RateLimiter("rate/partner-api", 10, time.Second)
err = lim.Wait(ctx)
```

Leases default to 30s and are renewed in the background while you hold them. If renewal fails for a
whole lease, or someone takes the lock over, `lease.Lost()` closes, and `Do` cancels your function's
context with `ErrLeaseLost`. Already have an S3 client? Use `dibs.New(s3Client, bucket)`. Locks taken
from Go and from the CLI are the same objects, so `dibs list` and `dibs watch` show both.

## More than one: semaphores and rate limits

Give a key `--slots N` and it becomes a semaphore: up to N holders at once. Each slot is an ordinary
dibs lock at `KEY/slot-0` … `KEY/slot-(N-1)`, so slots are won, expired and released exactly like
the lock above, and `list` and `watch` show them as they are.

```sh
# at most 2 of these run at a time, wherever they're started
dibs run --slots 2 -k locks/gpu -- ./train.sh

dibs status --slots 2 -k locks/gpu      # exit 0 if a slot is free, 1 if all are taken
```

`dibs run` tells the command which slot it won in `DIBS_SLOT` (counting from 0), so a semaphore can
hand out a pool of distinct things, one each: boards, GPUs, ports.

```sh
# three boards, any free one: the command learns which
dibs run --slots 3 -k boards/riscv -- sh -c './flash.sh riscv-$DIBS_SLOT firmware.bin'
```

A semaphore also makes a rate limit. Take a slot with a lease as long as the window and never give it
back. A slot frees up only when its lease runs out, so no more than N callers can get in during any one
window. `--rate N/D` does exactly that:

```sh
# at most 2 calls per second to this API, across every machine
dibs run --rate 2/1s -k api/github -- curl -s https://api.github.com/rate_limit
```

Waiters sleep until the oldest permit expires (plus a little jitter) instead of polling blindly.

### Example: a crawler that shares one rate limit

[`examples/crawler`](examples/crawler/main.go) is a small web crawler built on the Go package.
Before each request, every worker waits on a `dibs.RateLimiter` for `crawl/<host>`, so all copies of it, on any machine, share one
limit for that site. With no `-url` it crawls a built-in demo site that answers 429 when it's hit too
fast:

```console
$ go run ./examples/crawler -rate 2/1s -max 12
  0.03s  w5  200  http://127.0.0.1:39745/
  0.07s  w2  200  http://127.0.0.1:39745/page/5
  1.05s  w3  200  http://127.0.0.1:39745/page/7
  1.07s  w0  200  http://127.0.0.1:39745/page/1
  ...
demo site, per second (limit 2 per 1s):
    0s  ██
    1s  ██
    2s  ██
  429s: 0
```

Run it with `-no-dibs` for comparison: the workers stampede the site, and most requests get a 429. To
see the limit hold across processes, serve the demo site once
(`go run ./examples/crawler -serve 127.0.0.1:8080`), then start several crawlers with
`-url http://127.0.0.1:8080/`.

No AWS account? `go run ./examples/fakes3` serves an in-memory S3 that supports the conditional writes
dibs needs; its doc comment shows the environment variables to point dibs at it.

Things to know:

- Everyone using a key must pass the same N. A caller with a smaller N sees only some of the slots,
  and one with a bigger N lets in more holders than you meant.
- Leases are stored in whole seconds, so the shortest window is 1s. For a high rate, raise N:
  use `50/10s` rather than `5/1s`.
- Each try is one or two S3 requests per slot it checks, so this suits limits of a few to a few dozen
  per second, not thousands. Rate limiting relies on lease expiry, so it depends on clocks, as above.
  If machines' clocks are off by a few hundred milliseconds, the rate is off by about as much.
