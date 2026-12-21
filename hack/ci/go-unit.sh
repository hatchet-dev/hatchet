#!/usr/bin/env bash
set -euo pipefail

# Repository tests start isolated databases and dominate the unit suite.
# Split top-level tests into complementary sets on this runner while the
# other packages run, leaving two cores for the repository processes.
exclude=quickstart
if [[ ${GOFIPS140:-} == v1.0.0 ]]; then
  exclude+='|pkg/testing/harness|pkg/operator/dagoperator/e2e|pkg/client/operatore2e|internal/services/scheduler/v1/e2e|cmd/hatchet-loadtest'
fi
repository=$(go list ./pkg/repository)
packages=$(go list ./... | grep -vE "$exclude" | grep -Fxv "$repository")
mapfile -t others <<< "$packages"
first='^Test[A-M]'
go test -failfast -run "$first" "$repository" &
left=$!
go test -failfast -skip "$first" "$repository" &
right=$!
status=0
go test -p 6 -failfast "${others[@]}" || status=1
wait "$left" || status=1
wait "$right" || status=1
exit "$status"
