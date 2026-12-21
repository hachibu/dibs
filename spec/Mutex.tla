------------------------------- MODULE Mutex -------------------------------
(***************************************************************************)
(* The dibs mutex: one S3 object per key, taken, renewed and released     *)
(* with conditional writes. spec/README.md says what is modelled and why. *)
(*                                                                         *)
(* Each client action is one S3 request of internal/lock/lock.go, plus    *)
(* the local decision the code makes on its answer, and is atomic, like   *)
(* an S3 request. The SDK's lease (pkg/dibs/lease.go) and `dibs run`     *)
(* (internal/cli/run.go) decide when a client stops believing it holds   *)
(* the lock; they agree on when.                                           *)
(***************************************************************************)
EXTENDS Integers, TLC

CONSTANTS
    Clients,    \* the clients (model values)
    Twins,      \* clients that share one owner name; {} when names are unique
    TTL,        \* lease length, in ticks
    MaxTime,    \* the global clock stops here
    MaxSkew,    \* a client's clock reads now + skew, with skew in 0..MaxSkew
    MaxPause,   \* ticks each client may spend frozen, in total
    Margin      \* how many ticks early a holder stops trusting its lease (code: 0)

ASSUME /\ Twins \subseteq Clients
       /\ TTL \in Nat \ {0}
       /\ {MaxTime, MaxSkew, MaxPause, Margin} \subseteq Nat
       /\ Margin < TTL

\* The owner name a client writes into the lock. `dibs run` and the SDK make
\* it unique (" (pid N)", plus a random tag per SDK lease); two shells running
\* plain `dibs acquire` / `dibs release` under one name do not.
Owner(c) == IF c \in Twins THEN "shared" ELSE c

\* Clients are interchangeable when every owner name is unique.
Sym == Permutations(Clients)

VARIABLES
    now,        \* global time
    skew,       \* skew[c]: how far ahead of global time c's clock runs
    store,      \* the S3 object at the key
    pc,         \* where each client is in its current operation
    lk,         \* lk[c]: acquired_at of the lock c is trying to create or take over
    fresh,      \* fresh[c]: the ETag c last read is still the object's ETag
    last,       \* last[c]: acquired_at of c's last successful acquire or renew
    held,       \* held[c]: c believes it holds the lock (Lease.Lost not closed)
    tries,      \* tries[c]: failed deletes in this release (Release makes 2)
    paused,     \* paused[c]: c is frozen and takes no steps
    pauseLeft   \* pauseLeft[c]: ticks c may still spend frozen

vars == <<now, skew, store, pc, lk, fresh, last, held, tries, paused, pauseLeft>>

(* The object. Its ETag is not stored: S3 gives every successful write a  *)
(* new ETag, so a client's If-Match succeeds exactly when nothing was      *)
(* written or deleted since its GET, which is what fresh[c] tracks.        *)
(* `by` and `w` are ghost fields, not in S3, read only by the properties: *)
(* the client whose acquire wrote this lock (a renew keeps it), and the    *)
(* client that wrote this version.                                         *)
Absent == [exists |-> FALSE, owner |-> "none", acq |-> 0, by |-> "none", w |-> "none"]

LocalNow(c) == now + skew[c]

\* Lock.ExpiredAt: a lease has run out once its age exceeds the TTL.
Expired(l, t) == t - l.acq > TTL

\* The lease's deadline is acquired_at + TTL on the holder's clock (the
\* Store's clock): the deadline other clients go by. `last` is the acquired_at
\* the holder wrote, read before the request that wrote it, and Lost closes
\* exactly at the deadline, even while a renewal is waiting for S3 (the SDK's
\* keepAlive since v0.3.25, `dibs run`'s renewLoop since v0.3.28). Margin > 0
\* models a holder that gives up that many ticks early (the code does not).
BeliefOver(c) == LocalNow(c) - last[c] >= TTL - Margin

States == {"idle", "create", "acqget", "take",
           "held", "renget", "renput", "relget", "reldel", "dead"}

TypeOK ==
    /\ now \in 0..MaxTime
    /\ skew \in [Clients -> 0..MaxSkew]
    /\ store \in [exists : BOOLEAN, owner : {"none", "shared"} \cup Clients,
                  acq : 0..(MaxTime + MaxSkew), by : {"none"} \cup Clients,
                  w : {"none"} \cup Clients]
    /\ pc \in [Clients -> States]
    /\ lk \in [Clients -> 0..(MaxTime + MaxSkew)]
    /\ fresh \in [Clients -> BOOLEAN]
    /\ last \in [Clients -> 0..(MaxTime + MaxSkew)]
    /\ held \in [Clients -> BOOLEAN]
    /\ tries \in [Clients -> 0..1]
    /\ paused \in [Clients -> BOOLEAN]
    /\ pauseLeft \in [Clients -> 0..MaxPause]
    /\ \A c \in Clients : held[c] <=> pc[c] \in {"held", "renget", "renput"}

Init ==
    /\ now = 0
    /\ skew \in [Clients -> 0..MaxSkew]
    /\ store = Absent
    /\ pc = [c \in Clients |-> "idle"]
    /\ lk = [c \in Clients |-> 0]
    /\ fresh = [c \in Clients |-> FALSE]
    /\ last = [c \in Clients |-> 0]
    /\ held = [c \in Clients |-> FALSE]
    /\ tries = [c \in Clients |-> 0]
    /\ paused = [c \in Clients |-> FALSE]
    /\ pauseLeft = [c \in Clients |-> MaxPause]

(* Local state a client no longer needs is reset, so that states that     *)
(* differ only in leftovers are not explored twice.                       *)

Goto(c, p) == pc' = [pc EXCEPT ![c] = p]

Forget(c) ==
    /\ lk' = [lk EXCEPT ![c] = 0]
    /\ fresh' = [fresh EXCEPT ![c] = FALSE]
    /\ tries' = [tries EXCEPT ![c] = 0]

\* Back to the start: the operation is over (an acquirer polls again).
Idle(c) ==
    /\ Goto(c, "idle")
    /\ Forget(c)

\* A GET: c now knows the current ETag.
Read(c) == fresh' = [fresh EXCEPT ![c] = TRUE]

\* A successful PUT by c: a new version with a new ETag, so every ETag read
\* before it is stale.
Put(c, owner, acq, by) ==
    /\ store' = [exists |-> TRUE, owner |-> owner, acq |-> acq, by |-> by, w |-> c]
    /\ fresh' = [d \in Clients |-> FALSE]

\* c won the lock: TryAcquire returned nil and newLease (or `dibs run`'s
\* renewLoop) started, with its deadline at lk[c] + TTL, the acquired_at
\* just written. If a freeze during the acquire already took c past that
\* deadline, Lost closes at once and c releases.
Won(c) ==
    IF LocalNow(c) - lk[c] >= TTL - Margin
    THEN /\ Goto(c, "relget")
         /\ lk' = [lk EXCEPT ![c] = 0]
         /\ tries' = [tries EXCEPT ![c] = 0]
         /\ UNCHANGED <<last, held>>
    ELSE /\ held' = [held EXCEPT ![c] = TRUE]
         /\ last' = [last EXCEPT ![c] = lk[c]]
         /\ Goto(c, "held")
         /\ lk' = [lk EXCEPT ![c] = 0]
         /\ tries' = [tries EXCEPT ![c] = 0]

\* c stops believing it holds the lock and calls Lease.Release: its work is
\* done, its lease ran out (keepAlive's markLost), or a renew found it gone.
Lost(c) ==
    /\ held' = [held EXCEPT ![c] = FALSE]
    /\ last' = [last EXCEPT ![c] = 0]
    /\ Goto(c, "relget")
    /\ Forget(c)

----------------------------------------------------------------------------
(* Acquire. The `acquire --wait` loop (cli/commands.go) and Mutex.Acquire *)
(* build the lock with acquired_at = now and call Store.TryAcquire.       *)
(* ErrRace sends them straight back here, a HeldError after a poll.       *)

BeginAcquire(c) ==
    /\ pc[c] = "idle"
    /\ lk' = [lk EXCEPT ![c] = LocalNow(c)]
    /\ Goto(c, "create")
    /\ UNCHANGED <<now, skew, store, fresh, last, held, tries, paused, pauseLeft>>

\* PUT If-None-Match: * (create-only).
Create(c) ==
    /\ pc[c] = "create"
    /\ IF ~store.exists
       THEN /\ Put(c, Owner(c), lk[c], c)
            /\ Won(c)
       ELSE /\ Goto(c, "acqget")
            /\ UNCHANGED <<store, lk, fresh, last, held, tries>>
    /\ UNCHANGED <<now, skew, paused, pauseLeft>>

\* PreconditionFailed, so GET the current lock and check cur.ExpiredAt(
\* s.Now()). Gone already: ErrRace. Live: a HeldError. (Checking the clock
\* later than the GET is covered: a later check sees the same version, so it
\* is the same as a later GET.)
AcqGet(c) ==
    /\ pc[c] = "acqget"
    /\ IF store.exists /\ Expired(store, LocalNow(c))
       THEN /\ Read(c)
            /\ Goto(c, "take")
            /\ UNCHANGED <<lk, tries>>
       ELSE Idle(c)
    /\ UNCHANGED <<now, skew, store, last, held, paused, pauseLeft>>

\* Takeover: PUT If-Match on the stale ETag, with the lock built before the
\* create attempt (acquired_at lk[c]). Mismatch or NoSuchKey: ErrRace.
Take(c) ==
    /\ pc[c] = "take"
    /\ IF store.exists /\ fresh[c]
       THEN /\ Put(c, Owner(c), lk[c], c)
            /\ Won(c)
       ELSE /\ Idle(c)
            /\ UNCHANGED <<store, last, held>>
    /\ UNCHANGED <<now, skew, paused, pauseLeft>>

----------------------------------------------------------------------------
(* Renew. keepAlive (and `dibs run`'s renewLoop) call Store.Renew every   *)
(* ttl/3; here a holder renews at most once per tick of its clock, and    *)
(* only before its deadline: once Lost is closed it stays so.             *)

BeginRenew(c) ==
    /\ pc[c] = "held"
    /\ LocalNow(c) > last[c]
    /\ ~BeliefOver(c)
    /\ Goto(c, "renget")
    /\ UNCHANGED <<now, skew, store, lk, fresh, last, held, tries, paused, pauseLeft>>

\* GET. ErrNotHeld, or a HeldError (another owner name), makes keepAlive
\* markLost; Do's Lease.Release follows.
RenGet(c) ==
    /\ pc[c] = "renget"
    /\ IF store.exists /\ store.owner = Owner(c)
       THEN /\ Read(c)
            /\ Goto(c, "renput")
            /\ UNCHANGED <<lk, last, held, tries>>
       ELSE Lost(c)
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft>>

\* PUT If-Match, same owner, acquired_at = s.Now() (read once the GET has
\* answered, before the PUT): the new deadline. If a freeze took c past its
\* old deadline first, Lost is already closed: the PUT still lands, but c
\* releases. ErrRenewRace (or NoSuchKey) is not a HeldError: keepAlive keeps
\* the lease and retries.
RenPut(c) ==
    /\ pc[c] = "renput"
    /\ IF store.exists /\ fresh[c]
       THEN /\ Put(c, store.owner, LocalNow(c), store.by)
            /\ IF BeliefOver(c)
               THEN /\ held' = [held EXCEPT ![c] = FALSE]
                    /\ last' = [last EXCEPT ![c] = 0]
                    /\ Goto(c, "relget")
                    /\ UNCHANGED <<lk, tries>>
               ELSE /\ last' = [last EXCEPT ![c] = LocalNow(c)]
                    /\ Goto(c, "held")
                    /\ UNCHANGED <<lk, held, tries>>
       ELSE /\ fresh' = [fresh EXCEPT ![c] = FALSE]
            /\ Goto(c, "held")
            /\ UNCHANGED <<store, lk, last, held, tries>>
    /\ UNCHANGED <<now, skew, paused, pauseLeft>>

----------------------------------------------------------------------------
(* Release: Store.Release(owner, force = FALSE), at most 2 attempts.      *)
(* Force release (`release --force`) is left out on purpose: it deletes  *)
(* whoever holds the lock.                                                 *)

BeginRelease(c) ==
    /\ pc[c] = "held"
    /\ Lost(c)
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft>>

\* GET. ErrNotHeld, or a HeldError (another owner name), ends the release.
RelGet(c) ==
    /\ pc[c] = "relget"
    /\ IF store.exists /\ store.owner = Owner(c)
       THEN /\ Read(c)
            /\ Goto(c, "reldel")
            /\ UNCHANGED <<lk, tries>>
       ELSE Idle(c)
    /\ UNCHANGED <<now, skew, store, last, held, paused, pauseLeft>>

\* DELETE If-Match. PreconditionFailed: GET again, then ErrReleaseRace after
\* the second attempt. NoSuchKey: ErrNotHeld.
RelDel(c) ==
    /\ pc[c] = "reldel"
    /\ CASE store.exists /\ fresh[c] ->
              /\ store' = Absent
              /\ Goto(c, "idle")
              /\ fresh' = [d \in Clients |-> FALSE]
              /\ tries' = [tries EXCEPT ![c] = 0]
         [] store.exists /\ tries[c] = 0 ->
              /\ Goto(c, "relget")
              /\ tries' = [tries EXCEPT ![c] = 1]
              /\ fresh' = [fresh EXCEPT ![c] = FALSE]
              /\ UNCHANGED store
         [] OTHER ->
              /\ Idle(c)
              /\ UNCHANGED store
    /\ UNCHANGED <<now, skew, lk, last, held, paused, pauseLeft>>

----------------------------------------------------------------------------
(* Crashes, time and freezes.                                             *)
(*                                                                         *)
(* A client that is not frozen finishes each operation within the tick it *)
(* started it in (requests are fast), and a holder that is not frozen     *)
(* renews or gives up before its own clock passes its lease (keepAlive). *)
(* Slow requests, GC pauses and suspended laptops are all freezes.        *)

\* c dies at any point, for good, and leaves whatever it wrote behind. This
\* is why leases expire: the next caller takes the lock over.
Crash(c) ==
    /\ pc[c] # "dead"
    /\ ~paused[c]
    /\ Goto(c, "dead")
    /\ held' = [held EXCEPT ![c] = FALSE]
    /\ last' = [last EXCEPT ![c] = 0]
    /\ Forget(c)
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft>>

Pause(c) ==
    /\ pc[c] # "dead"
    /\ ~paused[c]
    /\ pauseLeft[c] > 0
    /\ paused' = [paused EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<now, skew, store, pc, lk, fresh, last, held, tries, pauseLeft>>

Resume(c) ==
    /\ paused[c]
    /\ paused' = [paused EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<now, skew, store, pc, lk, fresh, last, held, tries, pauseLeft>>

Tick ==
    /\ now < MaxTime
    /\ \A c \in Clients :
          IF paused[c]
          THEN pauseLeft[c] > 0
          ELSE /\ pc[c] \in {"idle", "held", "dead"}
               /\ held[c] => ~BeliefOver(c)
    /\ now' = now + 1
    /\ pauseLeft' = [c \in Clients |-> IF paused[c] THEN pauseLeft[c] - 1 ELSE pauseLeft[c]]
    /\ UNCHANGED <<skew, store, pc, lk, fresh, last, held, tries, paused>>

Step(c) ==
    \/ Crash(c)
    \/ Pause(c)
    \/ Resume(c)
    \/ /\ ~paused[c]
       /\ \/ BeginAcquire(c) \/ Create(c) \/ AcqGet(c) \/ Take(c)
          \/ BeginRenew(c) \/ RenGet(c) \/ RenPut(c)
          \/ BeginRelease(c) \/ RelGet(c) \/ RelDel(c)

\* Every client has crashed and the clock has stopped: nothing left to do.
\* (Any other state with no successor is a deadlock, which TLC reports.)
Done == /\ now = MaxTime
        /\ \A c \in Clients : pc[c] = "dead"
        /\ UNCHANGED vars

Next == Tick \/ Done \/ \E c \in Clients : Step(c)

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
(* Properties. The write properties are action properties: they look at   *)
(* every step that changes the object and at the client that took it (the *)
(* only one whose pc changes). Every successful write changes the object: *)
(* a renew moves acquired_at forward or changes the ghost writer `w`.     *)

Writer(c) == store' # store /\ pc'[c] # pc[c]

\* Every change to the object is a conditional request whose condition was
\* what its client had observed and based its decision on: a create when
\* S3 said there was no object; a takeover, renew or delete against the
\* very version (ETag) the client had read, untouched since. So no write is
\* blind and no write is lost. And each decision held for the version it
\* replaced: a takeover replaced a lock expired by the taker's clock; a
\* renew or delete touched only a lock in the client's own owner name.
S3Safety ==
    [][\A c \in Clients : Writer(c) =>
         CASE pc[c] = "create" -> ~store.exists
           [] pc[c] = "take" ->
                 /\ store.exists /\ fresh[c] /\ Expired(store, LocalNow(c))
           [] pc[c] \in {"renput", "reldel"} ->
                 /\ store.exists /\ fresh[c] /\ store.owner = Owner(c)
           [] OTHER -> FALSE]_vars

\* A renew or release only ever extends or deletes a lock that the same
\* client acquired, never a successor's.
NoStaleDelete ==
    [][\A c \in Clients : Writer(c) /\ pc[c] \in {"renput", "reldel"} => store.by = c]_vars

\* At most one client believes it holds the lock (README "Caveat").
MutualExclusion ==
    \A c, d \in Clients : c # d => ~(held[c] /\ held[d])

\* Sanity, expected to be violated: some client takes over an expired lock,
\* so the model is not vacuous.
NoTakeover ==
    [][\A c \in Clients : ~(Writer(c) /\ pc[c] = "take")]_vars

=============================================================================
