#!/usr/bin/env bash
# One scripted "agent" for the demo. Usage: agent.sh NAME START_DELAY_SECONDS
name=$1
delay=$2

tmux wait-for go # all agents start together, when the recording says so
sleep "$delay"

printf '\033[1;35m%s\033[0m: task "deploy to staging"\n' "$name"
sleep 1
printf '\033[2m$ dibs run -k locks/staging -- ./deploy.sh\033[0m\n'
dibs run --share -k locks/staging -o "$name" --ttl 1m -- bash demo/deploy.sh
printf '\033[1;32m✓ %s: deployed\033[0m\n' "$name"
sleep 999
