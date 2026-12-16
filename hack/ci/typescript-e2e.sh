#!/usr/bin/env bash
set -euo pipefail

# Each shard has its own engine and shared worker. Keep --runInBand within
# each one and split the long eviction file with complementary name filters.
shard=${1:?missing shard}
shift
eviction='/examples/durable_eviction/'
waits='^durable-eviction-e2e ((non-)?evictable|memo before)'
durable='/examples/durable/'
events='/examples/(events|on_event|durable_callback_ordering)/'
concurrency='/examples/(concurrency_[^/]+|batch_assign|middleware|retry_after)/'
case "$shard" in
  eviction-waits) pattern="$eviction"; set -- "$@" --testNamePattern="$waits" ;;
  eviction-other) pattern="$eviction"; set -- "$@" --testNamePattern="^(?!$waits)" ;;
  durable) pattern="$durable" ;;
  events) pattern="$events" ;;
  concurrency) pattern="$concurrency" ;;
  remaining) pattern="^(?!.*($eviction|$durable|$events|$concurrency))" ;;
  *) echo "Unknown shard: $shard" >&2; exit 1 ;;
esac

exec "$@" --testPathPattern="$pattern"
