# Stops and removes the OTC Predictor scheduled task.
#
# Usage: powershell -ExecutionPolicy Bypass -File scripts\uninstall-task.ps1

$ErrorActionPreference = 'Continue'

$taskName = 'OTCPredictor'

# Stop the task and any watchdog/instance it started.
Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
Get-CimInstance Win32_Process -Filter "Name='otc-predictor.exe'" | ForEach-Object {
    Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
}

Unregister-ScheduledTask -TaskName $taskName -Confirm:$false -ErrorAction SilentlyContinue
Write-Host "✅ Tarea '$taskName' eliminada y proceso detenido."