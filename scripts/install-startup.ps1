# Installs OTC Predictor to start automatically at user logon WITHOUT admin
# rights, using the Windows Startup folder + a hidden VBS launcher. The
# watchdog script (run-otc-predictor.ps1) keeps the app alive and refuses to
# start a second instance.
#
# Usage: powershell -ExecutionPolicy Bypass -File scripts\install-startup.ps1

$ErrorActionPreference = 'Stop'

$repoRoot = Split-Path -Parent $PSScriptRoot
$watchdog = Join-Path $PSScriptRoot 'run-otc-predictor.ps1'
$exe = Join-Path $repoRoot 'bin\otc-predictor.exe'

if (-not (Test-Path $exe)) {
    Write-Host "Compilando el ejecutable..."
    New-Item -ItemType Directory -Force -Path (Join-Path $repoRoot 'bin') | Out-Null
    Push-Location $repoRoot
    go build -o bin\otc-predictor.exe ./cmd/main.go
    Pop-Location
}

$startupDir = [Environment]::GetFolderPath('Startup')
$vbsPath = Join-Path $startupDir 'otc-predictor-launcher.vbs'

$vbsContent = @"
Set sh = CreateObject("WScript.Shell")
sh.Run "powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File ""$watchdog""", 0, False
"@

Set-Content -Path $vbsPath -Value $vbsContent -Encoding ASCII
Write-Host "✅ Lanzador de inicio instalado: $vbsPath"

# Kill any instance started by a previous session (the watchdog itself refuses
# duplicates, but a stale exe from a crashed watchdog would hold the port).
Get-CimInstance Win32_Process -Filter "Name='otc-predictor.exe'" -ErrorAction SilentlyContinue | ForEach-Object {
    Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
}

# Start now (hidden), so no reboot is needed.
Start-Process wscript.exe -ArgumentList "`"$vbsPath`"" -WindowStyle Hidden
Write-Host "✅ Watchdog iniciado. Esperando a que la API responda..."

$ready = $false
for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Seconds 2
    try {
        $null = Invoke-RestMethod -Uri 'http://127.0.0.1:8080/api/health' -TimeoutSec 3
        $ready = $true
        break
    } catch { }
}

if ($ready) {
    Write-Host "✅ API activa en http://127.0.0.1:8080/api/health"
} else {
    Write-Host "⚠️ La API no respondió en 60 s; revisa logs\otc-predictor.log"
}

Write-Host ""
Write-Host "Para desinstalar: borra $vbsPath y detén otc-predictor.exe"