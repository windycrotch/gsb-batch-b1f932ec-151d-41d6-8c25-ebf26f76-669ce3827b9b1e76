#!/usr/bin/env bash
#
# Reproducible local verification for the order/payment reliability work.
#
# Runs entirely on this machine: file-backed SQLite (pure-Go driver), an
# in-process fake payment channel and a congestible fake event bus. No Docker,
# Kafka, PostgreSQL or DodoPayments credentials are required.
#
# Requirements: Go 1.23+ (developed with Go 1.27) and a C compiler if you want
# the -race runs (the SQLite driver itself is pure Go).
#
# Usage:
#   bash scripts/verify-reliability.sh
set -euo pipefail

cd "$(dirname "$0")/.."

# The default Go proxy is unreachable in some sandboxed networks; goproxy.cn
# mirrors the module cache. Override GOPROXY if your environment has its own.
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

echo "==> [1/4] gofmt check"
UNFORMATTED="$(gofmt -l pkg/reliability verify cmd/verify-reliability order/internal payment/internal pkg/kafka || true)"
if [ -n "$UNFORMATTED" ]; then
  echo "gofmt: the following files need formatting (run 'gofmt -w'):"
  echo "$UNFORMATTED"
  exit 1
fi
echo "    gofmt clean"

echo "==> [2/4] go vet"
go vet ./pkg/reliability/... ./verify/... ./cmd/verify-reliability \
  ./order/... ./payment/... ./pkg/kafka/...
echo "    vet clean"

echo "==> [3/4] race-enabled unit + scenario tests"
go test -race -count=1 -timeout 420s \
  ./pkg/reliability/... \
  ./verify/... \
  ./order/tests/... \
  ./payment/tests/...

echo "==> [4/4] end-to-end observable demo (writes Markdown + JSON reports)"
go run ./cmd/verify-reliability \
  --data-dir ./verify/run-data \
  --report-md ./verify/results/verification-report.md \
  --report-json ./verify/results/verification-results.json

echo
echo "==> DONE"
echo "    Markdown report: verify/results/verification-report.md"
echo "    JSON report:     verify/results/verification-results.json"
