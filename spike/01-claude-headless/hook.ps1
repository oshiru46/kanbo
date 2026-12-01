# Claude Code hook receiver for the spike.
# Reads the hook payload (JSON) from stdin and appends it as one line to events.jsonl.
# In the real system this would POST the event to the Secretary server instead.
$ErrorActionPreference = 'Stop'
$stdin = New-Object System.IO.StreamReader([Console]::OpenStandardInput(), (New-Object System.Text.UTF8Encoding($false)))
$payload = $stdin.ReadToEnd()
$line = ($payload -replace "\r?\n", ' ').Trim()
$out = Join-Path $PSScriptRoot 'events.jsonl'
[System.IO.File]::AppendAllText($out, $line + "`n", (New-Object System.Text.UTF8Encoding($false)))
exit 0
