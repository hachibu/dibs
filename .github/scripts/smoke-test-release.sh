#!/usr/bin/env bash
# Checks a released tag works the way users get it: through the public Go proxy.
#   1. go install github.com/hachibu/dibs/cmd/dibs@<version>; `dibs version` prints "dibs <version>".
#   2. A fresh module can `go get github.com/hachibu/dibs@<version>` and build against pkg/dibs.
# Runs in a temp dir outside any checkout with its own GOBIN, GOPATH and module cache.
# The proxy can lag a fresh tag, so each step retries with backoff until the budget runs out.
#
# Usage: smoke-test-release.sh <version>   (e.g. v1.2.3)
# Env:   SMOKE_RETRY_BUDGET  seconds to keep retrying each step (default 300)
set -euo pipefail

version=${1:?version required, e.g. v1.2.3}
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "::error::version must look like v1.2.3, found '${version}'"
  exit 1
fi
budget=${SMOKE_RETRY_BUDGET:-300}
module=github.com/hachibu/dibs

work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

# Public proxy and checksum database, nothing borrowed from the caller's environment.
export GOPATH="$work/gopath" GOBIN="$work/bin" GOMODCACHE="$work/gopath/pkg/mod"
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
export GONOPROXY='' GONOSUMDB='' GOPRIVATE='' GOWORK=off GOTOOLCHAIN=auto
cd "$work"

# retry <description> <command...>: runs the command until it succeeds or the budget is spent.
retry() {
  local what=$1
  shift
  local start=$SECONDS delay=5 attempt=1
  while true; do
    if "$@"; then
      return 0
    fi
    local elapsed=$((SECONDS - start))
    if ((elapsed + delay > budget)); then
      echo "::error::${what} failed for ${version} after ${attempt} attempts over ${elapsed}s"
      return 1
    fi
    echo "${what} failed (attempt ${attempt}); retrying in ${delay}s"
    sleep "$delay"
    attempt=$((attempt + 1))
    delay=$((delay * 2 > 60 ? 60 : delay * 2))
  done
}

install_cli() {
  go install "${module}/cmd/dibs@${version}"
}

get_sdk() {
  go get "${module}@${version}"
}

echo "== go install ${module}/cmd/dibs@${version}"
retry "go install ${module}/cmd/dibs@${version}" install_cli

got=$("$GOBIN/dibs" version)
want="dibs ${version}"
if [[ $got != "$want" ]]; then
  echo "::error::dibs version printed '${got}', want '${want}'"
  exit 1
fi
echo "ok: ${got}"

echo "== go get ${module}@${version} and build against pkg/dibs"
mkdir -p "$work/smoke"
cd "$work/smoke"
go mod init smoke
cat > main.go <<'GO'
package main

import (
	"fmt"

	"github.com/hachibu/dibs/pkg/dibs"
)

func main() {
	var opt dibs.Option = dibs.WithOwner("smoke")
	fmt.Println(opt != nil)
}
GO
retry "go get ${module}@${version}" get_sdk
# Proxy lag is past once go get succeeds; a failure from here on is a real break for importers.
if ! go mod tidy || ! go build -o smoke . || ! ./smoke >/dev/null; then
  echo "::error::a fresh module could not build against ${module}/pkg/dibs@${version}"
  exit 1
fi
resolved=$(go list -m -f '{{.Version}}' "$module")
if [[ $resolved != "$version" ]]; then
  echo "::error::smoke module resolved ${module}@${resolved}, want ${version}"
  exit 1
fi
echo "ok: ${module}/pkg/dibs@${version} builds for importers"
