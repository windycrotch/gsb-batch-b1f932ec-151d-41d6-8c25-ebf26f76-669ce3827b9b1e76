# Repeatable local verification for the order-convergence work (native
# Windows PowerShell equivalent of scripts/verify-orders.sh).
#
# Usage:
#   powershell -ExecutionPolicy Bypass -File scripts\verify-orders.ps1
#   powershell -ExecutionPolicy Bypass -File scripts\verify-orders.ps1 -Samples 200
#   $env:VERIFY_RACE=1; powershell -ExecutionPolicy Bypass -File scripts\verify-orders.ps1
param(
    [int]$Concurrency = 50,
    [int]$Samples = 100,
    [string]$Delay = "20ms"
)

$ErrorActionPreference = "Stop"
Set-Location (Split-Path -Parent $PSScriptRoot)

Write-Host "==> [1/3] go build ./..."
go build ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "==> [2/3] focused convergence tests"
$raceArgs = @()
if ($env:VERIFY_RACE -eq "1") {
    $raceArgs = @("-race")
    Write-Host "    (race detector enabled)"
}
go test -count=1 -timeout 240s @raceArgs -run 'TestOrder|TestIsOrderMutationRoute' ./internal/server/
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "==> [3/3] end-to-end observable verification harness (cmd/orderverify)"
go run ./cmd/orderverify -delay $Delay -concurrency $Concurrency -samples $Samples
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "`nverify-orders: all steps completed successfully."
