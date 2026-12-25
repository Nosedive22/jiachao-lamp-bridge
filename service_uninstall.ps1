# Uninstall JiachaoLampSvc native Windows service.
param(
    [switch]$Elevated,
    [switch]$NoPause
)

$ErrorActionPreference = "Stop"
$serviceName = "JiachaoLampSvc"

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    $argList = "-NoProfile -ExecutionPolicy Bypass -File `"$PSCommandPath`" -Elevated"
    if ($NoPause) { $argList += " -NoPause" }
    Start-Process -FilePath "powershell.exe" -Verb RunAs -ArgumentList $argList -Wait
    exit 0
}

$svc = Get-Service -Name $serviceName -ErrorAction SilentlyContinue
if (-not $svc) {
    Write-Host "Service $serviceName is not installed."
} else {
    if ($svc.Status -ne "Stopped") {
        Write-Host "Stopping $serviceName ..."
        Stop-Service -Name $serviceName -Force
    }
    Write-Host "Deleting $serviceName ..."
    $p = Start-Process -FilePath "sc.exe" -ArgumentList "delete $serviceName" -NoNewWindow -Wait -PassThru
    if ($p.ExitCode -ne 0) {
        Write-Error "sc delete failed with exit code $($p.ExitCode)"
    } else {
        Write-Host "Service $serviceName removed."
    }
}

if (-not $NoPause) { Read-Host "Press Enter to close" }
