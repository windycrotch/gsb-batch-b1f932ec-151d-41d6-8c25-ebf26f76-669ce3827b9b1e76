# Reproducible local verification for the order/payment reliability work.
# PowerShell counterpart of scripts/verify-reliability.sh for Windows.
#
# Usage (from the repository root):
#   powershell -ExecutionPolicy Bypass -File scripts\verify-reliability.ps1
#
# Requires Go 1.23+; a C compiler (e.g. MinGW/gcc) is used for -race.
$ErrorActionPreference = "Stop"

Set-Location (Split-Path -Parent $PSScriptRoot)

if (-not $env:GOPROXY) { $env:GOPROXY = "https://goproxy.cn,direct" }

Write-Host "==> [1/4] gofmt check"
$unformatted = & gofmt -l pkg/reliability verify cmd/verify-reliability order/internal payment/internal pkg/kafka
if ($unformatted) {
    Write-Host "gofmt needs formatting:"
    Write-Host $unformatted
    exit 1
}
Write-Host "    gofmt clean"

Write-Host "==> [2/4] go vet"
& go vet ./pkg/reliability/... ./verify/... ./cmd/verify-reliability ./order/... ./payment/... ./pkg/kafka/
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "==> [3/4] race-enabled unit + scenario tests"
& go test -race -count=1 -timeout 420s ./pkg/reliability/... ./verify/... ./order/tests/... ./payment/tests/...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "==> [4/4] end-to-end observable demo (writes Markdown + JSON reports)"
& go run ./cmd/verify-reliability --data-dir ./verify/run-data `
    --report-md ./verify/results/verification-report.md `
    --report-json ./verify/results/verification-results.json
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host ""
Write-Host "==> DONE"
Write-Host "    Markdown report: verify/results/verification-report.md"
Write-Host "    JSON report:     verify/results/verification-results.json"
