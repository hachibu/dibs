#!/usr/bin/env bash
# A stand-in for a real deploy: five slow steps that must never run twice at once.
for step in "migrating database" "building image" "pushing image" "rolling out" "health check ok"; do
  echo "  $step..."
  sleep 1.2
done
