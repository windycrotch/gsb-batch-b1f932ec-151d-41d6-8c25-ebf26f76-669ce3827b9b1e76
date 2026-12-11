#!/usr/bin/env bash
# Reproducible acceptance runner for the scan-lifecycle guarantees.
#
# Builds cmd/scan-acceptance - a real-entrypoint harness with locally
# generated fake targets and fake analyzers - and runs it one or more times.
# Each run exercises:
#   1. required-analyzer timeout/crash/error -> never COMPLETED/SAFE;
#   2. unknown truncation and limit hits -> explicit coverage gaps;
#   3. 20 concurrent scans of one target -> isolation + stable byte order;
#   4. HTTP cancel -> CANCELLED terminal record, partial results retained,
#      fail-closed decision, preparer temp dir/connection released (x5);
#   5. server shutdown -> every record CANCELLED, held resources released;
#   6. 500 files / 10 analyzers / 20 concurrent scans: P95 <= 8s,
#      peak RSS <= 512MiB, 50 consecutive scans byte-identical, no growth.
#
# Usage:
#   scripts/run-acceptance.sh                 # full budget, one run
#   QUICK=1 scripts/run-acceptance.sh          # fast smoke counts
#   RUNS=3 scripts/run-acceptance.sh          # repeat the whole suite
#   ARGS='-repeat 1' scripts/run-acceptance.sh # extra harness flags
#
# Reports are written under bin/acceptance/ (gitignored).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

GO_BIN="${GO:-go}"
REPORT_DIR="${ACCEPTANCE_REPORT_DIR:-$ROOT/bin/acceptance}"
mkdir -p "$REPORT_DIR"

BUILD_OUT="$ROOT/bin/scan-acceptance"
echo "building acceptance harness..."
"$GO_BIN" build -o "$BUILD_OUT" ./cmd/scan-acceptance

BIN="$BUILD_OUT"
if [[ -f "$BUILD_OUT.exe" ]]; then
  BIN="$BUILD_OUT.exe"
fi

if [[ "${QUICK:-0}" == "1" ]]; then
  set -- -quick
else
  set --
fi
# shellcheck disable=SC2086
EXTRA_ARGS=${ARGS:-}

RUNS="${RUNS:-1}"
status=0
for ((i = 1; i <= RUNS; i++)); do
  report="$REPORT_DIR/acceptance-run-$i.json"
  echo "=== acceptance run $i/$RUNS (report: $report) ==="
  # shellcheck disable=SC2086
  if ! "$BIN" "$@" $EXTRA_ARGS -report "$report"; then
    echo "acceptance run $i FAILED" >&2
    status=1
  fi
done

if [[ "$status" -eq 0 ]]; then
  echo "all acceptance runs passed"
fi
exit "$status"
