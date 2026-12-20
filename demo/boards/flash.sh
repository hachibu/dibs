#!/usr/bin/env bash
# A stand-in for flashing a RISC-V board. Usage: flash.sh BOARD PROGRAM
# Each "board" is a file holding the program on it, so two agents flashing the same board
# clobber each other.
board=${1:?usage: flash.sh BOARD PROGRAM}
prog=${2:?usage: flash.sh BOARD PROGRAM}
f="${DEMO_BOARDS:?set DEMO_BOARDS to a scratch folder}/$board"
mkdir -p "$DEMO_BOARDS"

echo "  flashing $prog to $board..."
echo "$prog" >"$f"
sleep 1.5
echo "  running tests on $board..."
sleep 1.5
if [ "$(cat "$f")" = "$prog" ]; then
  printf '  \033[1;32m✓ %s passed\033[0m\n' "$prog"
else
  printf '  \033[1;31m✗ FAILED: %s now runs %s\033[0m\n' "$board" "$(cat "$f")"
  exit 1
fi
