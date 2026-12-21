# dibs

Call dibs on anything. 🔒 Global locks for the scripts, teammates and AI agents who all want
the same thing at the same time. Use a mutex when only one can have it, or a semaphore when up to N
can. No server, no database: a lock is a tiny file in S3, and S3 only lets one of you create it.
The protocol is model-checked with [TLA+](#checked-with-tla).

## Demos

### Mutex: one at a time

#### A shared dev database

Three agents, one shared dev database, zero manners: they trample each other's test data until
`dibs run devdb -- ./test.sh` teaches them to take turns.

![Three agents share one dev database: without a lock their tests clobber each other, with dibs they take turns](demo/devdb/devdb.gif)

#### A lock per board

Two RISC-V boards, four agents, two agents per board. Flashing blind, the agents on the same board
overwrite each other's firmware and the tests fail. Give each board its own lock
(`dibs run boards/riscv-0 -- ./flash.sh riscv-0 blinky`) and the two agents on a board take
turns, while the other board is flashed at the same time.

![Four agents share two boards: without locks they flash over each other, with a lock per board they take turns](demo/boards/boards.gif)

### Semaphore: up to N at a time

#### Limiting concurrency

Three crawlers, one website that can only handle 2 requests at the same time. With no limit they
swamp it and most requests get a 503. Make every request take a slot of a shared 2-slot semaphore
(`dibs.Semaphore`) and the site never sees more than 2 at once, however many crawlers are running or
where. The code is in [`demo/crawler`](demo/crawler/main.go).

![Three crawlers hit one site: without a limit most requests get a 503, with a shared dibs semaphore the site never sees more than 2 at once](demo/crawler/crawler.gif)

## Usage

### CLI

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest
```

You need an S3 bucket. Run `dibs init` once: it creates one and saves it as your default in
`~/.dibs/config.json`. (Already have a bucket? `dibs init -b <your-bucket>` saves that one.)

```sh
# Mutex: one at a time, wherever they're started
dibs run deploy -- ./deploy.sh

# Semaphore: up to 2 at a time
dibs run gpu -n 2 -- ./train.sh

dibs status deploy    # exit 0 if free, 1 if held (add -n N for a semaphore)
dibs list                      # who holds what
dibs watch                     # a live dashboard of the same
```

Locks are taken in your name: your git email (or name) and this machine's hostname, as in
`ray@example.com (laptop)`, so the same person on two machines gets two names. `-o OWNER` sets
it yourself; keep it unique per machine, since `renew` and `release` check only the name.

`dibs run` renews the lease while COMMAND runs and releases the lock when it exits, passing on its
exit code. A failed renewal is retried, but if the lock is lost (someone took it over, it was
deleted, or no renewal succeeded for a whole lease), `run` stops COMMAND rather than let two run at
once: SIGTERM, then SIGKILL if it's still running 10s later. It then exits with code 75 and leaves
the lock alone, since it isn't yours any more.

### Go SDK

dibs is also a Go package, so a program can take locks itself instead of going through the CLI:

```sh
go get github.com/hachibu/dibs/pkg/dibs
```

```go
import (
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hachibu/dibs/pkg/dibs"
)

cfg, _ := config.LoadDefaultConfig(ctx) // usual AWS credentials
c := dibs.New(s3.NewFromConfig(cfg), "my-bucket")

// One at a time, anywhere. ctx is cancelled if the lease is lost.
err := c.Mutex("migrate").Do(ctx, migrate)

// Or hold it yourself.
lease, err := c.Mutex("deploy", dibs.WithTTL(time.Minute)).TryAcquire(ctx) // ErrHeld if taken
defer lease.Release(ctx)

// Up to 4 at a time.
err = c.Semaphore("gpu", 4).Do(ctx, train)
```

Leases default to 30s and are renewed in the background while you hold them. If renewal fails for a
whole lease, or someone takes the lock over, `lease.Lost()` closes, and `Do` cancels your function's
context with `ErrLeaseLost`. Locks taken from Go and from the CLI are the same objects, so
`dibs list` and `dibs watch` show both.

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
sequenceDiagram
    participant A as Agent A
    participant B as Agent B
    participant S3
    A->>S3: create the lock file (only if it doesn't exist)
    S3-->>A: yes, you hold it
    B->>S3: create the lock file (only if it doesn't exist)
    S3-->>B: no, it's already there
    B->>S3: read the file
    S3-->>B: held by A, until 12:00:30
    Note over B: lease still valid, wait and retry
    A->>S3: delete the file (only if it is still my version)
    S3-->>A: released
    B->>S3: create the lock file (only if it doesn't exist)
    S3-->>B: yes, you hold it
```

If the holder never comes back, its lease runs out and the next caller takes over:

```mermaid
sequenceDiagram
    participant A as Agent A (crashed)
    participant B as Agent B
    participant C as Agent C
    participant S3
    Note over A: took the lock, then vanished
    B->>S3: read the file
    S3-->>B: held by A, lease expired
    C->>S3: read the file
    S3-->>C: held by A, lease expired
    B->>S3: replace the file (only if it is still the version I read)
    S3-->>B: yes, you hold it
    C->>S3: replace the file (only if it is still the version I read)
    S3-->>C: no, someone was faster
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
sequenceDiagram
    participant A as Agent A
    participant B as Agent B
    participant C as Agent C
    participant S3
    Note over S3: a semaphore with 2 slots: slot-0 and slot-1
    A->>S3: try slot-1
    S3-->>A: yes, you hold slot-1
    B->>S3: try slot-1
    S3-->>B: no, held
    B->>S3: try slot-0
    S3-->>B: yes, you hold slot-0
    C->>S3: try slot-0
    S3-->>C: no, held
    C->>S3: try slot-1
    S3-->>C: no, held
    Note over C: all slots held, wait for the soonest lease to end
    A->>S3: release slot-1
    C->>S3: try slot-1
    S3-->>C: yes, you hold slot-1
```

There is no shared counter to keep in step. Each slot is decided by its own conditional write, so
there can never be more than N holders at once. Every caller must agree on N: one using fewer slots
sees only part of the pool, and one using more lets extra holders in. Each attempt costs up to 2N S3
requests (a refused write and a read per slot), so semaphores suit pools of a few to a few dozen
slots, not thousands.

### Checked with TLA+

The protocol is also written as [TLA+](https://lamport.azurewebsites.net/tla/tla.html)
specifications in [`spec/`](spec/), one for the mutex and one for the semaphore. On every pull
request, the TLC model checker tries every interleaving of clients racing for a lock, with clocks
that disagree, clients that freeze mid-request and clients that crash while holding it: about 6.6
million states for the mutex alone. It checks that:

- no conditional write is ever lost: S3 only accepts a change based on the version you read;
- a late renew or release never touches a lock someone else now holds;
- two clients can both believe they hold the lock only in the cases the Caveat below describes.

It earned its keep on day one. It found three bugs that the race detector, property tests, fuzzing
and the contract test had all missed, each needing a timing no one would write a test for:

- the same person on two machines shared one owner name, so one machine could renew or release a
  lock the other had just taken over;
- the Go SDK trusted its lease for one request's latency after other clients could take it over;
- `dibs run` kept running its command after losing the lock.

Each is fixed, with a regression test, in v0.3.22 to v0.3.28. The semaphore spec found a fourth:
if the reply to a slot's write is lost and the SDK retries it, the client doesn't recognize its
own lock and takes a second slot. A fix is in progress.

The spec also checks the code directly: TLC generates random runs of the protocol, and a Go test
replays each one, request by request, against the real lock code on a fake S3, failing at the
first step where they disagree. [`spec/README.md`](spec/README.md) walks through what is modelled
and every counterexample in plain words.

### Caveat

Expiry depends on clocks, so a holder that freezes for longer than its lease may still believe it
holds the lock. The spec makes this exact: mutual exclusion holds only while the clock difference
between clients plus the longest freeze stays within the margin a holder keeps before its lease
ends, and dibs keeps none. `dibs run` stops COMMAND at the lease's deadline if no renewal got
through, but until COMMAND exits (it gets a 10s grace) both may run. For anything critical, also
have the protected resource reject stale callers.

## Development

```sh
make test                      # all offline tests: race detector, property tests, fuzz seeds, contract test on the fake S3
make check                     # lint plus make test; run before pushing
make fuzz FUZZTIME=1m          # fuzz every target (default 30s each)
make test BUCKET=my-bucket     # also run the contract test against a real bucket
make integration BUCKET=my-bucket  # only the real-bucket contract test
pre-commit install             # run make test and the linters before each commit
```

The real-bucket run needs AWS credentials. It creates and removes objects under a unique prefix
`dibs-contract-test/` in the bucket.
CI runs it nightly and on pushes to `main` once AWS is set up; see [docs/ci-aws-setup.md](docs/ci-aws-setup.md).
