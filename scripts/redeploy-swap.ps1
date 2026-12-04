# Started by redeploy.ps1, detached from Kanbo: puts bin\kanbo.next.exe in place of the running Kanbo's
# executable, asks Kanbo to restart (it waits until no job is running, then starts the new executable with
# its own arguments, working folder and environment), and checks that the new build is the one answering.
# If it is not, the previous executable is put back. Progress goes to the log.
param([string]$Next, [string]$Version, [string]$Url, [string]$Log, [string]$Root)

$ErrorActionPreference = 'Stop'
function Log($m) { Add-Content -Path $Log -Encoding UTF8 -Value ("{0} [swap] {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $m) }

function ListenerPid($port) {
    $c = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($c) { $c.OwningProcess } else { $null }
}
function ServedVersion($url) {
    try { (Invoke-RestMethod -Uri "$url/api/state" -TimeoutSec 2).version } catch { $null }
}

try {
    # Let the command that started this (and Kanbo's bookkeeping after it) finish first.
    Start-Sleep -Seconds 5

    $oldPid = $null; $target = $null; $cmdline = $null
    if ($Url -match ':(\d+)/?$') {
        $oldPid = ListenerPid ([int]$Matches[1])
        if ($oldPid) {
            $proc = Get-CimInstance Win32_Process -Filter "ProcessId=$oldPid"
            $target = $proc.ExecutablePath
            $cmdline = $proc.CommandLine
        }
    }
    if (-not $target) {
        # No Kanbo is answering: put the build where it is normally run from, nothing to restart.
        $target = Join-Path $Root 'bin\kanbo.exe'
        Log "no running Kanbo found at '$Url'; only replacing $target"
    }
    $old = Join-Path (Split-Path $target -Parent) 'kanbo.old.exe'
    $backedUp = $false

    # A running executable cannot be overwritten on Windows, but it can be renamed.
    if (Test-Path $target) { Move-Item -Force $target $old; $backedUp = $true }
    Move-Item -Force $Next $target
    Log "put $Version in place at $target (previous kept as $old)"

    function Restore($why) {
        Log "putting the previous executable back: $why"
        if ($backedUp) { Move-Item -Force $old $target }
    }

    if (-not $oldPid) { exit 0 }

    Invoke-RestMethod -Method Post -Uri "$Url/api/restart" -ContentType 'application/json' -Body '{}' | Out-Null
    Log "restart requested from pid $oldPid; it waits until no job is running"

    $sawChild = $false; $gone = $null
    $deadline = (Get-Date).AddMinutes(60)
    while ((Get-Date) -lt $deadline) {
        Start-Sleep -Seconds 1
        $alive = [bool](Get-Process -Id $oldPid -ErrorAction SilentlyContinue)
        if ($alive) {
            # Kanbo starts the new build as its child; if that child goes away while Kanbo goes on, the
            # new build did not start and Kanbo serves again from the build it has.
            $child = Get-CimInstance Win32_Process -Filter "ParentProcessId=$oldPid" | Where-Object { $_.ExecutablePath -eq $target }
            if ($child) { $sawChild = $true }
            elseif ($sawChild) {
                Restore "the new build did not start and Kanbo (pid $oldPid) went on with the old one"
                exit 1
            }
            continue
        }
        if (-not $gone) { $gone = Get-Date; Log "Kanbo (pid $oldPid) has stopped" }
        $v = ServedVersion $Url
        if ($v -and $v -eq $Version) { Log "the new build answers ($v); done"; exit 0 }
        if ($v) { Restore "Kanbo answers with '$v', not '$Version'"; exit 1 }
        if (((Get-Date) - $gone).TotalSeconds -gt 60) { break }
    }

    if ([bool](Get-Process -Id $oldPid -ErrorAction SilentlyContinue)) {
        Restore "no restart within 60 minutes (a job kept running?); the running Kanbo is the old build"
        exit 1
    }
    # Kanbo is gone and nothing answers: put the old build back and start it again as it was started.
    Restore "Kanbo stopped and the new build does not answer"
    $restArgs = @(); if ($cmdline) { $rest = $cmdline.Substring($cmdline.IndexOf('.exe') + 4).Trim().Trim('"').Trim(); if ($rest) { $restArgs = @($rest) } }
    Start-Process -FilePath $target -WorkingDirectory $Root -WindowStyle Hidden -ArgumentList $restArgs | Out-Null
    Log "started the previous build again in $Root with: $cmdline"
    exit 1
} catch {
    Log "failed: $_"
    exit 1
}
