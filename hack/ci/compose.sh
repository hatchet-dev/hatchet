#!/usr/bin/env bash
set -euo pipefail

# GitHub Actions steps run in separate shells. Save the exit status so a
# failed pull or health check still fails the job before migrations start.
dir=${RUNNER_TEMP:?}
case "$1" in
  start)
    shift
    (
      status=0
      docker compose -f docker-compose.yml -f .github/compose.ci.yml \
        up -d --wait --wait-timeout 90 "$@" || status=$?
      echo "$status" > "$dir/compose.status.tmp"
      mv "$dir/compose.status.tmp" "$dir/compose.status"
    ) > "$dir/compose.log" 2>&1 &
    ;;
  wait)
    for ((i=0; i<150; i++)); do
      if [[ -f "$dir/compose.status" ]]; then
        cat "$dir/compose.log"
        exit "$(cat "$dir/compose.status")"
      fi
      sleep 1
    done
    cat "$dir/compose.log"
    echo "Timed out waiting for Docker Compose" >&2
    exit 1
    ;;
  *) exit 2 ;;
esac
