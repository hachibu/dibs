# AGENTS.md

Notes for coding agents working on dibs. The README covers what dibs is and how to use it;
this file covers how it is built and how to change it.

## Layout

- `cmd/dibs`: the CLI entry point. Parses flags, builds a store, dispatches. Only `main` exits.
- `internal/cli`: the plain, scriptable commands (acquire, release, run, status, list, renew,
  init).
- `internal/tui`: the `dibs watch` full-screen dashboard (bubbletea, lipgloss).
- `internal/lock`: the lock engine on S3 conditional writes (`If-None-Match: *`, `If-Match`).
- `internal/config`: the saved default bucket and owner detection.
- `internal/s3test`: an in-memory S3 server for tests (`s3test.New()`), named like `httptest`.
  It serves only what dibs uses.
- `internal/clocktest`: a fake clock you advance by hand, so expiry tests don't sleep.
- `pkg/dibs`: the public Go SDK (Mutex, Semaphore, Lease). Changing its exported API is a
  breaking change for importers.
- `demo/`: the README's demo GIFs (VHS `.tape` files) and the crawler example program.

## How the lock works

A lock is one S3 object holding JSON: owner, `acquired_at` and a TTL. It uses S3's conditional
writes: `If-None-Match: *` creates it (exactly one contender wins), and `If-Match` on the
object's ETag (its version) takes over an expired lock, renews it or deletes it. Release also
uses `If-Match`, so a holder that stalled past its lease can't delete the lock of whoever took
over. A semaphore of N slots is N such objects at `KEY/slot-0` ... `KEY/slot-(N-1)`; an acquire
is one pass over them from a random start.

Expiry is judged by each client's own clock (`acquired_at + TTL`), which is why the spec in
`spec/` bounds clock skew plus the longest freeze by a margin. The SDK lease
(`pkg/dibs/lease.go`) and `dibs run` renew every TTL/3 and treat the lock as lost at its
deadline, even with a renewal in flight. `dibs run` then sends SIGTERM, SIGKILL 10s later, and
exits 75 without releasing.

## Checks

| Command | What it runs |
|---|---|
| `make test` | Every offline test: race detector, property (model) tests, fuzz seeds, the S3 contract test against `s3test`, the spec replay (`TestSpecTraces`, below), goleak. |
| `make unit` | `go test -race` without the `integration` build tag. |
| `make lint` | golangci-lint (nearly every linter, see `.golangci.yml`), nilaway, actionlint, `go mod tidy -diff`. |
| `make check` | `make lint` and `make test`. Run it before pushing. |
| `make api` | gorelease against the latest tag: lists API changes and fails unless the next release (`BUMP=patch`, the default, or `minor`/`major`) is a valid version for them (enforced from v1). Needs a clean working tree (commit first). |
| `make vuln` | govulncheck. Runs in CI, not in pre-commit (it needs the network). It also flags the Go standard library, so keep the `go` line in `go.mod` on the latest patch release. |
| `make fuzz FUZZTIME=1m` | Fuzzes every target. `make fuzz-one PKG=./internal/lock FUZZ=FuzzDecode` fuzzes one. CI fuzzes every target nightly and opens an issue on a crash. |
| `make tla` | TLC on the TLA+ specs of the mutex and semaphore protocols (`spec/`, see its README); `make tla-mutex` or `make tla-semaphore` checks one, `TLA_ONLY=<regex> make tla` chosen configs. Needs Java 11+; runs in CI in parallel shards gated by one `tla` job, not in pre-commit. |
| `TestSpecTraces` | In `internal/lock`, part of `make test`. Replays behaviours of the TLA+ spec, written by TLC (`internal/lock/testdata/spectraces/`), against `lock.Store` on `s3test`, and fails at the first step where the code's request, result or S3 object differs from the spec's. |
| `make spec-traces` | Regenerates that committed corpus (fixed seed, so it is reproducible; needs Java 11+). `make spec-replay` replays a fresh random batch instead; the `tla` CI job runs it with a new seed each time (`SEED=n` repeats one). |
| `make integration BUCKET=x` | The contract test against a real S3 bucket. Needs AWS credentials. CI runs it nightly and on pushes to `main` once configured (see `docs/ci-aws-setup.md`). |

Pre-commit runs golangci-lint, nilaway, `make test`, `go mod tidy -diff` and actionlint. Never
skip it with `--no-verify`; fix what it reports.

Set up with `pre-commit install`. `make test BUCKET=my-bucket` also runs the contract test
against a real bucket; it needs AWS credentials and creates and removes objects under a unique
`dibs-contract-test/` prefix. CI runs it nightly and on pushes to `main` once AWS is set up;
see `docs/ci-aws-setup.md`.

## Making a change

`main` is protected: no direct pushes, no bypass, squash merges only, signed commits.

1. Branch from the latest `main`.
2. Don't pick a version: the release workflow does when the PR merges. It raises the latest
   tag's patch, or its minor or major if the PR has a `release:minor` or `release:major` label.
   Label `release:minor` for new features or anything that breaks `pkg/dibs` while dibs is v0.
   The `version` check runs `make api` (gorelease) with that bump, comparing the module's
   exported API with the latest tag. While the latest tag is v0 it only lists API changes;
   from v1, adding to the API needs `release:minor` and breaking it is rejected (that needs a
   new `/v2` module path).
3. Write the PR description as release notes: it becomes the GitHub release's notes when the
   PR merges. Use `## Added`, `## Changed`, `## Fixed` and `## Internal` sections, and end
   with a line saying whether the command line or the public Go SDK changed.
4. The PR needs the required checks (`test`, `lint`, `version`, `tla`) to pass. It doesn't
   need to be up to date with `main`. `tla` runs TLC only when the PR changes `spec/`, the lock
   code or the TLA+ tooling, and then takes a few minutes: run `make tla` locally first.
5. On merge, CI runs `make test`, tags the next version, publishes the GitHub release, and
   checks that `go install github.com/hachibu/dibs/cmd/dibs@<tag>` works and reports that
   version.

Things that catch people out:

- The mutex protocol in `internal/lock` (`TryAcquire`, `Renew`, `Release`: which requests,
  their conditions, how each answer is handled) is specified in `spec/Mutex.tla`. A change to
  it must change the spec too: update `spec/`, run `make tla`, then `make spec-traces` to
  regenerate the behaviours `TestSpecTraces` replays, and commit them. If the replay fails
  after a code change, the code no longer does what the spec says; fix the code, or the spec
  if the change is intended.

- Don't stack a PR on another PR's branch: deleting the base branch on merge closes the stacked
  PR for good.
- Tags are created by CI. Run `git fetch --tags` after a release, or local builds will report
  an older version.
- Each merge to `main` is released, Dependabot's included. If merges land while a release is
  running, the next release covers all of them, with their notes merged.

## Code style

The code follows the [Uber Go style guide](https://github.com/uber-go/guide), and the linters
enforce most of it.

- Lines are at most 99 characters. `golangci-lint fmt ./...` wraps code (golines), but not
  comments or strings. When golines wraps a call, check that any `//nolint` comment is still on
  the line it applies to; if not, put it on its own line above the statement.
- Exit only in `main`: return errors (the CLI uses `exitError` to carry an exit code), and
  parse flags with `flag.ContinueOnError`.
- No mutable package-level variables. The dashboard's colors, styles and animation frames are
  the only exception, excluded by path in `.golangci.yml`.
- A type's exported methods come before its unexported ones, and a constructor comes right
  after its type.
- `//nolint` needs a linter name and a reason: `//nolint:gosec // why`.
- Every test package has a `TestMain` that calls `goleak.VerifyTestMain`. Tests that take a
  lease must release it, or goleak fails the package.
- Use `s3test` and `clocktest` rather than mocks: they are working fakes, so the same contract
  test runs against them and against real S3.
- User-facing CLI output is plain text written with `fmt` to stdout or stderr; there is no
  logging library.
