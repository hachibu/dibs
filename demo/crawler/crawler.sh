#!/usr/bin/env bash
# One scripted crawler for the concurrency-limit demo. Usage: crawler.sh NAME START_DELAY_SECONDS SITE
# Act 1 crawls with no limit; act 2 crawls through a shared dibs semaphore.
name=$1
delay=$2
site=$3

say() { printf '\033[1;35m%s\033[0m: crawl the site\n' "$name"; printf '\033[2m$ %s\033[0m\n' "$1"; }

tmux wait-for go1
clear
sleep "$delay"
say "crawler -slots 0   # no limit"
"$DEMO_DIR/crawler" -slots 0 -max 10 -url "http://$site/" | sed -u 's/^ *[0-9.]*s  //'

tmux wait-for go2
clear
sleep "$delay"
say "crawler -slots 2   # 2 at once, shared through dibs"
"$DEMO_DIR/crawler" -b "$DEMO_BUCKET" -slots 2 -max 10 -url "http://$site/" 2>&1 | sed -u 's/^ *[0-9.]*s  //'
sleep 999
