#!/usr/bin/env bash
# Lays out the boards demo in tmux: the dibs dashboard on top, four agents below.
# Used by boards.tape; needs tmux and go. Starts the in-memory fake S3 from examples/fakes3
# (no AWS account needed) and gives the demo its own ~/.dibs/config.json.
S=boards
tmux kill-session -t "$S" 2>/dev/null

DEMO_DIR="${TMPDIR:-/tmp}/dibs-boards-demo"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"

go build -o "$DEMO_DIR/dibs" ./cmd/dibs || exit 1

go build -o "$DEMO_DIR/fakes3" ./examples/fakes3 || exit 1
"$DEMO_DIR/fakes3" >/dev/null 2>&1 &
fakes3_pid=$!
trap 'kill $fakes3_pid' EXIT
sleep 1
export AWS_ENDPOINT_URL_S3=http://127.0.0.1:9000 AWS_REGION=us-east-1 \
       AWS_ACCESS_KEY_ID=fake AWS_SECRET_ACCESS_KEY=fake

# A private home, so the demo's saved bucket (~/.dibs/config.json) never touches yours.
DEMO_HOME="$DEMO_DIR/home"
mkdir -p "$DEMO_HOME"
HOME="$DEMO_HOME" "$DEMO_DIR/dibs" init -b demo >/dev/null || exit 1

# Pass the environment explicitly: a tmux server that is already running will not inherit it.
env_args=(-e "PATH=$DEMO_DIR:$PATH" -e "DEMO_DIR=$DEMO_DIR" -e "DEMO_BOARDS=$DEMO_DIR/boards" -e "HOME=$DEMO_HOME")
for v in AWS_ENDPOINT_URL_S3 AWS_REGION AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY; do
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
