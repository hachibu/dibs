----------------------------- MODULE Semaphore -----------------------------
(***************************************************************************)
(* The dibs semaphore: N slots, each an ordinary dibs lock at KEY/slot-i, *)
(* taken, renewed and released with conditional writes. spec/README.md    *)
(* says what is modelled and why. It follows Mutex.tla's conventions.     *)
(*                                                                         *)
(* An acquire is one pass of Semaphore.TryAcquire (internal/lock/         *)
(* semaphore.go): from a random slot, try each slot in turn with           *)
(* Store.TryAcquire (internal/lock/lock.go) and stop at the first win.     *)
(* Each client action is one S3 request plus the local decision the code  *)
(* makes on its answer, and is atomic, like an S3 request. The SDK lease  *)
(* (pkg/dibs/lease.go) renews and releases the slot it won, and decides   *)
(* when a client stops believing it holds it.                              *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Clients,    \* the clients (model values); owner names are unique
    N,          \* the number of slots every client agrees on
    Wide,       \* clients that wrongly use N + 1 slots; {} when all agree on N
    TTL,        \* lease length, in ticks
    MaxTime,    \* the global clock stops here
    MaxSkew,    \* a client's clock reads now + skew, with skew in 0..MaxSkew
    MaxPause,   \* ticks each client may spend frozen, in total
    Margin,     \* how many ticks early a holder stops trusting its lease (code: 0)
    MaxLost,    \* acquire PUTs that land but whose reply is lost, in total
    Crashes     \* whether clients may crash (FALSE for the liveness checks)

ASSUME /\ Wide \subseteq Clients
       /\ N \in Nat \ {0}
       /\ TTL \in Nat \ {0}
       /\ {MaxTime, MaxSkew, MaxPause, Margin, MaxLost} \subseteq Nat
       /\ Margin < TTL
       /\ Crashes \in BOOLEAN

\* How many slots c uses: Semaphore.size.
Size(c) == IF c \in Wide THEN N + 1 ELSE N

\* Every slot key anyone uses: KEY/slot-0 ... KEY/slot-(N-1), and slot-N if
\* some client wrongly uses N + 1.
Slots == 0..(IF Wide = {} THEN N - 1 ELSE N)

\* Clients are interchangeable when they all use N slots.
Sym == Permutations(Clients)

VARIABLES
    now,        \* global time
    skew,       \* skew[c]: how far ahead of global time c's clock runs
    store,      \* store[s]: the S3 object at slot s's key
    pc,         \* where each client is in its current operation
    slot,       \* slot[c]: the slot c is trying, holds, or is releasing
    togo,       \* togo[c]: slots left to try in this pass after slot[c]
    lk,         \* lk[c]: acquired_at of the lock c is trying to create or take over
    fresh,      \* fresh[c]: the ETag c last read is still slot[c]'s ETag
    last,       \* last[c]: acquired_at of c's last successful acquire or renew
    held,       \* held[c]: c believes it holds slot[c] (Lease.Lost not closed)
    tries,      \* tries[c]: failed deletes in this release (Release makes 2)
    paused,     \* paused[c]: c is frozen and takes no steps
    pauseLeft,  \* pauseLeft[c]: ticks c may still spend frozen
    lostLeft    \* acquire replies that may still be lost

vars == <<now, skew, store, pc, slot, togo, lk, fresh, last, held, tries,
          paused, pauseLeft, lostLeft>>

(* An object. Its ETag is not stored: S3 gives every successful write a   *)
(* new ETag, so a client's If-Match succeeds exactly when nothing was      *)
(* written to or deleted from that slot since its GET, which is what      *)
(* fresh[c] tracks. `by` is a ghost field, not in S3, read only by the    *)
(* properties: the client whose acquire wrote this lock (a renew keeps    *)
(* it). With unique owner names it always equals `owner`.                  *)
Absent == [exists |-> FALSE, owner |-> "none", acq |-> 0, by |-> "none"]

LocalNow(c) == now + skew[c]

\* Lock.ExpiredAt: a lease has run out once its age exceeds the TTL.
Expired(l, t) == t - l.acq > TTL

\* The lease's deadline is acquired_at + TTL on the holder's clock (the SDK
\* lease since #24, keepAlive in pkg/dibs/lease.go: `last` is the acquired_at the
\* holder wrote, and Lost closes exactly at the deadline). Margin > 0 models
\* a holder that gives up that many ticks early (the code does not).
BeliefOver(c) == LocalNow(c) - last[c] >= TTL - Margin

States == {"idle", "create", "acqget", "acqgetlost", "take", "takeget",
           "held", "renget", "renput", "relget", "reldel", "dead"}

TypeOK ==
    /\ now \in 0..MaxTime
    /\ skew \in [Clients -> 0..MaxSkew]
    /\ store \in [Slots -> [exists : BOOLEAN, owner : {"none"} \cup Clients,
                            acq : 0..(MaxTime + MaxSkew), by : {"none"} \cup Clients]]
    /\ pc \in [Clients -> States]
    /\ slot \in [Clients -> Slots]
    /\ togo \in [Clients -> 0..N]
    /\ lk \in [Clients -> 0..(MaxTime + MaxSkew)]
    /\ fresh \in [Clients -> BOOLEAN]
    /\ last \in [Clients -> 0..(MaxTime + MaxSkew)]
    /\ held \in [Clients -> BOOLEAN]
    /\ tries \in [Clients -> 0..1]
    /\ paused \in [Clients -> BOOLEAN]
    /\ pauseLeft \in [Clients -> 0..MaxPause]
    /\ lostLeft \in 0..MaxLost
    /\ \A c \in Clients : held[c] <=> pc[c] \in {"held", "renget", "renput"}
    /\ \A c \in Clients : slot[c] < Size(c)

Init ==
    /\ now = 0
    /\ skew \in [Clients -> 0..MaxSkew]
    /\ store = [s \in Slots |-> Absent]
    /\ pc = [c \in Clients |-> "idle"]
    /\ slot = [c \in Clients |-> 0]
    /\ togo = [c \in Clients |-> 0]
    /\ lk = [c \in Clients |-> 0]
    /\ fresh = [c \in Clients |-> FALSE]
    /\ last = [c \in Clients |-> 0]
    /\ held = [c \in Clients |-> FALSE]
    /\ tries = [c \in Clients |-> 0]
    /\ paused = [c \in Clients |-> FALSE]
    /\ pauseLeft = [c \in Clients |-> MaxPause]
    /\ lostLeft = MaxLost

(* Local state a client no longer needs is reset, so that states that     *)
(* differ only in leftovers are not explored twice. Each action says what *)
(* it does to fresh, because a write changes other clients' fresh too.    *)

Goto(c, p) == pc' = [pc EXCEPT ![c] = p]

Unread(c) == fresh' = [fresh EXCEPT ![c] = FALSE]

\* A GET of slot[c]: c now knows the current ETag.
Read(c) == fresh' = [fresh EXCEPT ![c] = TRUE]

\* Back to the start, with fresh left to the caller: the pass or the
\* release is over (an acquirer tries again).
Idle(c) ==
    /\ Goto(c, "idle")
    /\ slot' = [slot EXCEPT ![c] = 0]
    /\ togo' = [togo EXCEPT ![c] = 0]
    /\ lk' = [lk EXCEPT ![c] = 0]
    /\ tries' = [tries EXCEPT ![c] = 0]

\* This slot is not ours (HeldError) or changed under us (ErrRace): go on to
\* the next slot of the pass, with the same lock (acquired_at lk[c]). After
\* the last slot the pass returns ErrRace or *FullError, and the caller
\* tries again (right away, or after a poll: the model has no poll timer).
NextSlot(c) ==
    IF togo[c] > 0
    THEN /\ Goto(c, "create")
         /\ slot' = [slot EXCEPT ![c] = (slot[c] + 1) % Size(c)]
         /\ togo' = [togo EXCEPT ![c] = togo[c] - 1]
         /\ UNCHANGED <<lk, tries>>
    ELSE Idle(c)

\* A successful PUT by c to slot[c]: a new version with a new ETag, so every
\* ETag of that slot read before it is stale.
Put(c, owner, acq, by) ==
    /\ store' = [store EXCEPT ![slot[c]] =
                    [exists |-> TRUE, owner |-> owner, acq |-> acq, by |-> by]]
    /\ fresh' = [d \in Clients |-> IF slot[d] = slot[c] THEN FALSE ELSE fresh[d]]

\* The DELETE of slot[c]'s object.
Delete(c) ==
    /\ store' = [store EXCEPT ![slot[c]] = Absent]
    /\ fresh' = [d \in Clients |-> IF slot[d] = slot[c] THEN FALSE ELSE fresh[d]]

\* c stops believing it holds its slot and calls Lease.Release: its work is
\* done, its lease ran out, or a renew found it gone. fresh is left to the
\* caller.
Lost(c) ==
    /\ held' = [held EXCEPT ![c] = FALSE]
    /\ last' = [last EXCEPT ![c] = 0]
    /\ Goto(c, "relget")
    /\ togo' = [togo EXCEPT ![c] = 0]
    /\ lk' = [lk EXCEPT ![c] = 0]
    /\ tries' = [tries EXCEPT ![c] = 0]

\* c won slot[c]: TryAcquire returned it and newLease started, with its
\* deadline at lk[c] + TTL. If a freeze during the pass already took c past
\* that deadline, Lost is closed from the start and c releases at once.
Won(c) ==
    IF LocalNow(c) - lk[c] >= TTL - Margin
    THEN /\ Lost(c)
         /\ UNCHANGED <<slot>>
    ELSE /\ held' = [held EXCEPT ![c] = TRUE]
         /\ last' = [last EXCEPT ![c] = lk[c]]
         /\ Goto(c, "held")
         /\ togo' = [togo EXCEPT ![c] = 0]
         /\ lk' = [lk EXCEPT ![c] = 0]
         /\ UNCHANGED <<slot, tries>>

----------------------------------------------------------------------------
(* Acquire. Semaphore.TryAcquire / Acquire (SDK) and the `acquire --wait` *)
(* loop (cli/commands.go) build one lock with acquired_at = now, then make *)
(* a pass over the slots from a random start, each slot by                *)
(* Store.TryAcquire. ErrRace from the pass sends them straight back here, *)
(* a *FullError after a poll.                                              *)

BeginAcquire(c) ==
    /\ pc[c] = "idle"
    /\ lk' = [lk EXCEPT ![c] = LocalNow(c)]
    /\ \E s \in 0..(Size(c) - 1) : slot' = [slot EXCEPT ![c] = s]
    /\ togo' = [togo EXCEPT ![c] = Size(c) - 1]
    /\ Goto(c, "create")
    /\ UNCHANGED <<now, skew, store, fresh, last, held, tries, paused, pauseLeft, lostLeft>>

\* PUT If-None-Match: * (create-only) on slot[c]. If it lands but the reply
\* is lost (a reset connection, a 500), the AWS SDK's retryer sends it again,
\* and the retry gets PreconditionFailed: the object is there now, c's own.
\* Store.TryAcquire knows its PUT was sent twice ("acqgetlost").
Create(c) ==
    /\ pc[c] = "create"
    /\ IF ~store[slot[c]].exists
       THEN \/ /\ Put(c, c, lk[c], c)
               /\ Won(c)
               /\ UNCHANGED lostLeft
            \/ /\ lostLeft > 0
               /\ Put(c, c, lk[c], c)
               /\ lostLeft' = lostLeft - 1
               /\ Goto(c, "acqgetlost")
               /\ UNCHANGED <<slot, togo, lk, last, held, tries>>
       ELSE /\ Goto(c, "acqget")
            /\ UNCHANGED <<store, slot, togo, lk, fresh, last, held, tries, lostLeft>>
    /\ UNCHANGED <<now, skew, paused, pauseLeft>>

\* The object in slot[c] is exactly the lock c is trying to write (sameLock
\* in lock.go: same owner and acquired_at, and the TTL every client shares).
\* The code asks only when its PUT was retried, i.e. after a lost reply.
Mine(c) ==
    /\ store[slot[c]].exists
    /\ store[slot[c]].owner = c
    /\ store[slot[c]].acq = lk[c]

\* PreconditionFailed, so GET the slot. If the create was retried (a lost
\* reply) and the object is exactly c's own lock: a win. Otherwise check
\* cur.ExpiredAt(s.Now()). Gone already: ErrRace. Live: a HeldError. Either
\* way the pass moves on to the next slot.
AcqGet(c) ==
    /\ pc[c] \in {"acqget", "acqgetlost"}
    /\ CASE pc[c] = "acqgetlost" /\ Mine(c) ->
              /\ Won(c)
              /\ Unread(c)
         [] store[slot[c]].exists /\ Expired(store[slot[c]], LocalNow(c)) ->
              /\ Read(c)
              /\ Goto(c, "take")
              /\ UNCHANGED <<slot, togo, lk, tries, last, held>>
         [] OTHER ->
              /\ NextSlot(c)
              /\ Unread(c)
              /\ UNCHANGED <<last, held>>
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft, lostLeft>>

\* Takeover: PUT If-Match on the stale ETag, with the pass's lock (acquired_at
\* lk[c]). Mismatch or NoSuchKey: ErrRace, and the pass moves on. A lost
\* reply is retried by the AWS SDK and gets PreconditionFailed (the ETag is
\* now that of c's own write); the PUT was retried, so TakeGet looks again.
Take(c) ==
    /\ pc[c] = "take"
    /\ IF store[slot[c]].exists /\ fresh[c]
       THEN \/ /\ Put(c, c, lk[c], c)
               /\ Won(c)
               /\ UNCHANGED lostLeft
            \/ /\ lostLeft > 0
               /\ Put(c, c, lk[c], c)
               /\ lostLeft' = lostLeft - 1
               /\ Goto(c, "takeget")
               /\ UNCHANGED <<slot, togo, lk, last, held, tries>>
       ELSE /\ NextSlot(c)
            /\ Unread(c)
            /\ UNCHANGED <<store, last, held, lostLeft>>
    /\ UNCHANGED <<now, skew, paused, pauseLeft>>

\* The takeover was retried and failed, so GET the slot. Exactly c's own lock (the takeover
\* landed and only the reply was lost): a win. Anything else: ErrRace, and
\* the pass moves on.
TakeGet(c) ==
    /\ pc[c] = "takeget"
    /\ IF Mine(c)
       THEN Won(c)
       ELSE /\ NextSlot(c)
            /\ UNCHANGED <<last, held>>
    /\ Unread(c)
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft, lostLeft>>

----------------------------------------------------------------------------
(* Renew. The SDK lease renews the slot it won (Lease.st is that slot's   *)
(* Store) every ttl/3; here a holder renews at most once per tick of its  *)
(* clock, and only before its deadline: once Lost is closed it stays so. *)

BeginRenew(c) ==
    /\ pc[c] = "held"
    /\ LocalNow(c) > last[c]
    /\ ~BeliefOver(c)
    /\ Goto(c, "renget")
    /\ UNCHANGED <<now, skew, store, slot, togo, lk, fresh, last, held, tries,
                   paused, pauseLeft, lostLeft>>

\* GET. ErrNotHeld, or a HeldError (another owner name), makes keepAlive
\* markLost; Do's Lease.Release follows.
RenGet(c) ==
    /\ pc[c] = "renget"
    /\ IF store[slot[c]].exists /\ store[slot[c]].owner = c
       THEN /\ Read(c)
            /\ Goto(c, "renput")
            /\ UNCHANGED <<togo, lk, last, held, tries>>
       ELSE /\ Lost(c)
            /\ Unread(c)
    /\ UNCHANGED <<now, skew, store, slot, paused, pauseLeft, lostLeft>>

\* PUT If-Match, same owner, acquired_at = s.Now(): the new deadline. If a
\* freeze took c past its old deadline first, Lost is already closed: the
\* PUT still lands, but c releases. ErrRenewRace (or NoSuchKey) is not a
\* HeldError: keepAlive keeps the lease and retries.
RenPut(c) ==
    /\ pc[c] = "renput"
    /\ IF store[slot[c]].exists /\ fresh[c]
       THEN /\ Put(c, store[slot[c]].owner, LocalNow(c), store[slot[c]].by)
            /\ IF BeliefOver(c)
               THEN Lost(c)
               ELSE /\ last' = [last EXCEPT ![c] = LocalNow(c)]
                    /\ Goto(c, "held")
                    /\ UNCHANGED <<togo, lk, held, tries>>
       ELSE /\ Unread(c)
            /\ Goto(c, "held")
            /\ UNCHANGED <<store, togo, lk, last, held, tries>>
    /\ UNCHANGED <<now, skew, slot, paused, pauseLeft, lostLeft>>

----------------------------------------------------------------------------
(* Release: Lease.Release calls Store.Release(owner, force = FALSE) on    *)
(* the slot it won, at most 2 attempts. Force release is left out on      *)
(* purpose: it deletes whoever holds each slot.                           *)

BeginRelease(c) ==
    /\ pc[c] = "held"
    /\ Lost(c)
    /\ UNCHANGED <<now, skew, store, slot, fresh, paused, pauseLeft, lostLeft>>

\* GET. ErrNotHeld, or a HeldError (another owner name), ends the release.
RelGet(c) ==
    /\ pc[c] = "relget"
    /\ IF store[slot[c]].exists /\ store[slot[c]].owner = c
       THEN /\ Read(c)
            /\ Goto(c, "reldel")
            /\ UNCHANGED <<slot, togo, lk, tries>>
       ELSE /\ Idle(c)
            /\ Unread(c)
    /\ UNCHANGED <<now, skew, store, last, held, paused, pauseLeft, lostLeft>>

\* DELETE If-Match. PreconditionFailed: GET again, then ErrReleaseRace after
\* the second attempt. NoSuchKey: ErrNotHeld.
RelDel(c) ==
    /\ pc[c] = "reldel"
    /\ CASE store[slot[c]].exists /\ fresh[c] ->
              /\ Delete(c)
              /\ Idle(c)
         [] store[slot[c]].exists /\ tries[c] = 0 ->
              /\ Goto(c, "relget")
              /\ tries' = [tries EXCEPT ![c] = 1]
              /\ Unread(c)
              /\ UNCHANGED <<store, slot, togo, lk>>
         [] OTHER ->
              /\ Idle(c)
              /\ Unread(c)
              /\ UNCHANGED store
    /\ UNCHANGED <<now, skew, last, held, paused, pauseLeft, lostLeft>>

----------------------------------------------------------------------------
(* Crashes, time and freezes, exactly as in Mutex.tla.                    *)
(*                                                                         *)
(* A client that is not frozen finishes each operation (a whole pass      *)
(* over the slots included) within the tick it started it in, and a       *)
(* holder that is not frozen renews or gives up before its own clock      *)
(* passes its deadline. Slow requests, GC pauses and suspended laptops    *)
(* are all freezes.                                                        *)

\* c dies at any point, for good, and leaves whatever it wrote behind.
Crash(c) ==
    /\ Crashes
    /\ pc[c] # "dead"
    /\ ~paused[c]
    /\ Goto(c, "dead")
    /\ held' = [held EXCEPT ![c] = FALSE]
    /\ last' = [last EXCEPT ![c] = 0]
    /\ slot' = [slot EXCEPT ![c] = 0]
    /\ togo' = [togo EXCEPT ![c] = 0]
    /\ lk' = [lk EXCEPT ![c] = 0]
    /\ tries' = [tries EXCEPT ![c] = 0]
    /\ Unread(c)
    /\ UNCHANGED <<now, skew, store, paused, pauseLeft, lostLeft>>

Pause(c) ==
    /\ pc[c] # "dead"
    /\ ~paused[c]
    /\ pauseLeft[c] > 0
    /\ paused' = [paused EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<now, skew, store, pc, slot, togo, lk, fresh, last, held, tries,
                   pauseLeft, lostLeft>>

Resume(c) ==
    /\ paused[c]
    /\ paused' = [paused EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<now, skew, store, pc, slot, togo, lk, fresh, last, held, tries,
                   pauseLeft, lostLeft>>

Tick ==
    /\ now < MaxTime
    /\ \A c \in Clients :
          IF paused[c]
          THEN pauseLeft[c] > 0
          ELSE /\ pc[c] \in {"idle", "held", "dead"}
               /\ held[c] => ~BeliefOver(c)
    /\ now' = now + 1
    /\ pauseLeft' = [c \in Clients |-> IF paused[c] THEN pauseLeft[c] - 1 ELSE pauseLeft[c]]
    /\ UNCHANGED <<skew, store, pc, slot, togo, lk, fresh, last, held, tries, paused, lostLeft>>

\* One step of the protocol by a running client.
Work(c) ==
    /\ ~paused[c]
    /\ \/ BeginAcquire(c) \/ Create(c) \/ AcqGet(c) \/ Take(c) \/ TakeGet(c)
       \/ BeginRenew(c) \/ RenGet(c) \/ RenPut(c)
       \/ BeginRelease(c) \/ RelGet(c) \/ RelDel(c)

Step(c) == Crash(c) \/ Pause(c) \/ Resume(c) \/ Work(c)

\* Every client has crashed and the clock has stopped: nothing left to do.
\* (Any other state with no successor is a deadlock, which TLC reports.)
Done == /\ now = MaxTime
        /\ \A c \in Clients : pc[c] = "dead"
        /\ UNCHANGED vars

Next == Tick \/ Done \/ \E c \in Clients : Step(c)

Spec == Init /\ [][Next]_vars

\* For the liveness checks: running clients keep taking steps (a waiter
\* keeps trying, a holder eventually renews or releases) and time passes.
FairSpec == Spec /\ WF_vars(Tick) /\ \A c \in Clients : WF_vars(Work(c))

----------------------------------------------------------------------------
(* Properties. The write properties are action properties: they look at   *)
(* every step that changes a slot's object and at the client that took it *)
(* (the only one whose pc changes); it writes to slot[c]. Every write     *)
(* changes the object: a client that finds its own lock in a slot (a lost *)
(* reply) takes it as won and never writes it again.                       *)

Writer(c) == store' # store /\ pc'[c] # pc[c]

Obj(c) == store[slot[c]]

\* Every change to a slot is a conditional request whose condition was what
\* its client had observed and based its decision on: a create when S3 said
\* there was no object; a takeover, renew or delete against the very version
\* (ETag) the client had read, untouched since. And each decision held for
\* the version it replaced: a takeover replaced a lock expired by the
\* taker's clock; a renew or delete touched only a lock in its own name.
S3Safety ==
    [][\A c \in Clients : Writer(c) =>
         /\ \A s \in Slots : s # slot[c] => store'[s] = store[s]
         /\ CASE pc[c] = "create" -> ~Obj(c).exists
              [] pc[c] = "take" ->
                    /\ Obj(c).exists /\ fresh[c] /\ Expired(Obj(c), LocalNow(c))
              [] pc[c] \in {"renput", "reldel"} ->
                    /\ Obj(c).exists /\ fresh[c] /\ Obj(c).owner = c
              [] OTHER -> FALSE]_vars

\* A renew or release only ever extends or deletes a slot's lock that the
\* same client acquired, never a successor's.
NoStaleDelete ==
    [][\A c \in Clients : Writer(c) /\ pc[c] \in {"renput", "reldel"} => Obj(c).by = c]_vars

Live(s) == store[s].exists /\ ~Expired(store[s], now)

\* The headline: never more than N live slot objects, by global time.
AtMostN == Cardinality({s \in Slots : Live(s)}) <= N

\* A client that is still running never has locks in two slots: whatever it
\* acquired earlier it released (or lost to a takeover) before it got
\* another.
NoDoubleSlot ==
    \A c \in Clients :
        pc[c] # "dead" => Cardinality({s \in Slots : store[s].exists /\ store[s].by = c}) <= 1

\* At most N clients believe they hold a slot (README "Caveat").
BeliefAtMostN == Cardinality({c \in Clients : held[c]}) <= N

\* Liveness: the clients as a whole never get stuck; someone keeps getting
\* a slot (no livelock of passes racing each other forever).
Progress == []<>(\E c \in Clients : held[c])

\* Liveness: every client that keeps trying gets a slot again and again.
\* Expected to fail: nothing in the code queues waiters (see README).
NoStarvation == \A c \in Clients : []<>held[c]

\* Sanity, expected to be violated: some client takes over an expired slot.
NoTakeover ==
    [][\A c \in Clients : ~(Writer(c) /\ pc[c] = "take")]_vars

\* Sanity, expected to be violated: all N slots are held at once.
NeverFull == Cardinality({c \in Clients : held[c]}) < N

=============================================================================
