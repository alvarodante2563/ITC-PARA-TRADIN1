# Local CI pipeline for otc-predictor.
# Runs: gofmt check -> go vet -> tests (with -race when a C toolchain is
# available) -> build. Exit code is non-zero on the first failure.
#
# Usage:  powershell -ExecutionPolicy Bypass -File scripts\ci.ps1

$ErrorActionPreference = 'Stop'
Set-Location (Join-Path $PSScriptRoot '..')

function Step($name, $script) {
    Write-Host "==> $name" -ForegroundColor Cyan
    & $script
    if ($LASTEXITCODE -ne 0) {
        Write-Host "FAIL: $name (exit $LASTEXITCODE)" -ForegroundColor Red
        exit 1
    }
}

Step 'gofmt' {
    $out = gofmt -l .
    if ($out) {
        Write-Host $out
        Write-Host 'FAIL: files not formatted (run: gofmt -w internal pkg cmd)'
        $script:LASTEXITCODE = 1
    }
}

Step 'go vet' { go vet ./... }

# The race detector needs cgo + a C compiler; fall back to plain tests otherwise.
$gcc = Get-Command gcc -ErrorAction SilentlyContinue
if ($gcc) {
    Step 'go test -race' { go test -race -count=1 ./... }
} else {
    Write-Host '==> go test (race detector unavailable: no gcc)' -ForegroundColor Yellow
    Step 'go test' { go test -count=1 ./... }
}

Step 'go build' { go build ./... }

Write-Host 'ALL CHECKS PASSED' -ForegroundColor Green