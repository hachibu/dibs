#!/usr/bin/env bash
# One scripted crawler for the rate-limit demo. Usage: crawler.sh NAME START_DELAY_SECONDS SITE
# Act 1 crawls with no limit; act 2 crawls through a shared dibs rate limit.
name=$1
delay=$2
site=$3

say() { printf '\033[1;35m%s\033[0m: crawl the site\n' "$name"; printf '\033[2m$ %s\033[0m\n' "$1"; }

tmux wait-for go1
clear
sleep "$delay"
say "crawler -no-dibs"
"$DEMO_DIR/crawler" -no-dibs -max 6 -url "http://$site/" | sed -u 's/^ *[0-9.]*s  //'

tmux wait-for go2
clear
sleep "$delay"
say "crawler -rate 2/1s   # shared through dibs"
"$DEMO_DIR/crawler" -rate 2/1s -max 6 -url "http://$site/" 2>&1 | sed -u 's/^ *[0-9.]*s  //'
sleep 999
