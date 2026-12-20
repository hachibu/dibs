# dibs

Call dibs on anything. 🔒 A global lock for the scripts, teammates and AI agents who all want
the same thing at the same time. No server, no database: the lock is a tiny file in S3, and S3 only
lets one of you create it.

## Demo

Three agents, one shared dev database, zero manners: they trample each other's test data until
`dibs run -k locks/devdb -- ./test.sh` teaches them to take turns.

![Three agents share one dev database: without a lock their tests clobber each other, with dibs they take turns](demo/devdb/devdb.gif)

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
