# Puts the checked-out source into service: checks it, builds it, swaps the executable and asks the running
# Kanbo to start again from it. Kanbo runs this after it merged work into this repository, when an
# environment lists it under "取り込んだ後に実行するコマンド":
#
#   D:\workspace\kanbo => powershell -NoProfile -ExecutionPolicy Bypass -File scripts\redeploy.ps1
#
# KANBO_URL is set by Kanbo. Nothing is swapped unless the checks and the build succeed. The previous
# executable is kept as bin\kanbo.old.exe.

Set-Location (Split-Path $PSScriptRoot -Parent)

go vet ./...
if ($LASTEXITCODE) { Write-Output "go vet failed"; exit $LASTEXITCODE }
go test ./...
if ($LASTEXITCODE) { Write-Output "go test failed"; exit $LASTEXITCODE }
go build -o bin\kanbo.next.exe ./cmd/kanbo
if ($LASTEXITCODE) { Write-Output "go build failed"; exit $LASTEXITCODE }

# A running executable cannot be overwritten on Windows, but it can be renamed.
if (Test-Path bin\kanbo.exe) { Move-Item -Force bin\kanbo.exe bin\kanbo.old.exe }
Move-Item bin\kanbo.next.exe bin\kanbo.exe
if (-not $?) { Write-Output "could not put the new executable in place"; exit 1 }

if (-not $env:KANBO_URL) { Write-Output "built; KANBO_URL is not set, so nothing was restarted"; exit 0 }
# Kanbo answers at once and restarts when no job is running.
Invoke-RestMethod -Method Post -Uri "$env:KANBO_URL/api/restart" -ContentType 'application/json' -Body '{}' | Out-Null
if (-not $?) { Write-Output "built, but the restart request failed"; exit 1 }
Write-Output "built; restart requested"
