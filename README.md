# dibs

Call dibs on anything. A global mutex for scripts, teams, and AI agents, built on one S3 bucket.
No server, no database: the lock is an object, and S3's conditional writes make sure only one
caller can create it.

![Three agents share one dev database: without a lock their tests clobber each other, with dibs they take turns](demo/devdb/devdb.gif)

Three agents are each building a feature, and each one runs the project's tests before it finishes.
The tests use a single shared dev database: they reset it, add some test data, then check the data is
still there.

Run at the same time, one agent's reset wipes out another's data. Its tests fail even though its code
is fine, and the agent wastes time hunting a bug that isn't there. That's the first half of the demo.

In the second half the same agents run the same tests through dibs:

```sh
dibs run -k locks/devdb -- ./test.sh
```

Only one agent holds the `locks/devdb` lock at a time, and the others wait their turn, so every run
passes.

## Install

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest
```

## How it works

A lock is just a small file in your S3 bucket. If the file exists, the lock is taken. If it doesn't,
the lock is free.

The trick is that S3 can be told "only save this file if nothing is there yet." S3 checks that and
saves the file as a single step, so when ten agents try at the same moment, exactly one is told yes
and the other nine are told no. The one that got a yes holds the lock. Releasing it means deleting
the file.

Locks also expire, so a crashed agent can't block everyone forever. The file records when the lock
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
