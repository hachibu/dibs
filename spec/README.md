# The mutex, in TLA+

`Mutex.tla` is a TLA+ specification of the dibs mutex: the protocol in `internal/lock/lock.go`
(`TryAcquire`, `Renew`, `Release`) run by several clients against one S3 object, with the SDK
lease (`pkg/dibs/lease.go`) deciding when a client stops believing it holds the lock. TLC checks
it under each `*.cfg`. The semaphore is not specified yet.

```sh
make tla   # downloads the pinned tla2tools.jar into .tla/, then runs spec/check.sh
```

`make tla` needs Java 11 or later. CI runs it in the `tla` workflow. `check.sh` runs TLC on every
config and checks the outcome. The "should pass" configs must pass. The others must fail with
exactly the expected violation, so a change that makes one pass, or fail in a different way,
fails the build.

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
- **Belief**: `held[c]` is the SDK's `Lease.Lost` not yet being closed, i.e. the protected work
  may still be running. A holder gives up when its own clock says `now - last >= TTL`, where
  `last` is when its last acquire or renew succeeded (`keepAlive`). `Margin` lets a holder give up
  that many ticks early. The code has no margin, so every config but `MutexMargin` uses 0.
- **Time**: a discrete global clock `now`. Each client reads `now + skew[c]`, with a fixed skew
  in `0..MaxSkew`, so two clients' clocks differ by at most `MaxSkew`. A lease has expired once
  `clock - acquired_at > TTL` (`Lock.ExpiredAt`). A client that is running finishes each operation
  within the tick it started it in, and a holder that is running renews or gives up before its own
  clock passes its lease. The clock cannot advance until they have done so.
- **Freezes**: a client may freeze (take no steps while time passes), for at most `MaxPause` ticks
  in total. A freeze covers a GC pause, a suspended laptop, or a slow S3 request. It can happen
  anywhere: between reading the clock and the `PUT`, between a `GET` and its conditional write, or
  while holding the lock.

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
- `dibs run`'s own renewal loop. Unlike the SDK, it never stops the command (see below).

## Properties and results

The bounds are 3 clients and TTL 2 (3 in `MutexSafe` and `MutexMargin`). The clock runs to 5,
or to 8 in `MutexSafe` and `MutexMargin`. Skew is 0..1 and freezes total at most 2 ticks. TLC
v1.8.0 runs on 8 cores; times are from a laptop.

| Config | Checks | Result | Distinct states | Time |
|---|---|---|---|---|
| `Mutex` | `TypeOK`, `S3Safety`, `NoStaleDelete` (skew 1, freezes 2, crashes) | holds | 6,636,697 | ~35 s |
| `MutexSafe` | all four, with no freezes and no skew | holds | 2,051 | <1 s |
| `MutexMargin` | `MutualExclusion` with skew 1, freeze 1, margin 2 | holds | 502,888 | ~2 s |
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
is the git email, so `dibs acquire` / `dibs renew` / `dibs release` from two machines or two CI
jobs share one name. Shortest counterexample, TTL 2, with B's clock one tick ahead of A's:

1. A acquires the lock at time 0, under the shared name.
2. At time 2, by A's clock the lease is not over yet (age 2 is not more than 2), and A starts a
   renewal.
3. B (clock at 3) sees age 3 > 2, takes the lock over and believes it holds it.
4. A's renew reads the lock, finds its own name on it, and renews B's lock (setting
   `acquired_at` back to 2, by A's slower clock). Neither A nor B notices: both believe they hold
   the lock.

A release in A's place deletes B's lock the same way. This is `Store.Renew` / `Store.Release`
comparing `cur.Owner != owner`: with a shared name the owner check cannot tell the clients
apart, and the ETag cannot either, because A read the ETag after B's takeover.

### MutualExclusion (fails: the README Caveat)

"At most one client believes it holds the lock" does not hold. Shortest counterexamples:

- **Freeze** (`MutexCaveat`, no skew, TTL 2): A acquires at time 2. At time 4 its lease has one
  instant left, and A freezes for one tick before it can renew. At time 5 B sees the lease expired
  (age 3 > 2) and takes it over. A wakes still believing it holds the lock. The SDK only notices on
  its next renewal, and the protected work may run in the meantime.
- **Skew alone** (`MutexSkew`, no freeze, TTL 2): A (correct clock) acquires at time 0. At time 2
  its own clock says the lease has not run out (2 is not more than 2), but C's clock runs one tick
  ahead, reads 3, sees the lease expired and takes it over. For that moment both believe they hold
  the lock.

The weakest assumption under which it holds, found by sweeping skew, freeze and margin over 0..2
(TTL 3, clock to 6): `MutualExclusion` holds **exactly when `MaxSkew + MaxPause <= Margin`**. The
code has `Margin = 0`, so it holds only with no freezes and no skew (`MutexSafe`, which passes).
`MutexMargin` checks one case of the general rule: skew 1, freeze 1, margin 2.

| Margin | holds for (skew, freeze) |
|---|---|
| 0 | (0, 0) |
| 1 | (0, 0), (0, 1), (1, 0) |
| 2 | every pair with skew + freeze <= 2 |

In plain words: a holder is safe for as long as its own clock is not behind a contender's and it
never freezes. More generally, if it stopped trusting its lease `M` seconds early, it would be
safe as long as clock skew plus the longest freeze (a slow request counts) stays under `M`.

### NoTakeover (sanity, expected to fail)

This check makes sure the model is not vacuous. With no freezes or skew, a client still takes
over a crashed holder's lock: A acquires at 0 and crashes at 2, and at 3 B sees the lease expired
and takes it over. So the configs that pass do not pass because nothing ever happens.

## Things in the code this surfaced

- `dibs run` never stops the command when the lease is lost. `renewLoop` logs
  "lease renewal failed" and carries on, so the command keeps running even after a renew has seen
  another owner's lock.
- The SDK's own deadline is later than the lease. `newLease` starts `last` after `TryAcquire`
  returns, and a renewal sets it after `Renew` returns. The lock's `acquired_at` is read before
  the request: before the create `PUT`, and reused for the takeover after a `GET` and a second
  `PUT`. So the holder trusts its lease for one request latency (more on a takeover) after others
  may take it over. In the model that latency is a freeze, and with `Margin = 0` any freeze breaks
  `MutualExclusion`.
- `keepAlive` only checks `time.Since(last) >= ttl` on its `ttl/3` ticks, after a failed renewal.
  After transient failures, `Lost` can close up to `ttl/3` after the lease ran out. This is not
  modelled: in the model a holder gives up exactly at its deadline.
- With a shared owner name, a renew by the holder with the slower clock moves `acquired_at`
  backwards, shortening the successor's lease (see `NoStaleDelete`).
