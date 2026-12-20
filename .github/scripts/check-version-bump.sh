#!/usr/bin/env bash
# Fails unless VERSION is a vX.Y.Z higher than the base branch's VERSION and every existing tag.
# Usage: check-version-bump.sh <base-ref>   (e.g. origin/main)
set -euo pipefail

base_ref=${1:?base ref required}
semver='^v[0-9]+\.[0-9]+\.[0-9]+$'

new=$(tr -d '[:space:]' < VERSION 2>/dev/null || true)
if [[ ! $new =~ $semver ]]; then
  echo "::error file=VERSION::VERSION must hold a version like v1.2.3, found '${new}'"
  exit 1
fi

old=$(git show "${base_ref}:VERSION" 2>/dev/null | tr -d '[:space:]' || true)
latest_tag=$(git tag --list 'v*' --sort=-v:refname | head -n1)

# Highest of the base branch's VERSION and the latest tag.
floor=$(printf '%s\n' "$old" "$latest_tag" | grep -E "$semver" | sort -V | tail -n1 || true)

if [[ -n $floor ]]; then
  if [[ $new == "$floor" ]] || [[ $(printf '%s\n%s\n' "$new" "$floor" | sort -V | tail -n1) != "$new" ]]; then
    echo "::error file=VERSION::Bump VERSION in this PR: it is ${new}, but it must be higher than ${floor} (base VERSION: ${old:-none}, latest tag: ${latest_tag:-none})"
    exit 1
  fi
fi

echo "VERSION bumped: ${floor:-none} -> ${new}"
