# dibs

Call dibs on anything. 🔒 Global locks for the scripts, teammates and AI agents who all want
the same thing at the same time. Use a mutex when only one can have it, or a semaphore when up to N
can. No server, no database: a lock is a tiny file in S3, and S3 only lets one of you create it.

## Demos

### A shared dev database

Three agents, one shared dev database, zero manners: they trample each other's test data until
`dibs run -k locks/devdb -- ./test.sh` teaches them to take turns.

![Three agents share one dev database: without a lock their tests clobber each other, with dibs they take turns](demo/devdb/devdb.gif)

### Limiting concurrency

Three crawlers, one website that can only handle 2 requests at the same time. With no limit they
swamp it and most requests get a 503. Make every request take a slot of a shared 2-slot semaphore
(`dibs.Semaphore`) and the site never sees more than 2 at once, however many crawlers are running or
where. The code is in [`examples/crawler`](examples/crawler/main.go).

![Three crawlers hit one site: without a limit most requests get a 503, with a shared dibs semaphore the site never sees more than 2 at once](demo/crawler/crawler.gif)

### A lock per board

Two RISC-V boards, four agents, two agents per board. Flashing blind, the agents on the same board
overwrite each other's firmware and the tests fail. Give each board its own lock
(`dibs run -k boards/riscv-0 -- ./flash.sh riscv-0 firmware.bin`) and the two agents on a board take
turns, while the other board is flashed at the same time.

![Four agents share two boards: without locks they flash over each other, with a lock per board they take turns](demo/boards/boards.gif)

## Usage

### CLI

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest
```

You need an S3 bucket: set `DIBS_BUCKET=<your-bucket>`, or run `dibs init` to create one.

```sh
# Mutex: one at a time, wherever they're started
dibs run -k locks/deploy -- ./deploy.sh

# Semaphore: up to 2 at a time. The command learns which slot it won in $DIBS_SLOT (0, 1, ...)
dibs run --slots 2 -k locks/gpu -- ./train.sh

dibs status -k locks/deploy      # exit 0 if free, 1 if held (add --slots N for a semaphore)
dibs list                        # who holds what
dibs watch                       # a live dashboard of the same
```

No AWS account? `go run ./examples/fakes3` serves an in-memory S3 that supports the conditional writes
dibs needs; its doc comment shows the environment variables to point dibs at it.

### Go SDK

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
```

Leases default to 30s and are renewed in the background while you hold them. If renewal fails for a
whole lease, or someone takes the lock over, `lease.Lost()` closes, and `Do` cancels your function's
context with `ErrLeaseLost`. Already have an S3 client? Use `dibs.New(s3Client, bucket)`. Locks taken
from Go and from the CLI are the same objects, so `dibs list` and `dibs watch` show both.

## How it works

Everything is built from one primitive: a small file in your S3 bucket. If the file exists, someone
has dibs. If it doesn't, it's up for grabs.

### Mutex

A mutex is a single lock file. The trick is that S3 can be told "only save this file if nothing is
there yet." S3 checks that and saves the file as a single step, so when ten agents try at the same
moment, exactly one is told yes and the other nine are told no, politely. The one that got a yes holds
the lock. Releasing it means deleting the file.

Locks also expire, so an agent that crashed (or wandered off) can't block everyone forever. The file
records when the lock was taken and for how long. Once that time is up, the next caller can take it
over. To make sure only one caller wins that takeover, it says "replace the file only if it is still
the exact version I just read," and S3 refuses everyone but the first.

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

### Semaphore

A semaphore that lets in up to N holders is just N mutexes. Each slot is an ordinary lock file at
`KEY/slot-0` … `KEY/slot-(N-1)`, won, expired, taken over and released exactly like the mutex above.
To get in, a caller makes one pass over the slots, starting at a random one so contenders spread out,
and takes the first slot it wins. If every slot is held, it's full: the caller gives up, or waits until
the soonest lease runs out (or the next poll) and tries again.

```mermaid
flowchart TD
    A["Pick a random starting slot"] --> B["Try to take slot i<br/>(the mutex steps above)"]
    B -->|"won"| H(["You hold slot i"])
    B -->|"held by someone else"| N{"More slots<br/>to try?"}
    N -->|"yes: next slot"| B
    N -->|"no: all N are held"| W{"Waiting?"}
    W -->|"no"| X(["Give up: full"])
    W -->|"yes: until the soonest lease ends"| A
```

There is no shared counter to keep in step. Each slot is decided by its own conditional write, so
there can never be more than N holders at once. Every caller must agree on N: one using fewer slots
sees only part of the pool, and one using more lets extra holders in. Each attempt costs up to N S3
requests, so semaphores suit pools of a few to a few dozen slots, not thousands. `dibs run --slots N`
tells the command which slot it won in `$DIBS_SLOT`.

### Caveat

Expiry depends on clocks, so a holder that freezes for longer than its lease may still believe it
holds the lock. For anything critical, also have the protected resource reject stale callers.
