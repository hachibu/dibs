#!/usr/bin/env bash
# Prints the next release version: the latest vX.Y.Z tag with one part raised.
# Usage: next-version.sh [patch|minor|major]   (default patch; from v0.0.0 if there is no tag)
# Needs the tags (actions/checkout with fetch-depth: 0, or git fetch --tags).
set -euo pipefail

bump=${1:-patch}
latest=$(git tag --list 'v*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n1 || true)
IFS=. read -r major minor patch <<<"${latest:-v0.0.0}"
major=${major#v}

case $bump in
  major) echo "v$((major + 1)).0.0" ;;
  minor) echo "v${major}.$((minor + 1)).0" ;;
  patch) echo "v${major}.${minor}.$((patch + 1))" ;;
  *)
    echo "next-version.sh: the bump must be patch, minor or major, not '${bump}'" >&2
    exit 2
    ;;
esac
