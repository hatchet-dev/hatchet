#!/usr/bin/env bash
set -euo pipefail

# Latency jobs exercise all six scenarios together. With race instrumentation,
# isolate the concurrency key from the delayed worker's backlog. Use complementary
# filters so new scenarios and the package's other tests run in race-backlog.
suite=${1:?missing load suite}
group='^TestLoadCLI$/^test_(simple_workflow|with_event_fanout|with_global_concurrency_key)$'
args=(-tags load -failfast -timeout 20m)
filter=()
case "$suite" in
  latency) ;;
  race-concurrency)
    exec go test "${args[@]}" -race -v -run "$group" ./cmd/hatchet-loadtest
    ;;
  race-backlog)
    args+=(-race)
    filter=(-skip "$group")
    ;;
  *) echo "Unknown load suite: $suite" >&2; exit 2 ;;
esac

# Keep verbose output for the load scenarios only. Run every other load-tagged
# package once per scheduler and race setting, propagating either process's failure.
packages=$(go list -tags load ./... | grep -v '/cmd/hatchet-loadtest$')
mapfile -t others <<< "$packages"
# Compile the other packages' tests before the load scenarios start, so the
# compiler does not take CPU from the engine while latency is measured.
go test "${args[@]}" -c -o /dev/null "${others[@]}"
go test "${args[@]}" -v "${filter[@]}" ./cmd/hatchet-loadtest &
loadtest=$!
status=0
go test "${args[@]}" -p 4 "${others[@]}" || status=1
wait "$loadtest" || status=1
exit "$status"
