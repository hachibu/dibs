# The mutex, in TLA+

`Mutex.tla` is a TLA+ specification of the dibs mutex: the protocol in `internal/lock/lock.go`
(`TryAcquire`, `Renew`, `Release`) run by several clients against one S3 object, with the SDK
lease (`pkg/dibs/lease.go`) and `dibs run` (`internal/cli/run.go`) deciding when a client stops
believing it holds the lock. TLC checks
it under each config `check.sh` lists. The semaphore has its own spec, `Semaphore.tla` (see
[The semaphore, in TLA+](#the-semaphore-in-tla) below). `MutexTrace.tla` writes behaviours of
the mutex spec that a Go test replays against the code
([below](#replaying-behaviours-against-the-code)).

```sh
make tla   # downloads the pinned tla2tools.jar into .tla/, then runs spec/check.sh
```

`make tla` needs Java 11 or later. CI runs it in the `tla` workflow, with the configs split
into parallel shards (`TLA_ONLY` and `TLA_SKIP` pick configs by regex; `make tla-mutex` and
`make tla-semaphore` check one spec) and one `tla` job that passes only if all of them did.
`check.sh` runs TLC on every config and checks the outcome. The "should pass" configs must
pass. The others must fail with exactly the expected violation, so a change that makes one
pass, or fail in a different way, fails the build.

## What is modelled

- **S3**: one object per key holding `owner`, `acquired_at` and (implicitly) the TTL. Every
  request is atomic and strongly consistent. `PUT If-None-Match: *` succeeds only if there is no
  object. `PUT`/`DELETE If-Match: <etag>` succeed only if the object is still the version that was
  read. ETags are not stored as values: every successful write gives the object a new ETag, so an
  `If-Match` succeeds exactly when nothing has been written or deleted since that client's `GET`,
  and `fresh[c]` tracks just that.
- **Clients** (three of them), each running the code's steps, one S3 request per step:
  - acquire: `PUT If-None-Match`, then on a conflict `GET` and the expiry check, then the takeover
    `PUT If-Match` on the stale ETag. `ErrRace` and `HeldError` send the client back to try again,
    as the `acquire --wait` loop and `Mutex.Acquire` do. As in the code, the lock's `acquired_at`
    is read from the clock before the first `PUT` and reused for the takeover.
  - renew: `GET`, an owner check, then `PUT If-Match` with `acquired_at = now`. Another owner or
    no object makes the SDK mark the lease lost and release. `ErrRenewRace` keeps the lease.
  - release: `GET`, an owner check, then `DELETE If-Match`. If the lock changed in between, read
    again, and give up with `ErrReleaseRace` after the second attempt.
  - crash: a client can die at any point and leave its lock behind, which is why leases expire.
- **Belief**: `held[c]` is the SDK's `Lease.Lost` not yet being closed, or `dibs run` not yet
  having stopped COMMAND, i.e. the protected work may still be running. Both now go by the same
  deadline (the SDK since v0.3.25, #24; `dibs run` since v0.3.28, #28): `acquired_at + TTL` on the
  holder's clock, the deadline other clients go by, where `acquired_at` is the value the holder
  wrote: the acquire's lock (read before the create `PUT`, reused for a takeover) or a renewal's
  `s.Now()` (read after its `GET`, before its `PUT`). So `last[c]` is that `acquired_at`, not the
  time the response arrived, and the holder stops believing exactly when its clock reaches
  `last + TTL`, even while a renewal is waiting for S3. Once it has stopped, it stays stopped: a
  holder renews only before its deadline, a renewal that lands after it does not revive the
  lease, and an acquire that wins after its deadline releases at once. `held[c]` is cleared only
  by a step of `c`: protected work that froze may still act when it wakes. `Margin` lets a holder
  give up that many ticks early. The code has no margin, so every config but `MutexMargin` uses 0.
- **Time**: a discrete global clock `now`. Each client reads `now + skew[c]`, with a fixed skew
  in `0..MaxSkew`, so two clients' clocks differ by at most `MaxSkew`. A lease has expired once
  `clock - acquired_at > TTL` (`Lock.ExpiredAt`). A client that is running finishes each operation
  within the tick it started it in, and a holder that is running renews or gives up before its own
  clock passes its lease. The clock cannot advance until they have done so.
- **Freezes**: a client may freeze (take no steps while time passes), for at most `MaxPause` ticks
  in total. A freeze covers a GC pause, a suspended laptop, or a slow S3 request. It can happen
  anywhere: between reading the clock and the `PUT`, between a `GET` and its conditional write, or
  while holding the lock. Since the holder's deadline counts from the `acquired_at` it wrote, a
  freeze during an acquire no longer stretches its belief. A slow renewal no longer does in the
  code either (the timer closes `Lost` at the deadline while the request waits), but the model
  cannot tell a slow request from a frozen process, so it keeps `held` until the client's next
  step: a conservative over-approximation.

**Why plain TLA+ rather than PlusCal.** The interesting part is how time interacts with the
clients: the clock may only advance when every running client has finished its operation and no
running holder is past its lease. That is a global enabling condition on one action (`Tick`), and
it is awkward to express in PlusCal. The client steps are a small state machine, so they read
fine as one action per S3 request, each with a comment naming the code path.

**Left out on purpose:**
- `release --force` and `renew --force`: by design they ignore the owner and would trivially
  break `NoStaleDelete` and `MutualExclusion`.
- Locks with no TTL (`ttl_seconds = 0`) never expire, so takeover cannot happen.
- Clock drift (a skew that changes over time), clocks that go backwards, and a client restarting
  after a crash (a restarted process is a new client with a new owner name).
- Transient S3 errors. A failed renew is modelled only as `ErrRenewRace`, and the SDK's
  `ttl/3` renewal cadence is not modelled: a holder may renew at any tick, or not at all.

## Properties and results

The bounds are 3 clients and TTL 2 (3 in `MutexSafe` and `MutexMargin`). The clock runs to 5,
or to 8 in `MutexSafe` and `MutexMargin`. Skew is 0..1 and freezes total at most 2 ticks. TLC
v1.8.0 runs on 8 cores; times are from a laptop.

| Config | Checks | Result | Distinct states | Time |
|---|---|---|---|---|
| `Mutex` | `TypeOK`, `S3Safety`, `NoStaleDelete` (skew 1, freezes 2, crashes) | holds | 4,015,135 | ~40 s |
| `MutexSafe` | all four, with no freezes and no skew | holds | 1,931 | 1 s |
| `MutexMargin` | `MutualExclusion` with skew 1, freeze 1, margin 2 | holds | 390,320 | ~4 s |
| `MutexCaveat` | `MutualExclusion` with a freeze of 1 tick, no skew | **fails** (expected) | | <1 s |
| `MutexSkew` | `MutualExclusion` with skew 1, no freeze | **fails** (expected) | | <1 s |
| `MutexSharedOwner` | `NoStaleDelete` when two clients share an owner name | **fails** (expected) | | ~6 s |
| `MutexSanity` | `NoTakeover` (sanity check) | **fails** (expected) | | <1 s |

TLC's deadlock check is on in every config. The only state with nothing left to do is the end
(every client crashed and the clock stopped), and `Done` allows it explicitly.

### S3Safety (holds)

Every change to the object is a conditional request, and its condition is the state the client
had seen and based its decision on. A create happens only when S3 says there is no object. A
takeover, renew or delete goes against the very version (ETag) the client read, untouched since.
So no write is blind and no write is lost: of two clients acting on the same version, at most one
succeeds. Each decision also held for the version it replaced. A takeover replaced a lock that
had expired by the taker's clock, and a renew or delete touched only a lock in the client's own
owner name.

### NoStaleDelete (holds with unique owner names, fails without)

A renew or release only ever extends or deletes a lock the same client acquired, never a
successor's. This holds whenever owner names are unique, as they are for `dibs run` (which adds
`" (pid N)"`) and the SDK (which adds `" (pid N)"` and a random tag per lease). The `If-Match` on
the ETag read just before is what makes it hold: if a successor takes over between the release's
`GET` and its `DELETE`, the `DELETE` fails, the retry reads the successor's name, and the release
stops with a `HeldError`.

It **fails** when two clients share an owner name (`MutexSharedOwner`). The CLI's default owner
used to be the git email alone, so `dibs acquire` / `dibs renew` / `dibs release` from two
machines or two CI jobs shared one name. Since v0.3.22 (#21) the default adds the machine's
hostname, so that case is fixed; the protocol limit remains for an explicit `-o OWNER` shared by
two machines or jobs. Shortest counterexample, TTL 2, with B's clock one tick ahead of A's:

1. A acquires the lock at time 0, under the shared name.
2. At time 2, A's clock reaches its deadline (0 + 2): A stops believing it holds the lock and
   starts releasing it.
3. B (clock at 3) sees age 3 > 2, takes the lock over and believes it holds it.
4. A's release reads the lock, finds its own name on it, and deletes B's lock. B still believes
   it holds a lock that is gone, and anyone may now create it.

A renewal in A's place (one started before A's deadline, with skew or a freeze) renews B's lock
the same way, setting `acquired_at` back by A's slower clock. This is `Store.Renew` /
`Store.Release` comparing `cur.Owner != owner`: with a shared name the owner check cannot tell
the clients apart, and the ETag cannot either, because A read the ETag after B's takeover.

### MutualExclusion (fails: the README Caveat)

"At most one client believes it holds the lock" does not hold. Shortest counterexamples:

- **Freeze** (`MutexCaveat`, no skew, TTL 2): A acquires at time 0. At time 2 its deadline
  arrives, and A freezes for one tick before it can act on it. At time 3 B sees the lease expired
  (age 3 > 2) and takes it over. A wakes still believing it holds the lock: its deadline has
  passed, so the SDK closes `Lost` (and `dibs run` stops COMMAND) as soon as it runs again, but the
  protected work may act in the meantime.
- **Skew alone** (`MutexSkew`, no freeze, TTL 2): A (correct clock) acquires at time 0. At time 2
  A's clock reaches its deadline, but before A has acted on it, C, whose clock runs one tick ahead,
  reads 3, sees the lease expired and takes it over. For that moment both believe they hold the
  lock.

The weakest assumption under which it holds, found by sweeping skew, freeze and margin over 0..2
(TTL 3, clock to 6): `MutualExclusion` holds **exactly when `MaxSkew + MaxPause <= Margin`**. The
code has `Margin = 0`, so it holds only with no freezes and no skew (`MutexSafe`, which passes).
`MutexMargin` checks one case of the general rule: skew 1, freeze 1, margin 2. Re-run after the
belief was changed to the deadline the code now uses (v0.3.25, v0.3.28), the sweep gives the same
table: the freezes that still break it are those of a holder (between renewals, or during a
renewal, which the model cannot tell from a slow request). A freeze during an acquire alone no
longer does: with freezes allowed only during the acquire's requests (TTL 3, clock to 8, freeze 2,
no skew, no margin) `MutualExclusion` holds, where before the change it failed.

| Margin | holds for (skew, freeze) |
|---|---|
| 0 | (0, 0) |
| 1 | (0, 0), (0, 1), (1, 0) |
| 2 | every pair with skew + freeze <= 2 |

In plain words: a holder is safe for as long as its own clock is not behind a contender's and it
never freezes. More generally, if it stopped trusting its lease `M` seconds early, it would be
safe as long as clock skew plus the longest freeze of the holder stays under `M`.

### NoTakeover (sanity, expected to fail)

This check makes sure the model is not vacuous. With no freezes or skew, a client still takes
over a crashed holder's lock: A acquires at 0 and crashes at 2, and at 3 B sees the lease expired
and takes it over. So the configs that pass do not pass because nothing ever happens.

## Replaying behaviours against the code

TLC checks the spec, but nothing so far checks that the code does what the spec says. So TLC
also writes behaviours of the spec (sequences of steps, each with what it expects), and
`TestSpecTraces` in `internal/lock` replays each one against the real `lock.Store` on an
in-memory S3 (`s3test`), failing at the first step where the code disagrees. A change to the
code that breaks the protocol fails `make test` there, with the behaviour and the step.

```sh
make spec-traces   # regenerate the committed behaviours (internal/lock/testdata/spectraces/)
make spec-replay   # replay a fresh random batch; SEED=n repeats one (CI: a new seed each run)
```

### How TLC writes them

`MutexTrace.tla` extends `Mutex` and only watches: `TraceNext` is `Next` with each step also
appended to a history variable `hist`, as a record of the action, the client, the S3 request,
the outcome and the object left behind. `Mutex.tla` and the check configs are unchanged, so
`make tla` checks exactly what it did before. Writing uses only what ships in
`tla2tools.jar` v1.8.0: the `Json` module's `ndJsonSerialize` (a Java override in the jar) and
`TLCGet("stats").traces`. No CommunityModules are needed. (TLC's own
`-simulate file=...` writes each behaviour as a TLA+ module rather than data, and ignores
`ALIAS`; `-dumpTrace json` writes only a counterexample.)

- **Random behaviours** (`spec/traces.sh`, `MutexTrace.cfg` and `MutexTraceTwins.cfg`): TLC
  in simulation mode, `-simulate num=N -seed S -depth 1000 -deadlock -workers 1`. A behaviour
  ends after `MaxSteps` steps or when nothing can happen; the invariant `Emit` (always true)
  then writes it to `behaviour-<n>.ndjson`. One worker makes a seed's output reproducible. The
  bounds are `Mutex.cfg`'s, with the clock running to 8 and at most one crash. To spend the
  steps on contention rather than on noise, random behaviours are shaped (`Shape` in the
  module, only narrowing the choices): at most 3 freezes, a client that found the lock held
  waits for the clock to move before polling again, and a holder keeps the lock for at least a
  tick before releasing. `MutexTraceTwins.cfg` gives two clients one owner name, which makes
  them renew and delete each other's locks.
- **Shortest behaviours to rare steps** (`MutexTraceFind.cfg`, `make spec-traces` only): some
  outcomes need an unlikely interleaving (`ErrReleaseRace` needs the lock to change under two
  delete attempts in a row) and random behaviours almost never reach them. For each step in
  `traces.sh`'s `targets`, TLC model-checks breadth first with `VIEW TraceView` (the spec's
  variables, plus whether the target was reached, so `hist` does not multiply the states), and
  the invariant `Find` writes the first behaviour that reaches it, a shortest one, then fails
  to stop TLC. `MutexTraceFindFreeze.cfg` (unique names, one freeze) is used for a renewal
  that finds another owner's lock (`RenGet held`): now that a holder renews only before its
  deadline, that takes a holder frozen in the middle of a renewal.

### Format

One file per behaviour, one JSON object per line. The first line holds the constants:
`{"ttl":2,"clients":{"c1":"c1","c2":"shared",...},"skew":{...},"max_time":8}`, where
`clients` maps each client to the owner name it writes. Then one line per step:

| Field | On | Meaning |
|---|---|---|
| `step`, `act` | every step | Step number and action: `Tick`, `Crash`, `Pause`, `Resume`, `BeginAcquire`, `Create`, `AcqGet`, `Take`, `BeginRenew`, `RenGet`, `RenPut`, `BeginRelease`, `RelGet`, `RelDel`. |
| `now` | `Tick` | The global clock after the tick. |
| `client`, `clock` | client steps | The client, and its clock's reading (`now` plus its skew). |
| `acq` | `BeginAcquire`, PUTs | `acquired_at` of the lock built, or written by the PUT. |
| `owner` | PUTs | The owner name written. |
| `req` | requests | `PUT If-None-Match`, `GET`, `PUT If-Match` or `DELETE If-Match`. |
| `fresh` | requests | Whether the ETag the client read is still the object's (what an `If-Match` depends on). |
| `out` | requests | What the Go call returns, once this request ends it: `ok`, `race` (`ErrRace`), `held` (`*HeldError`), `not_held` (`ErrNotHeld`), `renew_race`, `release_race`, `no_such_key` (a renew's `PUT If-Match` on a deleted lock). `continue` while the call has more requests to make. |
| `s3` | requests | The object after the step: `{"exists","owner","acq"}`. |

### How the Go test replays them

The spec splits each Go call into its S3 requests, and other clients' steps fall between
them; that interleaving is the point. `Store` has no exported per-request methods, so the
replay drives the real calls (`TryAcquire`, `Renew`, `Release`) and controls their requests
instead: each client's `s3.Client` gets an HTTP client that holds every request until the
replay forwards it to S3 at the step the spec takes it. A behaviour gets a fresh `s3test`
server, and each client its own `Store` and fake clock, set to the step's `clock`.

| Spec step | Go |
|---|---|
| `BeginAcquire` | Builds `lock.Lock{owner, acquired_at = acq, ttl}`, as the CLI and SDK do. |
| `Create` | Starts `TryAcquire(lock)`; its `PUT If-None-Match` goes through. |
| `AcqGet`, `Take` | The same call's `GET`, then its takeover `PUT If-Match`. |
| `BeginRenew` | Nothing (the SDK decides to renew). |
| `RenGet`, `RenPut` | `Renew(owner, 0, false)`: its `GET`, then its `PUT If-Match`. |
| `BeginRelease` | Nothing. |
| `RelGet`, `RelDel` | `Release(owner, false)`: its `GET`, then its `DELETE If-Match`, and again on a retry. |
| `Crash` | The call in progress, if any, gets an error for its pending request and ends. |
| `Pause`, `Resume`, `Tick` | Nothing: a frozen client's call waits at its gate, and every step carries its clock. |

An answer from S3 reaches the call at the client's next step, not at once, so what the code
does with it happens at that step's clock reading. This matters for a renew: the code reads
the clock for the new `acquired_at` between its `GET` and its `PUT`, and the spec at the
`PUT`. (A real schedule: the `GET`'s answer was slow.) When the spec says the call ends at a
step, the answer is delivered then and the call must return.

At each request step the test checks, and fails with the file, the step and the steps leading
to it if any differ:
- that the call sends the request the spec takes (method and condition), and not some other
  request, or none;
- for an `If-Match`, that S3's current ETag matches the one sent exactly when `fresh` says so;
- the call's result against `out` (and that a takeover returns the lock it replaced);
- the object in S3 against `s3`.

Model-only state (`held`, `last`, freezes, `Margin`) has no counterpart in `lock.Store` and is
not checked; neither is the SDK's lease logic. `TestSpecTracesCoverOutcomes` checks that the
committed corpus reaches every outcome above, so a regenerated corpus cannot quietly lose one.

**Whole-second clocks and ETags.** The spec assumes every successful write gives the object a
new ETag. S3's ETag is the MD5 of the body, so it does only because the code never writes the
same body twice: `acquired_at` has nanoseconds. The replay's clocks tick in whole seconds, and
with two clients sharing an owner name a client can delete a lock and write an identical one
back within a tick; the old ETag then matches again and a stale `DELETE If-Match` succeeds
where the spec says it fails. (Found by the replay; see below.) The replay's `s3test` is
therefore told to give every write a new ETag (`UniqueETags`), as real clocks do in effect.

## Things in the code this surfaced

- **Fixed in v0.3.24 (#22).** `dibs run` never stopped the command when the lease was lost.
  `renewLoop` logged "lease renewal failed" and carried on, so the command kept running even
  after a renew had seen another owner's lock.
- **Fixed in v0.3.25 (#24).** The SDK's own deadline was later than the lease. `newLease` started
  `last` after `TryAcquire` returned, and a renewal set it after `Renew` returned. The lock's
  `acquired_at` is read before the request: before the create `PUT`, and reused for the takeover
  after a `GET` and a second `PUT`. So the holder trusted its lease for one request latency (more
  on a takeover) after others could take it over. The lease now times itself from the
  `acquired_at` it wrote, and the model's `last` with it.
- **Fixed in v0.3.25 (#24) for the SDK and v0.3.28 (#28) for `dibs run`.** The lease was checked
  only on the `ttl/3` renewal ticks, so after transient failures `Lost` could close (or `dibs run`
  stop COMMAND) up to `ttl/3` after the lease ran out. Both now wake at the deadline, even while a
  renewal is waiting for S3, as the model has it.
- **Fixed in v0.3.22 (#21) for the CLI default.** Two machines run by one person shared the
  default owner name (see `NoStaleDelete`); the default now includes the hostname. Two clients
  given the same explicit `-o OWNER` still share one name, and the protocol cannot tell them apart.
- With a shared owner name, a renew by the holder with the slower clock moves `acquired_at`
  backwards, shortening the successor's lease (see `NoStaleDelete`).
- The `If-Match` checks rely on every lock body being new. S3's ETag is the MD5 of the body,
  so a write of a body identical to an earlier version (same owner name, same `acquired_at` to
  the nanosecond) brings that version's ETag back, and a client still holding it can delete or
  overwrite the new lock. The code makes this practically impossible with nanosecond
  `acquired_at` values; a coarse clock with shared owner names would not. The spec models
  ETags as always new, which the replay found against whole-second clocks.

# The semaphore, in TLA+

`Semaphore.tla` specifies the dibs semaphore (`internal/lock/semaphore.go`): N slots, each an
ordinary dibs lock at `KEY/slot-0` … `KEY/slot-(N-1)`, taken by `Semaphore.TryAcquire` and then
renewed and released by the SDK lease (`pkg/dibs/semaphore.go`, `pkg/dibs/lease.go`) on the one
slot it won. It is written like `Mutex.tla`, with the same conventions (atomic conditional S3
requests, `fresh[c]` instead of ETags, fixed per-client skew, freezes within a `MaxPause` budget,
crashes, the `Tick` enabling condition, beliefs `held[c]`, `Margin`), and is checked by the same
`check.sh` under each `Semaphore*.cfg`. It does not share a module with `Mutex.tla`: the per-slot
store and the pass over the slots change nearly every action, so the two specs stand alone and
read alike.

## What is modelled

- **S3**: one object per slot key. Each slot behaves exactly like the mutex's object; a write to
  one slot makes only that slot's ETags stale.
- **Acquire** is one pass of `Semaphore.TryAcquire`: the caller builds one lock with
  `acquired_at = now` (`Semaphore.try`, or the CLI's `acquire` loop), picks a random start slot,
  and tries each slot in turn with `Store.TryAcquire` (create, `GET` and expiry check, takeover),
  stopping at the first win. A `HeldError` or `ErrRace` on a slot moves on to the next slot with
  the same lock, so a freeze mid-pass makes the later slots' `acquired_at` older. After the last
  slot the pass returns `ErrRace` (retry at once) or `*FullError` (poll); the model has no poll
  timer, so both send the client back to try again.
- **Renew and release** are the mutex's, on the slot won: the SDK lease holds that slot's
  `Store`, so it never calls `Semaphore.Find`.
- **Belief**: as the SDK lease (since #24) has it, a lease's deadline is `acquired_at + TTL` on the
  holder's clock (the Store's clock), where `acquired_at` is the value the holder wrote: the
  pass's lock on acquire, `s.Now()` on renew. So `last[c]` is that `acquired_at`, not the time the
  response arrived, and `Lost` closes exactly at the deadline. Once it has closed it stays closed:
  a holder renews only before its deadline, a renew that lands after it does not revive the
  lease, and a pass that wins a slot already past its deadline releases it at once. As in the
  mutex, `held[c]` is cleared only by a step of `c`: protected work that checked `Lost` and then
  froze may still act when it wakes.
- **Lost replies** (`MaxLost`): an acquire `PUT` (create or takeover) that lands but whose reply
  is lost, so the AWS SDK's default retryer sends it again (a reset connection, a timeout, a 500).
  The retried create gets `PreconditionFailed` (the object is there now: the client's own), and
  the retried takeover gets `PreconditionFailed` too (the ETag changed: the client's own write).
  `Store.TryAcquire` counts the attempts of its `PUT`; when it was sent more than once, it reads
  the slot and takes a lock that is exactly the one it wrote (same owner, `acquired_at` and TTL)
  as won (states `acqgetlost` and `takeget`).
- **Disagreeing on N** (`Wide`): clients in `Wide` use N + 1 slots.
- **Crashes** can be turned off (`Crashes = FALSE`) for the liveness checks.

**Left out on purpose**, beyond the mutex's list (force release and renew, locks with no TTL,
clock drift, transient errors other than lost acquire replies, the `ttl/3` renewal cadence,
`dibs run`'s renewal loop):
- Shared owner names. The mutex spec already shows what they break, slot by slot (`NoStaleDelete`);
  here every client's name is unique, as the SDK makes it.
- `Semaphore.Find`, used only by the CLI's `release --slots` and `renew --slots` (see below), and
  `Held`/`status`, which only read.
- Lost replies on renew and release. Those requests run on a slot already held, exactly as in the
  mutex.
- Replaying behaviours against the code: only the mutex spec writes traces (`MutexTrace.tla`) so
  far.

## Properties and results

The bounds are N = 2 slots and 3 clients (2 in `SemaphoreStarve`). TTL is 2 (3 in
`SemaphoreSafe` and `SemaphoreMargin`). The clock runs to 4, or to 5 in `SemaphoreCaveat` and
`SemaphoreSkew`, 6 with TTL 3, and 3 in the liveness checks. Skew is 0..1 and freezes total at
most 1 tick. TLC v1.8.0 on 10 cores; times are from a laptop.

| Config | Checks | Result | Distinct states | Time |
|---|---|---|---|---|
| `Semaphore` | `TypeOK`, `AtMostN`, `NoDoubleSlot`, `S3Safety`, `NoStaleDelete` (skew 1, freeze 1, crashes) | holds | 9,185,323 | ~60 s |
| `SemaphoreSafe` | all of those and `BeliefAtMostN`, with no freezes and no skew | holds | 34,524 | 1 s |
| `SemaphoreMargin` | `BeliefAtMostN` with skew 1, freeze 1, margin 2 | holds | 6,235,892 | ~33 s |
| `SemaphoreLive` | `Progress` (liveness, no crashes) | holds | 33,084 | 2 s |
| `SemaphoreCaveat` | `BeliefAtMostN` with a freeze of 1 tick, no skew | **fails** (expected) | | 2 s |
| `SemaphoreSkew` | `BeliefAtMostN` with skew 1, no freeze | **fails** (expected) | | 1 s |
| `SemaphoreLostReply` | `TypeOK`, `AtMostN`, `NoDoubleSlot`, `BeliefAtMostN`, `S3Safety`, `NoStaleDelete` with one lost acquire reply, no freezes, no skew | holds | 32,598 | 1 s |
| `SemaphoreWide` | `AtMostN` when one client uses N + 1 slots | **fails** (expected) | | <1 s |
| `SemaphoreStarve` | `NoStarvation` (liveness, 2 clients) | **fails** (expected) | | 1 s |
| `SemaphoreSanity` | `NoTakeover` (sanity check) | **fails** (expected) | | 1 s |
| `SemaphoreFull` | `NeverFull` (sanity check) | **fails** (expected) | | <1 s |

Checked once, not in CI (too slow): with one lost acquire reply, skew 1 and freeze 1, `TypeOK`,
`AtMostN`, `NoDoubleSlot`, `S3Safety` and `NoStaleDelete` hold (21,773,404 distinct states,
~3 min, with the fix).

The liveness configs use `FairSpec` (weak fairness on each client's protocol steps and on the
clock) and no `SYMMETRY`, which TLC cannot use soundly for liveness.

### S3Safety and NoStaleDelete (hold)

The mutex's properties, per slot: every change to a slot's object is a conditional request whose
condition is what its client had seen (and it touches no other slot), and a renew or release only
ever extends or deletes a lock the same client acquired. They hold with crashes, skew and freezes
(`Semaphore`), and also with a lost acquire reply (checked once; see above).

### AtMostN (holds, by construction)

At most N slot objects are live (not expired by global time) at once. This holds because there
are only N keys: each slot is a lock, and a lock has at most one object. TLC confirms it with
crashes, skew and freezes, but the property is only as strong as the assumption behind it, that
every caller uses the same N. `SemaphoreWide` shows the failure the code's comment warns about:
a client that uses N + 1 slots finds `slot-2` free and is the third live holder.

### NoDoubleSlot (holds; failed with lost replies before the fix)

A running client never has locks in two slots. A pass stops at its first win, the SDK lease
renews and releases exactly the slot it won, and a client releases (or loses to a takeover) the
slot it had before it starts another pass. It holds in every config, `SemaphoreLostReply`
included.

It **failed** when an acquire reply was lost (`SemaphoreLostReply`, no skew, no freezes), until
the fix described below. Shortest counterexample against the code before the fix:

1. Client A's pass starts at slot 1 and its create `PUT` lands, but the reply is lost
   (`lock.go:128`). The AWS SDK's retryer sends the `PUT` again; it gets `PreconditionFailed`,
   because A's own object is there now.
2. `Store.TryAcquire` reads slot 1 (`lock.go:137`), sees a live lock (A's own) and returns a
   `HeldError` (`lock.go:146-147`).
3. `Semaphore.TryAcquire` records the "holder" and moves on (`semaphore.go:100-101`), creates
   slot 0 and returns it (`semaphore.go:98-99`).

A now has locks in two slots. Its lease renews and releases slot 0 only, so slot 1 stays in A's
name, unrenewed, until its lease runs out: one slot fewer for everyone, for up to a TTL (for
good if the lock has no TTL, as with `dibs acquire --slots N` without `--ttl`). A takeover whose
reply is lost does the same: the retry gets `PreconditionFailed`, which is `ErrRace`, and the
pass moves on.

**Fixed** (`SemaphoreLostReply` now holds, and `check.sh` expects it to): `Store.TryAcquire`
counts the attempts of each `PUT`. When a create or takeover `PUT` that was sent more than once
fails, it reads the slot, and if the object there is exactly the lock it wrote (same owner, same
`acquired_at` to the nanosecond, same TTL) it takes the slot as won (for a takeover, returning
the expired lock it replaced). A `PUT` sent only once that fails never landed, so an identical lock
then is someone else's (a client sharing the owner name, with the same `acquired_at`) and is
still reported as held. Regression tests: `internal/lock/lost_reply_test.go` and
`pkg/dibs/lost_reply_test.go`, which lose the reply in an HTTP transport in front of the fake S3
so the SDK's own retryer sends the `PUT` again. Without the `Mine` check in `AcqGet` and
`TakeGet`, TLC still finds the counterexample above.

### BeliefAtMostN (fails: the Caveat)

"At most N clients believe they hold a slot" does not hold, for the same reasons as the mutex's
`MutualExclusion`. Shortest counterexamples:

- **Freeze** (`SemaphoreCaveat`, no skew, TTL 2): A wins slot 0 at time 1, so its deadline is
  time 3. At time 3 it freezes before it can stop. At time 4 B wins slot 1, and C sees slot 0
  expired (age 3 > 2) and takes it over. A wakes still believing it holds slot 0: three
  believers, two slots.
- **Skew alone** (`SemaphoreSkew`, no freeze, TTL 2): A wins slot 0 at time 1, and C's clock runs
  one tick ahead. At time 3 A's clock reaches its deadline, but before A stops, B wins slot 1
  and C, whose clock reads 4, sees slot 0 expired and takes it over.

The weakest assumption under which it holds, found by sweeping skew, freeze and margin over 0..2
(TTL 3, clock to 6, 3 clients, N = 2, crashes off to keep it quick), is the mutex's rule:
**`MaxSkew + MaxPause <= Margin`**. The code has `Margin = 0`, so it holds only with no freezes
and no skew (`SemaphoreSafe`). `SemaphoreMargin` checks skew 1, freeze 1, margin 2, with crashes
on.

| Margin | holds for (skew, freeze) |
|---|---|
| 0 | (0, 0) |
| 1 | (0, 0), (0, 1), (1, 0) |
| 2 | every pair with skew + freeze <= 2 |

Measuring the deadline from `acquired_at` (the SDK since #24) removes one cause of the
mutex's Caveat, request latency before the lease starts, but not the rule: a holder can still
freeze at its deadline, and a contender's clock can still run ahead.

### Liveness

- `Progress` (holds, `SemaphoreLive`): with no crashes, clients that keep trying and holders that
  eventually renew or release, someone always gets a slot again. Passes cannot livelock: of two
  clients racing for a slot, one wins.
- `NoStarvation` (fails, `SemaphoreStarve`): a particular client is not guaranteed a slot, even
  with two clients and two slots, so that a slot is always free for it. B keeps beating A to the
  slot A is about to try: A's create fails because B just took the slot, B releases it, A's
  `GET` finds it gone (`ErrRace`) and moves on, and B does the same on the next slot. The pass
  ends in `ErrRace`, A tries again at once, and the cycle repeats forever. Nothing in the code
  queues waiters and a pass over the slots is not atomic. This needs B to win every race, so in
  practice the random start slot and the other clients' timing make it vanishingly unlikely; it
  is a fairness limit, not a safety one.

### NoTakeover and NeverFull (sanity, expected to fail)

With no freezes or skew a client still takes over a crashed holder's slot (`SemaphoreSanity`),
and both slots are held at once (`SemaphoreFull`). So the configs that pass do not pass because
nothing ever happens.

## Things in the code this surfaced

- **A lost acquire reply left an orphan slot** (`NoDoubleSlot`, above). **Fixed in v0.3.36 (#33).**
  Before the fix the caller ended up with two slots and renewed one. `FullError.Holders` and the
  SDK's `HeldError.Owners` could then name the caller itself. The CLI's `release --slots` and
  `renew --slots` find the slot by owner name (`Semaphore.Find`, the lowest-numbered match), so
  they could release or renew the orphan rather than the slot `acquire` reported. The mutex had
  the same step: the retried create read the caller's own lock and reported it held by the
  caller, which then waited for its own lease to run out (for ever with no TTL). The fix is in
  `Store.TryAcquire`, so it covers both (see `NoDoubleSlot` above).
- **No fairness** (`NoStarvation`, above). `ErrRace` sends the caller straight into another pass
  with no jitter, and a pass that loses every slot to the same client is reported as `ErrRace` or
  as "all N slots are held" even when at most one slot was held at any one time.
- **AtMostN rests on every caller agreeing on N**; nothing in S3 records it (`SemaphoreWide`).
