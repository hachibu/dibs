---------------------------- MODULE MutexTrace ----------------------------
(***************************************************************************)
(* Behaviours of Mutex, written out for internal/lock's TestSpecTraces,   *)
(* which replays each one against the real code (spec/README.md,          *)
(* "Replaying behaviours against the code").                              *)
(*                                                                         *)
(* This module only watches: TraceNext is Mutex's Next with each step also *)
(* appended to `hist`, the behaviour so far, as a record that names the   *)
(* action, the client, the S3 request, the outcome the code must report  *)
(* and the object it must leave. Mutex.tla and its configs are unchanged. *)
(* TLC runs it in simulation mode (spec/traces.sh), and Emit writes each  *)
(* behaviour to its own .ndjson file once it can go no further; or model *)
(* checks it, and Find writes a shortest behaviour to a Target step.      *)
(* Mutex's Done (stuttering at the end) is left out: a behaviour ends     *)
(* where nothing else can happen.                                          *)
(***************************************************************************)
EXTENDS Mutex, Json, Sequences, FiniteSets

CONSTANTS
    MaxSteps,   \* a behaviour ends after this many steps
    MaxCrashes, \* at most this many clients crash, so the others live on
    MaxPauses,  \* at most this many freezes, so they do not crowd out requests
    Target      \* Find: the step to reach, as "<act> <out>"; "none" for random behaviours

VARIABLE hist   \* the steps taken so far, oldest first

\* What a step reports and leaves behind; see spec/README.md for each field.

S3(s) == [exists |-> s.exists, owner |-> s.owner, acq |-> s.acq]

Request(a) ==
    CASE a = "Create" -> "PUT If-None-Match"
      [] a \in {"AcqGet", "RenGet", "RelGet"} -> "GET"
      [] a \in {"Take", "RenPut"} -> "PUT If-Match"
      [] a = "RelDel" -> "DELETE If-Match"
      [] OTHER -> ""

\* What the Go call returns once this step ends it, or "continue" while the
\* call has more requests to make (its answer then arrives at its next step).
Outcome(a, c) ==
    CASE a = "Create" -> IF ~store.exists THEN "ok" ELSE "continue"
      [] a = "AcqGet" -> IF pc'[c] = "take" THEN "continue"
                         ELSE IF store.exists THEN "held" ELSE "race"
      [] a = "Take" -> IF store.exists /\ fresh[c] THEN "ok" ELSE "race"
      [] a \in {"RenGet", "RelGet"} ->
            IF pc'[c] \in {"renput", "reldel"} THEN "continue"
            ELSE IF store.exists THEN "held" ELSE "not_held"
      [] a = "RenPut" -> IF store.exists /\ fresh[c] THEN "ok"
                         ELSE IF store.exists THEN "renew_race" ELSE "no_such_key"
      [] a = "RelDel" -> IF store.exists /\ fresh[c] THEN "ok"
                         ELSE IF pc'[c] = "relget" THEN "continue"
                         ELSE IF store.exists THEN "release_race" ELSE "not_held"

Ev(a, c) ==
    LET base == [step |-> Len(hist) + 1, act |-> a, client |-> c, clock |-> now' + skew[c]]
        req  == [req |-> Request(a), fresh |-> fresh[c], out |-> Outcome(a, c),
                 s3 |-> S3(store')]
    IN CASE a \in {"Create", "Take", "RenPut"} ->
              base @@ req @@ [owner |-> Owner(c),
                              acq |-> IF a = "RenPut" THEN LocalNow(c) ELSE lk[c]]
         [] a \in {"AcqGet", "RenGet", "RelGet", "RelDel"} -> base @@ req
         [] a = "BeginAcquire" -> base @@ [acq |-> lk'[c]]
         [] OTHER -> base

Log(e) == hist' = Append(hist, e)

Act(a, A(_), c) == A(c) /\ Log(Ev(a, c))

Dead == {c \in Clients : pc[c] = "dead"}

Pauses == Cardinality({i \in DOMAIN hist : hist[i].act = "Pause"})

\* c found the lock held since the clock last moved. Like `acquire --wait`, it
\* waits for time to pass before polling again, instead of spending the
\* behaviour's steps on polls that see the same lock.
Polled(c) ==
    LET ticks == {i \in DOMAIN hist : hist[i].act = "Tick"}
        since == IF ticks = {} THEN 0 ELSE CHOOSE i \in ticks : \A j \in ticks : j <= i
    IN \E i \in DOMAIN hist :
          /\ i > since
          /\ hist[i].act = "AcqGet"
          /\ hist[i].client = c
          /\ hist[i].out = "held"

\* Random behaviours (no Target) are shaped to spend their steps on contention:
\* few freezes, no polling a lock that cannot have changed, and a holder keeps
\* the lock for at least a tick. Find explores every behaviour.
Shaped == Target = "none"

Shape(cond) == ~Shaped \/ cond

TraceInit == Init /\ hist = <<>>

TraceNext ==
    /\ Len(hist) < MaxSteps
    /\ \/ Tick /\ Log([step |-> Len(hist) + 1, act |-> "Tick", now |-> now'])
       \/ \E c \in Clients :
            \/ Cardinality(Dead) < MaxCrashes /\ Act("Crash", Crash, c)
            \/ Shape(Pauses < MaxPauses) /\ Act("Pause", Pause, c)
            \/ Act("Resume", Resume, c)
            \/ /\ ~paused[c]
               /\ \/ Shape(~Polled(c)) /\ Act("BeginAcquire", BeginAcquire, c)
                  \/ Act("Create", Create, c)
                  \/ Act("AcqGet", AcqGet, c)
                  \/ Act("Take", Take, c)
                  \/ Act("BeginRenew", BeginRenew, c)
                  \/ Act("RenGet", RenGet, c)
                  \/ Act("RenPut", RenPut, c)
                  \/ Shape(LocalNow(c) > last[c]) /\ Act("BeginRelease", BeginRelease, c)
                  \/ Act("RelGet", RelGet, c)
                  \/ Act("RelDel", RelDel, c)

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, hist>>

\* The first line of each file: the constants the replay needs.
Header ==
    [ttl |-> TTL, clients |-> [c \in Clients |-> Owner(c)],
     skew |-> skew, max_time |-> MaxTime]

\* An invariant that is always TRUE: once the behaviour cannot go on, write
\* it out. TLC numbers the behaviours it generates; one worker keeps the
\* numbering, and so a seed's output, deterministic.
Emit ==
    LET file == "behaviour-" \o ToString(TLCGet("stats").traces) \o ".ndjson"
    IN ~ENABLED TraceNext => ndJsonSerialize(file, <<Header>> \o hist)

\* Find: model checking with VIEW TraceView explores the states of Mutex, each
\* with the first behaviour that reached it as its `hist`, plus whether that
\* behaviour has taken a Target step. Breadth first, the first such behaviour is
\* a shortest one. Find writes it out, then stops TLC by failing.
Reached ==
    \E i \in DOMAIN hist :
        "out" \in DOMAIN hist[i] /\ hist[i].act \o " " \o hist[i].out = Target

TraceView == <<vars, Reached>>

Find ==
    LET e == hist[Len(hist)]
    IN Reached => /\ ndJsonSerialize("behaviour-" \o e.act \o "-" \o e.out \o ".ndjson",
                                     <<Header>> \o hist)
                  /\ FALSE

=============================================================================
