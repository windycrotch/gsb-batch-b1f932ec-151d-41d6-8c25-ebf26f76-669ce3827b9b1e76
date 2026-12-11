#!/usr/bin/env bash
# Repeatable local validation of RemediationJob lifecycle convergence.
#
# Runs entirely in-process (no Kubernetes cluster required):
#   1. go test convergence suite (exactly-once retries, suppression invariants,
#      bounded recovery, phantom-job purge, 200-RJ determinism and latency).
#   2. the standalone 200-RJ scenario, repeated 5 times, printing P95/P99
#      reconcile latency, primary-loss recovery time, and a byte-identical
#      outcome comparison across runs.
#
# Usage:
#   ./scenarios/lifecycle/run.sh
#
set -euo pipefail

cd "$(dirname "$0")/../.."

# Use a reliable module proxy when the default is unreachable; harmless otherwise.
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export GOSUMDB="${GOSUMDB:-off}"
export CGO_ENABLED=0

echo "==> unit + convergence tests (with race detector)"
go test -p 1 -race -count=1 ./internal/controller/... ./internal/domain/... ./internal/correlator/...

echo
echo "==> 200-RJob deterministic lifecycle scenario (5 runs)"
go run -p 1 ./scenarios/lifecycle -runs 5
