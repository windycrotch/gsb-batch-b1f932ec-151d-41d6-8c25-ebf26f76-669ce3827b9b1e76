#!/usr/bin/env bash
# Reproducible verification for the session-lifecycle convergence fix.
#
# Runs the four toolchain probes prescribed by the task acceptance contract,
# plus the full affected-package test suite and a build of the standalone
# demo. Logs are written to verification/logs/.
#
# Usage:  bash scripts/verify-lifecycle.sh
set -u

cd "$(dirname "$0")/.." || exit 2
ROOT="$(pwd)"
LOG_DIR="$ROOT/verification/logs"
mkdir -p "$LOG_DIR"
STAMP="$(date +%Y%m%d-%H%M%S)"
SUMMARY="$LOG_DIR/verify-$STAMP.summary.txt"

# The module dependencies are already vendored in the local module cache and
# go.sum is complete; keep module resolution reproducible.
export GOFLAGS="${GOFLAGS:-}"
export CGO_ENABLED=1

run() {
  local name="$1"; shift
  local log="$LOG_DIR/$STAMP-$name.log"
  echo "==> [$name] $*"
  echo "### command: $*" > "$log"
  echo "### at: $(date -Iseconds)" >> "$log"
  "$@" >> "$log" 2>&1
  local rc=$?
  echo "    exit=$rc log=verification/logs/$(basename "$log")"
  echo "$name exit=$rc" >> "$SUMMARY"
  return $rc
}

: > "$SUMMARY"
FAIL=0

# 1. A1/A7: single-connection lifecycle, repeated 5x.
run 01-session-lifecycle-count5 \
  go test ./network/... ./module/... -run TestSessionLifecycle -count=5 || FAIL=1

# 2. A2/A3/A7: reconnect fencing + concurrent close/heartbeat, race, 5x.
run 02-reconnect-race-count5-race \
  go test ./network/... ./module/... -run TestReconnectRace -race -count=5 || FAIL=1

# 3. A5/A6: 200-connection load budget, 3x plus benchmarks.
run 03-load200-count3-bench \
  go test ./network/... ./module/... -run TestLoad200 -count=3 -bench=. -v || FAIL=1

# 4. A4/A8: shutdown drain, 5x.
run 04-shutdown-drain-count5 \
  go test ./module/... -run TestShutdownDrain -count=5 -v || FAIL=1

# 5. Fast internal unit tests for the primitives (queue wakeup, registry
#    generation fencing, close-reason idempotency).
run 05-network-unit-tests-race \
  go test -race ./network/ -run 'TestCondQueueNilMarkerWakesWriter|TestSessionRegistry|TestTcpConnCloseReason' -count=3 || FAIL=1

# 6. Whole-repository build and test (all packages).
run 06-go-test-all \
  go test ./... || FAIL=1

# 7. Standalone reproducible demo sample.
run 07-lifecycle-demo \
  go run ./cmd/lifecycle-demo || FAIL=1

echo "------------------------------------------------------------"
echo "Verification summary ($SUMMARY):"
cat "$SUMMARY"
if [ "$FAIL" -ne 0 ]; then
  echo "RESULT: FAIL (see $LOG_DIR)"
  exit 1
fi
echo "RESULT: ALL PROBES PASSED"
echo "$STAMP" > "$LOG_DIR/latest.txt"
