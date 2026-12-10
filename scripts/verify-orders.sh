#!/usr/bin/env bash
# Repeatable local verification for the order-convergence work:
#   1. builds the whole module,
#   2. runs the focused Go convergence/shutdown tests,
#   3. runs the end-to-end orderverify harness that prints broker dispatch
#      counts, latency percentiles and shutdown drain results.
#
# Usage:
#   bash scripts/verify-orders.sh                 # full verification
#   bash scripts/verify-orders.sh -samples=200   # flags are passed to orderverify
#   VERIFY_RACE=1 bash scripts/verify-orders.sh  # also run the Go tests under -race
#
# The script exits non-zero if any check fails.
set -euo pipefail

# Run from the repository root regardless of the caller's cwd.
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# Some restricted networks need a reachable module proxy; the Go environment
# may already configure GOPROXY (e.g. `go env -w GOPROXY=https://goproxy.cn,direct`).
# Uncomment the next line if module downloads fail with the default proxy:
# export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

echo "==> [1/3] go build ./..."
go build ./...

echo "==> [2/3] focused convergence tests"
RACE_FLAG=""
if [[ "${VERIFY_RACE:-0}" == "1" ]]; then
  RACE_FLAG="-race"
  echo "    (race detector enabled)"
fi
# shellcheck disable=SC2086
go test -count=1 -timeout 240s $RACE_FLAG \
  -run 'TestOrder|TestIsOrderMutationRoute' \
  ./internal/server/

echo "==> [3/3] end-to-end observable verification harness (cmd/orderverify)"
go run ./cmd/orderverify "$@"

echo
echo "verify-orders: all steps completed successfully."
