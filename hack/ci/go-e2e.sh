#!/usr/bin/env bash
set -euo pipefail

# Select top-level tests only. Complementary filters keep new tests and all
# subtests in the matrix, including both serverless operator transports.
sdk=./sdks/go/e2e
serverless=./pkg/serverlessoperator/e2e
clients=(./pkg/client/operatore2e ./pkg/testing/e2e/tscore)
eviction='(NonEvictable|Evictable|MultipleEviction|Eviction|RestoreIdempotency)'
routing='^Test(EndpointDelete|HealthcheckChange|ServedAction|SharedAction|LeaseFailover)'
test_args=(-tags e2e -p 1 -failfast)

case "${1:?missing shard}" in
  sdk-eviction) go test "${test_args[@]}" -v -run "^Test$eviction" "$sdk" ;;
  sdk-durable) go test "${test_args[@]}" -v -run '^TestDurable' "$sdk" ;;
  sdk-other) go test "${test_args[@]}" -v -skip "^Test($eviction|Durable)" "$sdk" ;;
  serverless-routing) go test "${test_args[@]}" -v -run "$routing" "$serverless" ;;
  serverless-other) go test "${test_args[@]}" -v -skip "$routing" "$serverless" ;;
  clients) go test "${test_args[@]}" "${clients[@]}" ;;
  remaining)
    # Include every package in the original tagged ./... invocation except
    # those assigned above. Fail if either discovery command fails.
    separate=$(go list -tags e2e "$sdk" "$serverless" "${clients[@]}")
    packages=$(go list -tags e2e ./... | grep -Fvx -f <(echo "$separate"))
    selected=()
    while IFS= read -r pkg; do selected+=("$pkg"); done <<< "$packages"
    go test -tags e2e -p 4 -failfast "${selected[@]}"
    ;;
  *) echo "Unknown shard: $1" >&2; exit 1 ;;
esac
