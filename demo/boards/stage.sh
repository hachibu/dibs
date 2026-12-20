#!/usr/bin/env bash
# Lays out the boards demo in tmux: the dibs dashboard on top, four agents below.
# Used by boards.tape; needs tmux and go.
# Needs a real bucket (run `dibs init` first) and AWS credentials. It uses locks named boards/riscv-N,
# which are deleted when each run finishes.
S=boards
tmux kill-session -t "$S" 2>/dev/null

DEMO_DIR="${TMPDIR:-/tmp}/dibs-boards-demo"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"

go build -o "$DEMO_DIR/dibs" ./cmd/dibs || exit 1

# Fail fast if there is no saved bucket or no working AWS credentials.
"$DEMO_DIR/dibs" list >/dev/null 2>&1 || { echo "demo needs a bucket and AWS credentials: run 'dibs init' first (see README)"; exit 1; }

# Pass the environment explicitly: a tmux server that is already running will not inherit it.
env_args=(-e "PATH=$DEMO_DIR:$PATH" -e "DEMO_DIR=$DEMO_DIR" -e "DEMO_BOARDS=$DEMO_DIR/boards")
for v in AWS_PROFILE AWS_REGION AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_ENDPOINT_URL_S3; do
  [ -n "${!v}" ] && env_args+=(-e "$v=${!v}")
done

tmux -f /dev/null new-session -d -s "$S" -x 200 -y 50 "${env_args[@]}" "$DEMO_DIR/dibs watch -p boards/ -o observer"
dash=$(tmux display -p -t "$S" '#{pane_id}')
j1=$(tmux split-window -v -p 50 -P -F '#{pane_id}' -t "$dash" "bash demo/boards/agent.sh agent-1 blinky riscv-0 0")
j2=$(tmux split-window -h -p 75 -P -F '#{pane_id}' -t "$j1" "bash demo/boards/agent.sh agent-2 uart riscv-0 0.3")
j3=$(tmux split-window -h -p 67 -P -F '#{pane_id}' -t "$j2" "bash demo/boards/agent.sh agent-3 spi riscv-1 0.6")
j4=$(tmux split-window -h -p 50 -P -F '#{pane_id}' -t "$j3" "bash demo/boards/agent.sh agent-4 i2c riscv-1 0.9")

tmux set -t "$S" status-style "bg=#1e1e2e,fg=#a6adc8"
tmux set -t "$S" status-left " act 1: four agents, two RISC-V boards, two agents per board, no locks "
tmux set -t "$S" status-left-length 120
tmux set -t "$S" status-right ""
tmux set -t "$S" status-justify left
tmux setw -t "$S" window-status-format ""
tmux setw -t "$S" window-status-current-format ""
tmux set -t "$S" pane-border-status top
tmux set -t "$S" pane-border-format "#{?pane_title, #{pane_title} ,}"
tmux set -t "$S" pane-border-style "fg=#585b70"
tmux set -t "$S" pane-active-border-style "fg=#cba6f7"
tmux select-pane -t "$dash" -T ""
for i in 1 2 3 4; do
  eval "tmux select-pane -t \"\$j$i\" -T agent-$i"
done
tmux select-pane -t "$dash"
tmux attach -t "$S"
