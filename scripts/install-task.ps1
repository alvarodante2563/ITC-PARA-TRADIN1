# Registers the OTC Predictor as a Windows scheduled task that starts at boot
# and is kept alive by the watchdog script. Run once from an elevated or
# normal user PowerShell (no admin needed for a per-user task).
#
# Usage: powershell -ExecutionPolicy Bypass -File scripts\install-task.ps1

$ErrorActionPreference = 'Stop'

$taskName = 'OTCPredictor'
$repoRoot = Split-Path -Parent $PSScriptRoot
$watchdog = Join-Path $PSScriptRoot 'run-otc-predictor.ps1'

$action = New-ScheduledTaskAction `
    -Execute 'powershell.exe' `
    -Argument "-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File `"$watchdog`"" `
    -WorkingDirectory $repoRoot

# Two triggers so it starts both at boot and at logon; IgnoreNew prevents two
# watchdog instances from running at the same time.
$triggerStartup = New-ScheduledTaskTrigger -AtStartup
$triggerLogon = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"

$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -MultipleInstances IgnoreNew `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1)

$principal = New-ScheduledTaskPrincipal `
    -UserId "$env:USERDOMAIN\$env:USERNAME" `
    -LogonType Interactive `
    -RunLevel Limited

Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $triggerStartup, $triggerLogon -Settings $settings -Principal $principal -Force | Out-Null

Write-Host "✅ Tarea '$taskName' registrada (inicio automático + watchdog)."
Write-Host "   Arrancando ahora..."

Start-ScheduledTask -TaskName $taskName

Start-Sleep -Seconds 5
$info = Get-ScheduledTaskInfo -TaskName $taskName
Write-Host "   Estado: $($info.State) | Último resultado: $($info.LastTaskResult)"
Write-Host ""
Write-Host "Verifica con:  curl http://127.0.0.1:8080/api/health"
Write-Host "Para quitarla: scripts\uninstall-task.ps1"