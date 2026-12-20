#!/usr/bin/env bash
# Lays out the concurrency-limit demo in tmux: a site that handles 2 requests at once and the dibs dashboard on top, three
# crawlers below. Used by crawler.tape; needs tmux and go.
# Needs a real bucket (run `dibs init` first) and AWS credentials. It uses locks named crawl/<host>/slot-N,
# which are deleted when each run finishes.
S=crawler
tmux kill-session -t "$S" 2>/dev/null

DEMO_DIR="${TMPDIR:-/tmp}/dibs-crawler-demo"
rm -rf "$DEMO_DIR"
mkdir -p "$DEMO_DIR"

go build -o "$DEMO_DIR/crawler" ./demo/crawler || exit 1
go build -o "$DEMO_DIR/dibs" ./cmd/dibs || exit 1

# Fail fast if there is no saved bucket or no working AWS credentials.
"$DEMO_DIR/dibs" list >/dev/null 2>&1 || { echo "demo needs a bucket and AWS credentials: run 'dibs init' first (see README)"; exit 1; }

bucket=$(sed -n 's/.*"bucket": *"\([^"]*\)".*/\1/p' "$HOME/.dibs/config.json" 2>/dev/null)
[ -n "$bucket" ] || { echo "no saved bucket in ~/.dibs/config.json: run 'dibs init' first (see README)"; exit 1; }

# Pass the environment explicitly: a tmux server that is already running will not inherit it.
env_args=(-e "PATH=$DEMO_DIR:$PATH" -e "DEMO_DIR=$DEMO_DIR" -e "DEMO_BUCKET=$bucket")
for v in AWS_PROFILE AWS_REGION AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_ENDPOINT_URL_S3; do
  [ -n "${!v}" ] && env_args+=(-e "$v=${!v}")
done

SITE=127.0.0.1:8080
tmux -f /dev/null new-session -d -s "$S" -x 200 -y 50 "${env_args[@]}" \
  "$DEMO_DIR/crawler -serve $SITE -slots 2 2>&1 | sed -u 's/^[0-9\/]* [0-9:]* //'"
site=$(tmux display -p -t "$S" '#{pane_id}')
c1=$(tmux split-window -v -p 55 -P -F '#{pane_id}' -t "$site" "bash demo/crawler/crawler.sh crawler-1 0 $SITE")
dash=$(tmux split-window -h -p 60 -P -F "#{pane_id}" -t "$site" "$DEMO_DIR/dibs watch -p crawl/ -o observer")
c2=$(tmux split-window -h -p 67 -P -F '#{pane_id}' -t "$c1" "bash demo/crawler/crawler.sh crawler-2 1 $SITE")
c3=$(tmux split-window -h -p 50 -P -F '#{pane_id}' -t "$c2" "bash demo/crawler/crawler.sh crawler-3 2 $SITE")

tmux set -t "$S" status-style "bg=#1e1e2e,fg=#a6adc8"
tmux set -t "$S" status-left " act 1: three crawlers, one site that can handle 2 requests at once, no limit "
tmux set -t "$S" status-left-length 120
tmux set -t "$S" status-right ""
tmux set -t "$S" status-justify left
tmux setw -t "$S" window-status-format ""
tmux setw -t "$S" window-status-current-format ""
tmux set -t "$S" pane-border-status top
tmux set -t "$S" pane-border-format "#{?pane_title, #{pane_title} ,}"
tmux set -t "$S" pane-border-style "fg=#585b70"
tmux set -t "$S" pane-active-border-style "fg=#cba6f7"
tmux select-pane -t "$site" -T "the site: handles 2 requests at once"
tmux select-pane -t "$dash" -T ""
tmux select-pane -t "$c1" -T "crawler-1"
tmux select-pane -t "$c2" -T "crawler-2"
tmux select-pane -t "$c3" -T "crawler-3"
tmux select-pane -t "$dash"
tmux attach -t "$S"
