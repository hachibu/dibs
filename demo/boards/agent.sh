#!/usr/bin/env bash
# One scripted agent for the boards demo. Usage: agent.sh NAME PROGRAM START_DELAY_SECONDS
# Act 1 grabs board-0 without asking; act 2 takes a slot of a 3-slot semaphore and flashes the board that slot names.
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
say "dibs run --slots 3 -k boards/riscv -- ./flash.sh riscv-\$DIBS_SLOT $prog"
# The three boards are a three-slot semaphore: dibs run waits for a free slot, and tells the
# command which one it won in DIBS_SLOT. That is the board to flash.
"$DEMO_DIR/dibs" run --slots 3 -k boards/riscv -o "$name" --ttl 1m -- sh -c './flash.sh "riscv-$DIBS_SLOT" "$1"' sh "$prog"
sleep 999
