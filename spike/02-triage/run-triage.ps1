# Spike 02: measure triage accuracy ("register as a task or not") against labeled messages.
# Usage:
#   powershell -ExecutionPolicy Bypass -File run-triage.ps1                      # synthetic sample
#   powershell -ExecutionPolicy Bypass -File run-triage.ps1 -Path messages.jsonl # your real messages
# Input : JSONL, one message per line: {"id","channel","from","text","expected":"task"|"no_task"}
# Output: results.jsonl (per message) and a summary on stdout.
param(
    [string]$Path = (Join-Path $PSScriptRoot 'messages.sample.jsonl'),
    [string]$Model = 'haiku'
)
$ErrorActionPreference = 'Stop'
$utf8 = New-Object System.Text.UTF8Encoding($false)
[Console]::OutputEncoding = $utf8
$OutputEncoding = $utf8

$here = $PSScriptRoot
$promptFile = Join-Path $here 'prompt.md'
# Windows PowerShell 5.1 strips bare double quotes from native arguments, so escape them.
$schemaArg = ((Get-Content (Join-Path $here 'schema.json') -Raw -Encoding UTF8) -replace '\s*\r?\n\s*', '').Replace('"', '\"')

$messages = Get-Content $Path -Encoding UTF8 | Where-Object { $_.Trim() } | ForEach-Object { $_ | ConvertFrom-Json }
$results = @()
$n = 0
foreach ($m in $messages) {
    $n++
    $inputJson = [pscustomobject]@{ channel = $m.channel; from = $m.from; text = $m.text } | ConvertTo-Json -Compress
    $sw = [Diagnostics.Stopwatch]::StartNew()
    # Run from the temp directory so no project files or CLAUDE.md leak into the context.
    Push-Location $env:TEMP
    try {
        $raw = $inputJson | claude -p --safe-mode --no-session-persistence --system-prompt-file $promptFile `
            --tools '""' --json-schema $schemaArg --output-format json --model $Model
        $code = $LASTEXITCODE
    }
    finally { Pop-Location }
    $sw.Stop()

    $decision = 'error'; $out = $null; $cost = 0
    try {
        $r = ($raw -join "`n") | ConvertFrom-Json
        $cost = [double]$r.total_cost_usd
        $out = $r.structured_output
        if ($out.decision) { $decision = $out.decision }
    } catch { }

    $ok = ($decision -eq $m.expected)
    $results += [pscustomobject]@{
        id = $m.id; expected = $m.expected; decision = $decision; ok = $ok
        needs_reply = $out.needs_reply; title = $out.title; reason = $out.reason
        seconds = [math]::Round($sw.Elapsed.TotalSeconds, 1); cost_usd = $cost; exit = $code
    }
    $mark = 'NG'; if ($ok) { $mark = 'ok' }
    "[{0}/{1}] {2} {3}  expected={4} got={5}" -f $n, $messages.Count, $mark, $m.id, $m.expected, $decision
}

[System.IO.File]::WriteAllLines((Join-Path $here 'results.jsonl'), [string[]]($results | ForEach-Object { $_ | ConvertTo-Json -Compress }), $utf8)

$total = $results.Count
$correct = @($results | Where-Object ok).Count
$tp = @($results | Where-Object { $_.expected -eq 'task' -and $_.decision -eq 'task' }).Count
$fp = @($results | Where-Object { $_.expected -eq 'no_task' -and $_.decision -eq 'task' }).Count
$fn = @($results | Where-Object { $_.expected -eq 'task' -and $_.decision -eq 'no_task' }).Count
$tn = @($results | Where-Object { $_.expected -eq 'no_task' -and $_.decision -eq 'no_task' }).Count
$err = @($results | Where-Object { $_.decision -eq 'error' }).Count
''
"model            : $Model"
"messages         : $total"
"accuracy         : $correct / $total ($([math]::Round(100 * $correct / [math]::Max(1,$total), 1)) %)"
"task detected    : $tp   missed tasks (false negative): $fn"
"no_task detected : $tn   noise registered (false positive): $fp"
"errors           : $err"
"avg seconds      : $([math]::Round((($results | Measure-Object seconds -Average).Average), 1))"
"total cost usd   : $([math]::Round((($results | Measure-Object cost_usd -Sum).Sum), 4))"
$bad = @($results | Where-Object { -not $_.ok })
if ($bad.Count) {
    ''
    'mismatches:'
    $bad | ForEach-Object { "  $($_.id) expected=$($_.expected) got=$($_.decision) reason=$($_.reason)" }
}
