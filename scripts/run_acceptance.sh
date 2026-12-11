#!/usr/bin/env bash
#
# Reproduce the HIBP plugin reliability verification locally.
#
# Runs:
#   1. go vet + the deterministic Go test suite (mock upstream, budgets, race
#      when requested via RUN_RACE=1)
#   2. the standalone acceptance driver twice, to show repeated runs produce
#      the same PASS/FAIL results and request-count guarantees.
#
# Usage:
#   bash scripts/run_acceptance.sh            # tests + two acceptance runs
#   RUN_RACE=1 bash scripts/run_acceptance.sh  # additionally run -race on the
#                                             # resilience package
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

echo "==> go version"
go version

echo "==> go vet ./..."
go vet ./...

echo "==> go test ./... -count=1"
go test ./... -count=1

if [[ "${RUN_RACE:-0}" == "1" ]]; then
  echo "==> go test -race ./hibp/upstream/... ./hibp/ -count=1"
  go test -race ./hibp/upstream/... ./hibp/ -count=1
fi

echo "==> acceptance run #1"
go run ./cmd/acceptance

echo "==> acceptance run #2 (repeatability)"
go run ./cmd/acceptance

echo "All reproducibility checks completed successfully."
