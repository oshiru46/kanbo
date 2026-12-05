# Started by redeploy.ps1, detached from Kanbo: puts the new build in place of the running Kanbo's
# executable, asks Kanbo to restart (it waits until no job is running, then starts the new executable with
# its own arguments, working folder and environment), and checks that the new build is the one answering.
# If it is not, the previous executable is put back. Progress goes to the log.
# Only one swap runs at a time: a second one waits for the first, then swaps the Kanbo that one left.
param([string]$Next, [string]$Version, [string]$Url, [string]$Log, [string]$Root)

$ErrorActionPreference = 'Stop'
function Log($m) { Add-Content -Path $Log -Encoding UTF8 -Value ("{0} [swap] {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $m) }

function ListenerPid($port) {
    $c = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($c) { $c.OwningProcess } else { $null }
}
# The version the Kanbo at $url calls itself: $null when nothing answers, '' when it answers without one.
function ServedVersion($url) {
    try { $v = (Invoke-RestMethod -Uri "$url/api/agents" -TimeoutSec 2).version; if ($v) { "$v".Trim() } else { '' } } catch { $null }
}
# Start-Process refuses an empty argument list, so it is only passed when there is something in it.
function StartKanbo($exe, $cmdline) {
    $rest = ''
    if ($cmdline) { $i = $cmdline.IndexOf('.exe'); if ($i -ge 0) { $rest = $cmdline.Substring($i + 4).Trim(); if ($rest.StartsWith('"')) { $rest = $rest.Substring(1).Trim() } } }
    if ($rest) { Start-Process -FilePath $exe -WorkingDirectory $Root -WindowStyle Hidden -ArgumentList $rest | Out-Null }
    else { Start-Process -FilePath $exe -WorkingDirectory $Root -WindowStyle Hidden | Out-Null }
}

$mutex = New-Object System.Threading.Mutex($false, 'KanboRedeploySwap')
try {
    try { $mutex.WaitOne() | Out-Null } catch [System.Threading.AbandonedMutexException] { }

    # Let the command that started this (and Kanbo's bookkeeping after it) finish first.
    Start-Sleep -Seconds 5
    $Version = "$Version".Trim()
    if (-not (Test-Path $Next)) { Log "nothing to put in place: $Next is gone"; exit 1 }

    $oldPid = $null; $target = $null; $cmdline = $null; $port = 0
    if ($Url -match ':(\d+)/?$') {
        $port = [int]$Matches[1]
        $oldPid = ListenerPid $port
        if ($oldPid) {
            $proc = Get-CimInstance Win32_Process -Filter "ProcessId=$oldPid"
            $target = $proc.ExecutablePath
            $cmdline = $proc.CommandLine
            # The build may come from another checkout of the source than the one Kanbo runs in (a worktree):
            # if the old build has to be started again, that is done where it was running.
            $binDir = Split-Path $target -Parent
            if ((Split-Path $binDir -Leaf) -eq 'bin') { $Root = Split-Path $binDir -Parent }
        }
    }
    if (-not $target) {
        # No Kanbo is answering: put the build where it is normally run from, nothing to restart.
        $target = Join-Path $Root 'bin\kanbo.exe'
        Log "no running Kanbo found at '$Url'; only replacing $target"
    }
    $dir = Split-Path $target -Parent
    $old = Join-Path $dir 'kanbo.old.exe'
    $backedUp = $false

    # A running executable cannot be overwritten on Windows, but it can be renamed. The previous backup
    # may itself still be running (a Kanbo whose executable was swapped without a restart): it cannot be
    # removed then, so this backup gets a name of its own. Backups nothing runs any more are cleared.
    Get-ChildItem -Path $dir -Filter 'kanbo.old*.exe' -ErrorAction SilentlyContinue | ForEach-Object { try { Remove-Item -Force $_.FullName -ErrorAction Stop } catch { } }
    if (Test-Path $old) { $old = Join-Path $dir ("kanbo.old.{0}.exe" -f $PID) }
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
        if ($v -eq $Version) { Log "the new build answers ($v); done"; exit 0 }
        if ($null -ne $v) {
            # Something answers, from the executable just put in place: it stays, whatever it calls itself.
            Log "a Kanbo answers as '$v', not as '$Version'; leaving it running"
            exit 1
        }
        if (((Get-Date) - $gone).TotalSeconds -gt 60) { break }
    }

    if ([bool](Get-Process -Id $oldPid -ErrorAction SilentlyContinue)) {
        Restore "no restart within 60 minutes (a job kept running?); the running Kanbo is the old build"
        exit 1
    }
    # Kanbo is gone and nothing answers: put the old build back and start it again as it was started.
    # A new build that runs without answering would hold the executable, so it is stopped first.
    Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq $target } | ForEach-Object {
        Log "stopping pid $($_.ProcessId), which runs the new build without answering"
        Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
    }
    Start-Sleep -Seconds 1
    Restore "Kanbo stopped and the new build does not answer"
    StartKanbo $target $cmdline
    Log "started the previous build again in $Root with: $cmdline"
    exit 1
} catch {
    Log "failed: $_"
    exit 1
} finally {
    try { $mutex.ReleaseMutex() } catch { }
}
