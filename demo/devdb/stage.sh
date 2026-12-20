#!/usr/bin/env bash
# Lays out the dev-database demo in tmux: the dibs dashboard on top, three agents below.
# Used by devdb.tape; needs tmux, go and sqlite3.
# Needs a real bucket (run `dibs init` first) and AWS credentials. It uses locks named locks/devdb,
# which are deleted when each run finishes.
S=devdb
tmux kill-session -t "$S" 2>/dev/null

# A fixed folder that is wiped on each run, so renders never leave stray files behind.
DEMO_DIR="${TMPDIR:-/tmp}/dibs-devdb-demo"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"
DEMO_DB="$DEMO_DIR/dev.db"

go build -o "$DEMO_DIR/dibs" ./cmd/dibs || exit 1

# Fail fast if there is no saved bucket or no working AWS credentials.
"$DEMO_DIR/dibs" list >/dev/null 2>&1 || { echo "demo needs a bucket and AWS credentials: run 'dibs init' first (see README)"; exit 1; }

# Pass the environment explicitly: a tmux server that is already running will not inherit it.
env_args=(-e "PATH=$PATH" -e "DEMO_DIR=$DEMO_DIR" -e "DEMO_DB=$DEMO_DB")
for v in AWS_PROFILE AWS_REGION AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_ENDPOINT_URL_S3; do
  [ -n "${!v}" ] && env_args+=(-e "$v=${!v}")
done

tmux -f /dev/null new-session -d -s "$S" "${env_args[@]}" "$DEMO_DIR/dibs watch -p locks/devdb -o observer"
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
tmux set -t "$S" pane-border-format "#{?pane_title, #{pane_title} ,}"
tmux set -t "$S" pane-border-style "fg=#585b70"
tmux set -t "$S" pane-active-border-style "fg=#cba6f7"
tmux select-pane -t "$S:0.0" -T ""
tmux select-pane -t "$S:0.1" -T "agent-1"
tmux select-pane -t "$S:0.2" -T "agent-2"
tmux select-pane -t "$S:0.3" -T "agent-3"
tmux select-pane -t "$S:0.0"
tmux attach -t "$S"
