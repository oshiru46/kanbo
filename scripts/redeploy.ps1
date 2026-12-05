# Puts the checked-out source into service: checks it, builds it and hands the swap and the restart to a
# small process of its own. Kanbo runs this after it merged work into this repository, when an environment
# lists it under "取り込んだ後に実行するコマンド":
#
#   D:\workspace\kanbo => powershell -NoProfile -ExecutionPolicy Bypass -File scripts\redeploy.ps1
#
# KANBO_URL is set by Kanbo. Nothing is swapped unless the checks and the build succeed. This script ends at
# once after starting scripts\redeploy-swap.ps1, which is not tied to Kanbo (nor to this script): it puts the
# new executable in place, asks Kanbo to restart, and puts the old one back if the new build does not come up.
# Everything is recorded in bin\redeploy.log. The previous executable is kept as kanbo.old.exe.

Set-Location (Split-Path $PSScriptRoot -Parent)
New-Item -ItemType Directory -Force bin | Out-Null
$log = Join-Path (Get-Location) 'bin\redeploy.log'
function Log($m) { Add-Content -Path $log -Encoding UTF8 -Value ("{0} [build] {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $m) }
# Each run builds to a file of its own, so two runs close together do not take each other's build away.
$nextRel = "bin\kanbo.next.$PID.exe"
function Fail($m, $code) { Log $m; Remove-Item -ErrorAction SilentlyContinue $nextRel; Write-Output $m; exit $code }

Log "start"
go vet ./...
if ($LASTEXITCODE) { Fail "go vet failed" $LASTEXITCODE }
go test ./...
if ($LASTEXITCODE) { Fail "go test failed" $LASTEXITCODE }
go build -o $nextRel ./cmd/kanbo
if ($LASTEXITCODE) { Fail "go build failed" $LASTEXITCODE }
$version = (& $nextRel -version | Select-Object -First 1)
if ($LASTEXITCODE -or -not $version) { Fail "the new build does not run" 1 }
Log "built $version"

$swap = Join-Path $PSScriptRoot 'redeploy-swap.ps1'
$next = Join-Path (Get-Location) $nextRel
$url = if ($env:KANBO_URL) { $env:KANBO_URL } else { '' }
# Quoted for the command line of the new process; none of these contain a quote.
$argList = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', "`"$swap`"", '-Next', "`"$next`"", '-Version', "`"$version`"", '-Url', "`"$url`"", '-Log', "`"$log`"", '-Root', "`"$(Get-Location)`"")
try {
    Start-Process -FilePath powershell.exe -ArgumentList $argList -WindowStyle Hidden | Out-Null
} catch {
    Fail "could not start the swap process: $_" 1
}
Log "swap process started"
Write-Output "built $version; the swap and the restart go on by themselves (see bin\redeploy.log)"
exit 0
