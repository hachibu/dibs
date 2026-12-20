# dibs

Call dibs on anything. A global mutex for scripts, teams, and AI agents, built on one S3 bucket.
No server, no database: the lock is an object, and S3's conditional writes make sure only one
caller can create it.

![Three agents deploy to staging one at a time while dibs watch shows who holds the lock](demo/agents.gif)

## Install

```sh
go install github.com/hachibu/dibs/cmd/dibs@latest
dibs init   # creates a bucket and saves it as your default
```

Needs Go and AWS credentials with a region (`AWS_REGION` or `~/.aws/config`).
