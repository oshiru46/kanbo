# Spike 03: drive the Codex CLI the way a Kanbo Provider would.
#   1. find the binary (winget installs it as codex-<target>.exe and may not create the `codex` alias)
#   2. read the login state with `codex login status`
#   3. ask for one schema-constrained answer with `codex exec --output-schema`, reusing the triage prompt
# Outputs: out.json (final message), events.jsonl (JSONL event stream)
param([string]$InputFile = (Join-Path $PSScriptRoot "input.json"))
$ErrorActionPreference = "Stop"
$utf8 = New-Object System.Text.UTF8Encoding($false)
[Console]::OutputEncoding = $utf8
$OutputEncoding = $utf8

$here = $PSScriptRoot
$codex = (Get-Command codex -ErrorAction SilentlyContinue).Source
if (-not $codex) {
    $dirs = ([Environment]::GetEnvironmentVariable('Path', 'User') + ';' + [Environment]::GetEnvironmentVariable('Path', 'Machine') + ';' + $env:Path) -split ';' | Where-Object { $_ }
    $codex = $dirs | ForEach-Object { Get-ChildItem (Join-Path $_ 'codex-*-windows-msvc.exe') -ErrorAction SilentlyContinue } | Select-Object -First 1 -ExpandProperty FullName
}
if (-not $codex) { 'codex binary   : NOT FOUND'; exit 1 }
"codex binary   : $codex"
"version        : $(& $codex --version)"

# Through cmd so that stderr output does not become a terminating error in Windows PowerShell 5.1.
cmd /c "`"$codex`" login status >nul 2>&1"
$loggedIn = ($LASTEXITCODE -eq 0)
"login status   : exit=$LASTEXITCODE logged_in=$loggedIn"
if (-not $loggedIn) { 'Not logged in. Run `codex login` in a terminal, then run this script again.'; exit 2 }

$work = Join-Path $env:TEMP ('kanbo-codex-spike-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force $work | Out-Null
$out = Join-Path $here 'out.json'
Remove-Item -Force -ErrorAction SilentlyContinue $out, (Join-Path $here 'events.jsonl')

$system = Get-Content (Join-Path $here '..\02-triage\prompt.md') -Raw -Encoding UTF8
$schema = Join-Path $here '..\02-triage\schema.json'
$data = Get-Content $InputFile -Raw -Encoding UTF8
$prompt = $system + "`n`n---`n`n<input>`n" + $data + "`n</input>`n"

$sw = [Diagnostics.Stopwatch]::StartNew()
$lines = $prompt | & $codex exec --skip-git-repo-check --ephemeral --ignore-user-config --ignore-rules `
    --sandbox read-only --color never -C $work --output-schema $schema -o $out --json -
$exit = $LASTEXITCODE
$sw.Stop()
[System.IO.File]::WriteAllLines((Join-Path $here 'events.jsonl'), [string[]]$lines, $utf8)
Remove-Item -Recurse -Force $work

"exec exit code : $exit"
"wall time      : $([math]::Round($sw.Elapsed.TotalSeconds,1)) s"
$events = $lines | ForEach-Object { try { $_ | ConvertFrom-Json } catch { } }
"event types    : $((($events | Group-Object type | ForEach-Object { $_.Name + ' x' + $_.Count }) -join ', '))"
$items = $events | Where-Object { $_.item } | ForEach-Object { $_.item.type } | Group-Object | ForEach-Object { $_.Name + ' x' + $_.Count }
"item types     : $($items -join ', ')"
$usage = ($events | Where-Object { $_.usage } | Select-Object -Last 1).usage
if ($usage) { "usage          : $($usage | ConvertTo-Json -Compress)" }
if (Test-Path $out) {
    $text = Get-Content $out -Raw -Encoding UTF8
    "final message  : $text"
    try { $j = $text | ConvertFrom-Json; "parsed         : decision=$($j.decision) needs_reply=$($j.needs_reply)" } catch { 'parsed         : NOT JSON' }
} else {
    'final message  : MISSING'
}
