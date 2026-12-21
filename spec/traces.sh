#!/usr/bin/env bash
# Writes behaviours of spec/MutexTrace.tla, one .ndjson file each, for internal/lock's
# TestSpecTraces to replay against the code (spec/README.md, "Replaying behaviours").
#
# Usage: spec/traces.sh <tla2tools.jar> <metadir> <outdir> <behaviours per config> <seed> [find]
#
# Random behaviours: TLC's simulation mode, once per config below, into outdir/<subdir>.
# TLC runs with one worker, so a seed always writes the same behaviours.
# With "find": also a shortest behaviour reaching each step in `targets`, by model
# checking MutexTraceFind.cfg (or the config a target names), into outdir/found. Each subdirectory is emptied first.
set -euo pipefail

jar=${1:?path to tla2tools.jar required}
meta=${2:?metadir required}
out=${3:?outdir required}
num=${4:?behaviours per config required}
seed=${5:?seed required}
find=${6:-}

# TLC runs in each output directory (Emit and Find write to relative paths), so make
# every path absolute.
spec=$(cd "$(dirname "$0")" && pwd)
jar=$(cd "$(dirname "$jar")" && pwd)/$(basename "$jar")
mkdir -p "$meta" "$out"
meta=$(cd "$meta" && pwd)
out=$(cd "$out" && pwd)

# config | subdirectory | added to the seed, so the configs make different choices
configs=(
  "MutexTrace|unique|0"
  "MutexTraceTwins|twins|1"
)

# Steps that random behaviours seldom reach; "<action> <outcome>", as in the traces,
# then "|<config>" if not MutexTraceFind.
targets=(
  "RelDel release_race"
  "RelDel not_held"
  "RenPut renew_race"
  "RenPut no_such_key"
  "RenGet not_held"
  "RelGet not_held"
  "RenGet held|MutexTraceFindFreeze"
)

# tlc <dir> <metadir name> <args...>: runs TLC in dir; prints its output if it fails
# with an exit code other than the ones listed in $ok.
tlc() {
  local dir=$1 name=$2 log code
  shift 2
  log=$(mktemp)
  set +e
  (cd "$dir" && java -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 -noGenerateSpecTE \
    -deadlock -metadir "$meta/$name" "$@") >"$log" 2>&1
  code=$?
  set -e
  rm -rf "${meta:?}/$name"
  if [[ " $ok " != *" $code "* ]]; then
    echo "FAIL $name: TLC exited $code"
    cat "$log"
    rm -f "$log"
    exit 1
  fi
  rm -f "$log"
}

for entry in "${configs[@]}"; do
  IFS='|' read -r cfg sub offset <<<"$entry"
  dir="$out/$sub"
  rm -rf "$dir"
  mkdir -p "$dir"
  # -deadlock: a behaviour ends where TraceNext is disabled (MaxSteps, or nothing left
  # to do), which is not an error here. -depth only needs to exceed MaxSteps.
  ok=0 tlc "$dir" "$cfg" -seed "$((seed + offset))" -depth 1000 -simulate "num=$num" \
    -config "$spec/$cfg.cfg" "$spec/MutexTrace.tla"
  got=$(find "$dir" -name 'behaviour-*.ndjson' | wc -l | tr -d ' ')
  if [[ $got -ne $num ]]; then
    echo "FAIL $cfg: wrote $got behaviours, want $num"
    exit 1
  fi
  echo "ok   $cfg: $got behaviours in $dir (seed $((seed + offset)))"
done

if [[ $find == find ]]; then
  dir="$out/found"
  rm -rf "$dir"
  mkdir -p "$dir"
  for entry in "${targets[@]}"; do
    target=${entry%%|*}
    base=MutexTraceFind
    [[ $entry == *"|"* ]] && base=${entry#*|}
    cfg="$meta/$base-${target// /-}.cfg"
    sed "s/^    Target = .*/    Target = \"$target\"/" "$spec/$base.cfg" >"$cfg"
    # Find fails (exit 12, an invariant violated) once it has written the behaviour.
    ok=12 tlc "$dir" "$base" -config "$cfg" "$spec/MutexTrace.tla"
    rm -f "$cfg"
    file="$dir/behaviour-${target// /-}.ndjson"
    if [[ ! -s $file ]]; then
      echo "FAIL $base: no behaviour reaches \"$target\""
      exit 1
    fi
    echo "ok   $base: $(($(wc -l <"$file") - 1)) steps to \"$target\" in $file"
  done
fi
