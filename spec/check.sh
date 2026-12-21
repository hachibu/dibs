#!/usr/bin/env bash
# Model-checks spec/Mutex.tla and spec/Semaphore.tla with TLC under every config
# (each config checks the spec its name starts with) and checks each outcome:
# the "should pass" configs must pass, and the others must fail with exactly the
# expected violation, so a change that makes them pass (or fail differently) is caught.
# Usage: spec/check.sh <path to tla2tools.jar> <metadir> [only [skip]]
# only, skip: extended regexes over config names. Only configs matching `only` and not
# matching `skip` are checked ("Mutex" checks the mutex spec's); CI shards them this way.
set -euo pipefail

jar=${1:?path to tla2tools.jar required}
meta=${2:?metadir required}
only=${3:-}
skip=${4:-}
cd "$(dirname "$0")"

# config | expected: "pass", or the line TLC prints for the expected violation
checks=(
  "Mutex|pass"
  "MutexSafe|pass"
  "MutexMargin|pass"
  "MutexCaveat|Invariant MutualExclusion is violated"
  "MutexSkew|Invariant MutualExclusion is violated"
  "MutexSharedOwner|Action property NoStaleDelete is violated"
  "MutexSanity|Action property NoTakeover is violated"
  "Semaphore|pass"
  "SemaphoreSafe|pass"
  "SemaphoreMargin|pass"
  "SemaphoreLive|pass"
  "SemaphoreCaveat|Invariant BeliefAtMostN is violated"
  "SemaphoreSkew|Invariant BeliefAtMostN is violated"
  "SemaphoreLostReply|pass"
  "SemaphoreWide|Invariant AtMostN is violated"
  "SemaphoreStarve|Temporal property NoStarvation was violated"
  "SemaphoreSanity|Action property NoTakeover is violated"
  "SemaphoreFull|Invariant NeverFull is violated"
)

failed=0
ran=0
for check in "${checks[@]}"; do
  cfg=${check%%|*}
  want=${check#*|}
  spec=Mutex
  [[ $cfg == Semaphore* ]] && spec=Semaphore
  [[ -n $only && ! $cfg =~ $only ]] && continue
  [[ -n $skip && $cfg =~ $skip ]] && continue
  ran=$((ran + 1))
  log=$(mktemp)
  start=$SECONDS
  set +e
  java -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers auto -noGenerateSpecTE \
    -metadir "$meta/$cfg" -config "$cfg.cfg" "$spec.tla" >"$log" 2>&1
  code=$?
  set -e
  rm -rf "${meta:?}/$cfg"
  states=$(grep -Eo '[0-9,]+ distinct states found' "$log" | tail -n1 || true)
  took=$((SECONDS - start))

  if [[ $want == pass ]]; then
    if [[ $code -eq 0 ]] && grep -q 'No error has been found' "$log"; then
      echo "ok   $cfg: passes (${states:-? distinct states}, ${took}s)"
    else
      echo "FAIL $cfg: expected to pass, TLC exited $code"
      cat "$log"
      failed=1
    fi
  else
    # 12: an invariant is violated, 13: a (temporal or action) property is.
    if [[ $code -eq 12 || $code -eq 13 ]] && grep -qF "Error: $want." "$log"; then
      echo "ok   $cfg: fails as expected: $want (${took}s)"
    else
      echo "FAIL $cfg: expected \"$want\", TLC exited $code"
      cat "$log"
      failed=1
    fi
  fi
  rm -f "$log"
done

if [[ $ran -eq 0 ]]; then
  echo "FAIL no config matches only='${only}' skip='${skip}'"
  exit 1
fi

exit "$failed"
