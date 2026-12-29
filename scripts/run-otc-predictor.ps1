# Watchdog for OTC Predictor: runs the executable and restarts it if it exits.
# Started by the scheduled task "OTCPredictor" (see install-task.ps1).
# Application logs are written by the app itself to logs\otc-predictor.log.

$ErrorActionPreference = 'Continue'
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$exe = Join-Path $root 'bin\otc-predictor.exe'
if (-not (Test-Path $exe)) {
    Write-Output "ERROR: $exe not found. Build it with: go build -o bin\otc-predictor.exe ./cmd/main.go"
    exit 1
}

# Single-instance guard: if the API port is already listening, another watchdog
# (or a manual instance) is running; exit instead of spawning a duplicate.
function Test-ApiPortInUse {
    try {
        $listener = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Loopback, 8080)
        $listener.Start()
        $listener.Stop()
        return $false
    } catch {
        return $true
    }
}

if (Test-ApiPortInUse) {
    Write-Output 'OTC Predictor already running on port 8080; watchdog exiting.'
    exit 0
}

$logDir = Join-Path $root 'logs'
New-Item -ItemType Directory -Force -Path $logDir | Out-Null

while ($true) {
    if (Test-ApiPortInUse) {
        # Port taken by something else: wait before trying again.
        Start-Sleep -Seconds 15
        continue
    }

    $startTime = Get-Date
    $proc = Start-Process -FilePath $exe -WorkingDirectory $root -WindowStyle Hidden -PassThru
    Wait-Process -Id $proc.Id -ErrorAction SilentlyContinue

    $uptimeSeconds = ((New-TimeSpan -Start $startTime -End (Get-Date)).TotalSeconds)

    # Crash-loop protection: wait a bit before restarting a process that died
    # immediately.
    if ($uptimeSeconds -lt 30) {
        Start-Sleep -Seconds 15
    }
}