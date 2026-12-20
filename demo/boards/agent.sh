#!/usr/bin/env bash
# One scripted agent for the boards demo. Usage: agent.sh NAME PROGRAM BOARD START_DELAY_SECONDS
# Act 1 flashes the board without asking; act 2 takes that board's lock first.
name=$1
prog=$2
board=$3
delay=$4
cd "$(dirname "$0")" || exit 1

say() { printf '\033[1;35m%s\033[0m: flash %s to %s\n' "$name" "$prog" "$board"; printf '\033[2m$ %s\033[0m\n' "$1"; }

tmux wait-for go1
clear
sleep "$delay"
say "./flash.sh $board $prog"
./flash.sh "$board" "$prog"

tmux wait-for go2
clear
sleep "$delay"
say "dibs run -k boards/$board -- ./flash.sh $board $prog"
# One mutex per board: whoever holds it flashes; the other agent waits its turn.
"$DEMO_DIR/dibs" run -k "boards/$board" -o "$name" --ttl 1m -- ./flash.sh "$board" "$prog"
sleep 999
