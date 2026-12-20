#!/usr/bin/env bash
# Lays out the dev-database demo in tmux: the dibs dashboard on top, three agents below.
# Used by devdb.tape; needs tmux and dibs on PATH, and DIBS_BUCKET set.
S=devdb
tmux kill-session -t "$S" 2>/dev/null

# A fixed folder that is wiped on each run, so renders never leave stray files behind.
DEMO_DIR="${TMPDIR:-/tmp}/dibs-devdb-demo"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"
DEMO_DB="$DEMO_DIR/dev.db"

# Pass the environment explicitly: a tmux server that is already running will not inherit it.
env_args=(-e "PATH=$PATH" -e "DEMO_DB=$DEMO_DB")
[ -n "$DIBS_BUCKET" ] && env_args+=(-e "DIBS_BUCKET=$DIBS_BUCKET")

tmux -f /dev/null new-session -d -s "$S" "${env_args[@]}" "dibs watch -o observer"
tmux split-window -v -p 50 -t "$S:0.0" "bash demo/devdb/agent.sh agent-1 0"
tmux split-window -h -p 67 -t "$S:0.1" "bash demo/devdb/agent.sh agent-2 1"
tmux split-window -h -p 50 -t "$S:0.2" "bash demo/devdb/agent.sh agent-3 2"

tmux set -t "$S" status-style "bg=#1e1e2e,fg=#a6adc8"
tmux set -t "$S" status-left " act 1: three agents, one shared dev database, no lock "
tmux set -t "$S" status-left-length 120
tmux set -t "$S" status-right ""
tmux set -t "$S" status-justify left
tmux setw -t "$S" window-status-format ""
tmux setw -t "$S" window-status-current-format ""
tmux set -t "$S" pane-border-status top
tmux set -t "$S" pane-border-format " #{pane_title} "
tmux set -t "$S" pane-border-style "fg=#585b70"
tmux set -t "$S" pane-active-border-style "fg=#cba6f7"
tmux select-pane -t "$S:0.0" -T "dibs watch: what everyone sees"
tmux select-pane -t "$S:0.1" -T "agent-1"
tmux select-pane -t "$S:0.2" -T "agent-2"
tmux select-pane -t "$S:0.3" -T "agent-3"
tmux select-pane -t "$S:0.0"
exec tmux attach -t "$S"
