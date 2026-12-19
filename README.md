# dibs

Call dibs on anything. A global mutex for scripts, teams, and AI agents, built on one S3 bucket.
No server, no database: the lock is an object, and S3's conditional writes make sure only one
caller can create it.

```sh
dibs run -k locks/deploy -- ./deploy.sh   # waits its turn, runs, releases
```

![dibs demo: four agents taking turns on one lock, then the watch dashboard](demo/demo.gif)

<sub>Re-record from the repo root with `DIBS_BUCKET=<an existing bucket> vhs demo/demo.tape` (needs [vhs](https://github.com/charmbracelet/vhs)).</sub>

## Install

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest   # puts `dibs` in ~/go/bin
dibs init                        # creates a bucket and saves it as your default
```

You need Go, AWS credentials, and a region (`AWS_REGION` or `~/.aws/config`). The bucket must be on
AWS S3 (or a store that supports `If-None-Match` and `If-Match` on writes).

## Everyday use

```sh
dibs run -k locks/deploy -- ./deploy.sh     # acquire, run, release; exits with the command's exit code
dibs acquire -k locks/deploy --ttl 5m       # take it; exit 1 if someone else holds it
dibs acquire -k locks/deploy --wait         # keep trying until it's free
dibs release -k locks/deploy
dibs status  -k locks/deploy                # exit 0 if free, 1 if held
dibs list                                   # every lock, who holds it, how long is left
dibs watch                                  # live dashboard
```

**`run`** is the one to reach for. It waits for the lock, runs your command with your terminal
attached (stdin included), renews the lease every third of its length while the command runs,
forwards Ctrl+C to the command, and releases afterwards, even if the command fails. Its own messages
go to stderr, so piping the command's output stays clean.

| Command | What it does |
|---|---|
| `acquire` | Take a lock. `--wait` retries (`--timeout` bounds it, `--poll` sets the interval). |
| `release` | Drop a lock you hold. `--force` releases someone else's. |
| `run` | Acquire, run a command, release. Default lease is 5 minutes (`--ttl`). |
| `status` | Print who holds a lock. Exit 0 if free, 1 if held. |
| `list` | Show all locks under a prefix (`-p`, default `locks/`). |
| `renew` | Restart a lock's lease. `--ttl` changes its length. |
| `watch` | Full-screen live dashboard. |
| `init` | Create the bucket and save it as your default. Safe to run again. |
| `clean` | Delete `dibs-*` buckets in your region. Asks first; skips non-empty ones unless `--force`. |

Aliases: `create`=acquire, `get`=status, `update`=renew, `delete`/`rm`=release, `ls`=list.

### Flags

| Flag | Meaning |
|---|---|
| `-b` | Bucket. Default: `$DIBS_BUCKET`, else the one saved by `init`. |
| `-k` | Lock key. Default `locks/default`. Each key is its own independent lock. |
| `-o` | Who you are. Default: git `user.email`, then `user.name`, then `user@host`. |
| `--ttl` | Lease length, like `5m`. An expired lock can be taken over. No `--ttl` means no expiry. |
| `--force` | Release or renew a lock someone else holds. |
| `-p` | `list`/`watch`: key prefix. `clean`: bucket-name prefix. |
| `--yes` | `clean`: skip the confirmation. |
| `--share` | `run`: publish the command and its recent output so `watch` can show it. |
| `--no-anim` | `watch`: skip the animations. |
| `--version` | Print the version (also `dibs version`). |

## For AI agents and parallel jobs

Anything that can run a shell command can use it. Give each lock a key for the thing being
protected, and give each agent its own `-o` name so the dashboard shows who holds what:

```sh
dibs run -k locks/deploy-prod -o agent-3 -- ./deploy.sh
dibs run -k locks/db-migrate  -o agent-7 -- ./migrate.sh
dibs run -k locks/repo/main   -o agent-1 -- git push origin main
```

Agents on the same key queue up and take turns. Agents on different keys never block each other.
A crashed agent can't deadlock the rest: its lease runs out and the next caller takes over.

![Three agents deploy to staging one at a time while dibs watch shows who holds the lock](demo/agents.gif)

<sub>Three agents all want `locks/staging`; the dashboard on top follows the lock from one to the next. Re-record with `DIBS_BUCKET=<an existing bucket> vhs demo/agents.tape` (needs vhs and tmux).</sub>

Tested: ten agents each claimed the next ID from a shared counter, with a few seconds of "work" inside
the critical section. Through `dibs run` they got IDs 1 to 10 with no duplicates. The same read, wait,
write loop with no lock lost two thirds of its updates.

For scripts that need exit codes: `acquire` and `status` exit 0 or 1, and `run` exits with its command's
code (127 if the command can't start).

## watch

A live full-screen dashboard of every lock, refreshing every second. Lease bars shift from green to
amber to red and glide when a lease is renewed.

| Key | Action |
|---|---|
| `↑` `↓` or mouse | Select a lock |
| `enter` | Open or close the selected lock's live output (see below) |
| `a` | Acquire a new lock (5-minute lease) |
| `r` | Release the selected lock (asks first) |
| `n` | Renew your own lock |
| `R` / `?` / `q` | Refresh now / more help / quit |

To see what a holder is doing, have it run `dibs run --share -- COMMAND`. That publishes the command and its
last 16 KB of output next to the lock (as `out/<key>`), and `enter` on its row in `watch` opens a live panel
under the table. The output is deleted when the lock is released. With `--share` the command's output goes
through a pipe, so it won't see a terminal.

Your own locks are marked with a star. Actions play an animation: the padlock drops and clicks shut
(with confetti) on acquire, pops open on release, rattles when a lock is already held, and gets
lockpicked when you release someone else's. Any key skips it, and `--no-anim` turns it off.

## How it works

- **Acquire** writes `{owner, acquired_at, ttl}` to the key with `If-None-Match: *`. Only one writer
  can create it; everyone else gets a precondition failure.
- **Takeover** of an expired lock uses `If-Match` on the old version's ETag, so exactly one contender wins.
- **Release** deletes with `If-Match` on the ETag it just read, so it can't remove a lock someone else
  has since taken. `run` adds the process ID to the owner for the same reason.
- **Config:** `init` saves the bucket and its region to `~/.config/dibs/bucket`.

### Taking a lock

A lock is one object. Every write is conditional, so S3 itself decides who wins. No two callers
can both succeed, and dibs never has to trust a client's clock to break a tie.

```mermaid
flowchart TD
    A["PUT locks/x<br/>If-None-Match: *"] -->|"200: you created it"| H(["Lock held"])
    A -->|"412: key already exists"| B["GET locks/x<br/>read owner, lease and ETag"]
    B -->|"404: released in the meantime"| A
    B -->|"lease still valid"| W{"--wait?"}
    W -->|"no"| X(["exit 1: held by someone else"])
    W -->|"yes: sleep 2s"| A
    B -->|"lease expired"| C["PUT locks/x<br/>If-Match: the ETag you read"]
    C -->|"200: you won the takeover"| H
    C -->|"412: someone got there first"| A
```

### Why release and renew match on the ETag

The ETag changes on every write. Release and renew send `If-Match` with the ETag they just read, so
they only act on the exact version they looked at. Here a holder that stalls past its lease can't
delete the lock of whoever took over:

```mermaid
sequenceDiagram
    participant A as Agent A
    participant S as S3 (locks/x)
    participant B as Agent B
    A->>S: PUT If-None-Match: * (lease 1m)
    S-->>A: 200, ETag e1
    Note over A: A stalls past its lease
    B->>S: GET locks/x
    S-->>B: owner A, expired, ETag e1
    B->>S: PUT If-Match: e1
    S-->>B: 200, ETag e2 (B holds the lock)
    A->>S: DELETE If-Match: e1
    S-->>A: 412 Precondition Failed
    Note over A,S: The ETag changed, so A can't remove B's lock
```

### What `dibs run` does

```mermaid
sequenceDiagram
    participant R as dibs run
    participant S as S3
    participant C as Your command
    R->>S: acquire (retry until free)
    S-->>R: lock created
    R->>C: start, terminal attached
    loop every lease / 3
        R->>S: GET, then PUT If-Match (renew the lease)
    end
    C-->>R: exits with code N
    R->>S: GET, then DELETE If-Match (release)
    Note over R: dibs run exits with code N
```

## Permissions

The lock keys need `s3:GetObject`, `s3:PutObject`, and `s3:DeleteObject`; `list` and `watch` also need
`s3:ListBucket`. `init` needs `s3:CreateBucket`. `clean` needs `s3:ListAllMyBuckets`,
`s3:ListBucketVersions`, `s3:DeleteObject`, `s3:DeleteObjectVersion`, and `s3:DeleteBucket`.

## Limits

- **Leases depend on clocks.** A holder that stalls past its lease (a frozen VM, a long pause) can still
  think it holds a lock someone else took over. For anything critical, make the protected resource reject
  stale holders too.
- **Waiters aren't shown.** Waiting writes nothing to the bucket, so `list` and `watch` only show the holder.
- **No queue order.** Waiters poll every 2 seconds, and whoever gets there first after a release wins.
- **One lock per key.** There are no shared (read) locks.

## Development

Lint with the strict [golangci-lint](https://golangci-lint.run/) config in `.golangci.yml`:

```sh
golangci-lint run
```

A [pre-commit](https://pre-commit.com/) hook runs it (plus a `go.mod` tidiness check and a few file-hygiene
checks) before every commit. Set it up once per clone:

```sh
pre-commit install
```

## Project layout

```
cmd/dibs/          main: flag parsing and dispatch
internal/lock/     the S3 mutex: acquire, takeover, release, renew, list, bucket cleanup
internal/cli/      the plain-text commands (acquire, release, run, status, list, renew, init, clean)
internal/tui/      the `watch` dashboard: theme, padlock animations, UI
internal/config/   saved default bucket, and git-identity owner detection
```
