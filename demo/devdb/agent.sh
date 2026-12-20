#!/usr/bin/env bash
# One scripted "agent" for the dev-database demo. Usage: agent.sh NAME START_DELAY_SECONDS
# Act 1 runs the tests with no lock; act 2 runs them through dibs.
name=$1
delay=$2
cd "$(dirname "$0")" || exit 1

say() { printf '\033[1;35m%s\033[0m: run the tests\n' "$name"; printf '\033[2m$ %s\033[0m\n' "$1"; }

tmux wait-for go1
clear
sleep "$delay"
say "./test.sh"
./test.sh "$name"

tmux wait-for go2
clear
sleep "$delay"
say "dibs run locks/devdb -- ./test.sh"
"$DEMO_DIR/dibs" run locks/devdb --share -o "$name" --ttl 1m -- ./test.sh "$name"
sleep 999
