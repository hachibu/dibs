#!/usr/bin/env bash
# One scripted agent for the boards demo. Usage: agent.sh NAME PROGRAM START_DELAY_SECONDS
# Act 1 grabs board-0 without asking; act 2 takes the mutex of the first free board, one mutex per board.
name=$1
prog=$2
delay=$3
cd "$(dirname "$0")" || exit 1

say() { printf '\033[1;35m%s\033[0m: flash %s\n' "$name" "$prog"; printf '\033[2m$ %s\033[0m\n' "$1"; }

tmux wait-for go1
clear
sleep "$delay"
say "./flash.sh riscv-0 $prog"
./flash.sh riscv-0 "$prog"

tmux wait-for go2
clear
sleep "$delay"
say "dibs run -k boards/riscv-N -- ./flash.sh riscv-N $prog"
# One mutex per board. status finds a free one; dibs run takes its mutex, flashes, and unlocks.
# If another agent grabs the board first, dibs run just waits its turn.
while :; do
  for n in 0 1 2; do
    if dibs status -k "boards/riscv-$n" >/dev/null 2>&1; then
      dibs run -k "boards/riscv-$n" -o "$name" --ttl 1m -- ./flash.sh "riscv-$n" "$prog"
      sleep 999
    fi
  done
  echo "  all boards busy, waiting..."
  sleep 1
done
