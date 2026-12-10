#!/usr/bin/env bash
# Reproducible acceptance verification for the unresolved-hint consistency,
# token-budget confidence priority, scale performance, concurrency, and
# shutdown work (task 76518).
#
# Usage:
#   bash scripts/verify_task.sh [--race] [--keep-repo DIR]
#
# It runs:
#   1. gofmt / go vet on the changed packages
#   2. the focused acceptance tests (normal build), including the task
#      toolchain probes `-run TestHandler` and `-run TestBudget -count=5 -race`
#   3. the full internal/mcp suite under -race
#   4. the standalone ggctx-verify harness against the exact
#      2000 symbols / 8000 edges / 500 unresolved sites fixture
#   5. an end-to-end smoke: generate a deterministic on-disk Go sample repo,
#      build the real gographctx binary, index it, and query the three entries
set -euo pipefail

cd "$(dirname "$0")/.."

# The evaluation image may need the CN mirror; the module cache is usually
# already populated. Override GOPROXY/GOSUMDB in the environment if needed.
export GOFLAGS="${GOFLAGS:-}"
export GOSUMDB="${GOSUMDB:-off}"
if [ -z "${GOPROXY:-}" ]; then
  export GOPROXY="https://goproxy.cn,direct"
fi

RACE=0
KEEP_REPO=""
while [ $# -gt 0 ]; do
  case "$1" in
    --race) RACE=1; shift ;;
    --keep-repo) KEEP_REPO="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

REPORT_DIR="${REPORT_DIR:-./.task-verify}"
mkdir -p "$REPORT_DIR"
SAMPLE_REPO="${KEEP_REPO:-$REPORT_DIR/sample-go-repo}"
mkdir -p "$SAMPLE_REPO"

echo "==> [1/6] gofmt check"
UNFORMATTED=$(gofmt -l internal/graph/hints.go internal/graph/hints_test.go \
  internal/mcp/formatter.go internal/mcp/handlers.go internal/mcp/server.go \
  internal/mcp/task_acceptance_test.go internal/mcp/task_perf_test.go \
  internal/mcp/task_perf_race_test.go internal/verify cmd/ggctx-verify)
if [ -n "$UNFORMATTED" ]; then
  echo "gofmt needed on: $UNFORMATTED" >&2
  exit 1
fi
echo "    all formatted"

echo "==> [2/6] go vet"
go vet ./internal/graph/... ./internal/mcp/... ./internal/verify/... ./cmd/ggctx-verify/...

echo "==> [3/6] focused acceptance tests (normal build)"
go test ./internal/graph/ -run 'TestUnresolvedHints|TestLastIdentifierSegment' -count=1
go test ./internal/verify/ -run TestPerfGate -count=1
go test ./internal/mcp/ -run 'TestTask76518|TestHandlerThreeEntriesConsistentUnresolvedHints|TestBudgetConfidencePriorityAndSelfConsistency' -count=1

echo "==> [4/6] task toolchain probes"
go test ./internal/mcp/... -run TestHandler -count=1
go test ./internal/mcp/... -run TestBudget -count=5 -race

echo "==> [5/6] full internal/mcp suite under -race"
go test -race ./internal/mcp/... -count=1

echo "==> [6/6] standalone ggctx-verify harness (exact 2000/8000/500 fixture)"
go run ./cmd/ggctx-verify \
  --iterations 200 --goroutines 8 --rounds 25 \
  --write-source-repo "$SAMPLE_REPO" \
  --json-out "$REPORT_DIR/ggctx-verify-report.json" | tee "$REPORT_DIR/ggctx-verify.stdout.txt"

echo "==> end-to-end smoke with the real gographctx binary on the generated source repo"
BIN="$REPORT_DIR/gographctx"
go build -trimpath -o "$BIN" ./cmd/gographctx
"$BIN" index "$SAMPLE_REPO" --force --format json > "$REPORT_DIR/index.json"
for tool in get_callers get_impact find_references; do
  "$BIN" query "$tool" --path "$SAMPLE_REPO" --symbol core::TargetFunc --format json \
    > "$REPORT_DIR/${tool}.json"
  echo "    $tool -> $REPORT_DIR/${tool}.json"
done

echo
echo "ALL VERIFICATION STEPS COMPLETED."
echo "Reports and smoke outputs under: $REPORT_DIR"
echo "Reproducible source sample repo: $SAMPLE_REPO"
