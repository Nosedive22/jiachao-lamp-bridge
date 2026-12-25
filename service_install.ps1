# Install or upgrade JiachaoLampSvc as a native Go single-binary Windows service.
# Pure ASCII so Windows PowerShell 5.1 handles non-ASCII paths cleanly via $PSScriptRoot.
param(
    [switch]$Elevated,
    [switch]$NoPause
)

$ErrorActionPreference = "Stop"
$serviceName = "JiachaoLampSvc"
$dir = $PSScriptRoot
$exe = Join-Path $dir "jiachao-lamp.exe"
$newExe = Join-Path $dir "jiachao-lamp.new.exe"
$cfg = Join-Path $dir "config.json"
$installLog = Join-Path $dir "service_install.log"

$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) {
    $argList = "-NoProfile -ExecutionPolicy Bypass -File `"$PSCommandPath`" -Elevated"
    if ($NoPause) { $argList += " -NoPause" }
    Start-Process -FilePath "powershell.exe" -Verb RunAs -ArgumentList $argList -Wait
    exit 0
}

function Log([string]$msg) {
    $line = "$(Get-Date -Format 'yyyy-MM-dd HH:mm:ss') $msg"
    Write-Host $line
    [System.IO.File]::AppendAllText($installLog, $line + [Environment]::NewLine, [System.Text.Encoding]::UTF8)
}

function Run-SC([string]$argsStr) {
    $p = Start-Process -FilePath "sc.exe" -ArgumentList $argsStr -NoNewWindow -Wait -PassThru
    return $p.ExitCode
}

if (Test-Path $installLog) { Remove-Item -Force $installLog }

try {
    Log "Starting native service installation in: $dir"
    if (-not (Test-Path $exe) -and -not (Test-Path $newExe)) { throw "Missing executable: $exe" }
    if (-not (Test-Path $cfg)) { throw "Missing config: $cfg" }

    # 1. Stop and delete existing service if present
    $existing = Get-Service -Name $serviceName -ErrorAction SilentlyContinue
    if ($existing) {
        if ($existing.Status -ne "Stopped") {
            Log "Stopping existing service $serviceName ..."
            Stop-Service -Name $serviceName -Force -ErrorAction SilentlyContinue
            for ($i = 0; $i -lt 20; $i++) {
                Start-Sleep -Milliseconds 500
                $existing.Refresh()
                if ($existing.Status -eq "Stopped") { break }
            }
        }
        Log "Deleting existing service $serviceName ..."
        $rc = Run-SC "delete $serviceName"
        if ($rc -ne 0) { throw "sc delete failed with exit code $rc" }
        for ($i = 0; $i -lt 20; $i++) {
            Start-Sleep -Milliseconds 500
            if (-not (Get-Service -Name $serviceName -ErrorAction SilentlyContinue)) { break }
        }
    }

    if (Test-Path $newExe) {
        Log "Replacing jiachao-lamp.exe with newly built binary ..."
        Move-Item -Force -Path $newExe -Destination $exe
    }

    # 2. Grant least-privilege account (NT AUTHORITY\LocalService, SID S-1-5-19) Modify on project dir
    #    so token.json atomic replace and bridge.log rotation work without LocalSystem admin rights.
    Log "Granting LocalService (S-1-5-19) access to $dir ..."
    $icaclsOut = & icacls.exe $dir /grant "*S-1-5-19:(OI)(CI)(M)" /T /Q 2>&1
    if ($LASTEXITCODE -ne 0) { throw "icacls failed: $icaclsOut" }

    # 3. Create native Windows service
    Log "Creating native service $serviceName (LocalService, auto-start) ..."
    $createArgs = "create $serviceName binPath= `"\`"$exe\`"`" start= auto obj= `"NT AUTHORITY\LocalService`" DisplayName= `"Jiachao Lamp Bridge (Native Go)`""
    $rc = Run-SC $createArgs
    if ($rc -ne 0) { throw "sc create failed with exit code $rc" }

    $null = Run-SC "description $serviceName `"Jiachao sleep lamp Bemfa MQTT bridge (native Go service)`""
    $null = Run-SC "failure $serviceName reset= 86400 actions= restart/5000/restart/15000/restart/60000"
    $null = Run-SC "failureflag $serviceName 1"

    # 4. Start and verify
    Log "Starting $serviceName ..."
    Start-Service -Name $serviceName
    Start-Sleep -Seconds 3

    $svc = Get-CimInstance Win32_Service -Filter "Name='$serviceName'"
    if ($svc.State -ne "Running") {
        throw "Service did not reach Running state (State=$($svc.State))"
    }
    $proc = Get-Process -Id $svc.ProcessId -ErrorAction SilentlyContinue
    $wsMB = if ($proc) { [math]::Round($proc.WorkingSet64 / 1MB, 2) } else { 0 }
    $pmMB = if ($proc) { [math]::Round($proc.PrivateMemorySize64 / 1MB, 2) } else { 0 }
    Log "SUCCESS: $serviceName is Running (PID=$($svc.ProcessId), Account=$($svc.StartName), WS=${wsMB}MB, Private=${pmMB}MB)"
    Log "ImagePath: $($svc.PathName)"
} catch {
    Log "ERROR: $_"
    if (-not $NoPause) { Read-Host "Press Enter to exit" }
    exit 1
}

if (-not $NoPause) { Read-Host "Done. Press Enter to close" }
