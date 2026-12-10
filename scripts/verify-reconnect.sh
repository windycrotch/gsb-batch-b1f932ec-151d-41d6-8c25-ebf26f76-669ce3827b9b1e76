#!/usr/bin/env bash
# Repeatable acceptance verification for the bridge reconnect lifecycle fix.
#
# Runs the exact toolchain probes from the task contract plus the full
# reconnect package (with -race) and the 50x20 stress CLI that enforces the
# P95/P99 and memory budgets. No external services or credentials are needed:
# everything runs against the in-process simulated network and message source
# in pkg/connector/reconnect.
#
# Usage:
#   bash scripts/verify-reconnect.sh          # fast acceptance suite (~1-2 min)
#   SOAK=1 bash scripts/verify-reconnect.sh   # also run the real 30m memory soak
#
# Exit code is non-zero if any check fails.
set -euo pipefail

# Run from the repository root regardless of the caller's cwd.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR/.."

export CGO_ENABLED="${CGO_ENABLED:-1}"
# The module mirror is only used if the local module cache is cold; the task
# environment is pre-populated and most runs are fully offline-capable.
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

PROBE_PKG="./pkg/connector/..."
RC_PKG="./pkg/connector/reconnect"
REPORT_DIR="verification"
mkdir -p "$REPORT_DIR"

echo "== [1/6] TestReconnectLifecycle x5 (state flow + no duplicate delivery) =="
go test "$PROBE_PKG" -run TestReconnectLifecycle -count=5

echo "== [2/6] TestReconnectBudget x3 + BenchmarkReconnect (P95<=800ms, P99<=2s) =="
go test "$PROBE_PKG" -run TestReconnectBudget -count=3 -bench=Reconnect -benchtime=20x

echo "== [3/6] TestConcurrentReconnect x5 under -race (single effective attempt) =="
go test "$PROBE_PKG" -run TestConcurrentReconnect -count=5 -race

echo "== [4/6] TestReconnectCancelRecovery x5 (cancel cleanup + cache fallback) =="
go test "$PROBE_PKG" -run TestReconnectCancelRecovery -count=5

echo "== [5/6] Full reconnect package under -race (all tests incl. memory soak) =="
go test "$RC_PKG" -count=1 -race

echo "== [6/6] 50 sessions x 20 reconnects stress CLI (budgets + invariants) =="
go run ./cmd/reconnectstress -sessions 50 -cycles 20 \
	-out "$REPORT_DIR/reconnect-stress-report.json"

if [ "${SOAK:-0}" = "1" ]; then
	echo "== [7/7] 30-minute continuous-reconnect memory soak (RSS growth <=15%) =="
	go run ./cmd/reconnectstress -duration=30m -sample-interval=30s \
		-out "$REPORT_DIR/reconnect-soak-30m.json"
fi

echo
echo "ALL RECONNECT VERIFICATION CHECKS PASSED"
echo "JSON report: $REPORT_DIR/reconnect-stress-report.json"
