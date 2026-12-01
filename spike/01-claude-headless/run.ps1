# Spike 01: drive Claude CLI headlessly the way the Windows-local Executor would.
#   1. start a run with structured (stream-json) output and hooks
#   2. extract the session id from the stream
#   3. resume the same session with a follow-up prompt
# Outputs: stream.jsonl (run log), events.jsonl (hook events), resume.json (resume result)
$ErrorActionPreference = 'Stop'
$utf8 = New-Object System.Text.UTF8Encoding($false)
[Console]::OutputEncoding = $utf8
$OutputEncoding = $utf8

$here = $PSScriptRoot
$work = Join-Path $here 'work'
New-Item -ItemType Directory -Force $work | Out-Null
Remove-Item -Force -ErrorAction SilentlyContinue (Join-Path $here 'events.jsonl'), (Join-Path $here 'stream.jsonl'), (Join-Path $here 'resume.json'), (Join-Path $work 'hello.txt')

Push-Location $work
try {
    $sw = [Diagnostics.Stopwatch]::StartNew()
    $lines = 'Create a file named hello.txt in the current directory containing exactly the text: spike ok' |
        claude -p --output-format stream-json --verbose --include-hook-events `
            --settings (Join-Path $here 'settings.json') `
            --permission-mode acceptEdits --tools 'Write,Read' --model sonnet
    $exit1 = $LASTEXITCODE
    $sw.Stop()
    [System.IO.File]::WriteAllLines((Join-Path $here 'stream.jsonl'), [string[]]$lines, $utf8)

    $events = $lines | ForEach-Object { try { $_ | ConvertFrom-Json } catch { } }
    $init = $events | Where-Object { $_.type -eq 'system' -and $_.subtype -eq 'init' } | Select-Object -First 1
    $result = $events | Where-Object { $_.type -eq 'result' } | Select-Object -Last 1
    $sid = $result.session_id

    "run exit code     : $exit1"
    "run wall time     : $([math]::Round($sw.Elapsed.TotalSeconds,1)) s"
    "stream line count : $($lines.Count)"
    "event types       : $((($events | Group-Object { if ($_.subtype) { $_.type + '/' + $_.subtype } else { $_.type } } | ForEach-Object { $_.Name + ' x' + $_.Count }) -join ', '))"
    "session id        : $sid"
    "result subtype    : $($result.subtype)  is_error=$($result.is_error)  turns=$($result.num_turns)  cost_usd=$($result.total_cost_usd)"
    "file created      : $(Test-Path (Join-Path $work 'hello.txt'))"

    if ($sid) {
        $sw.Restart()
        $resume = 'Which file did you create just now? Answer with the file name only.' |
            claude -p --resume $sid --output-format json --tools 'Read' --model sonnet
        $exit2 = $LASTEXITCODE
        $sw.Stop()
        [System.IO.File]::WriteAllText((Join-Path $here 'resume.json'), ($resume -join "`n"), $utf8)
        $r = ($resume -join "`n") | ConvertFrom-Json
        "resume exit code  : $exit2"
        "resume wall time  : $([math]::Round($sw.Elapsed.TotalSeconds,1)) s"
        "resume same sid   : $($r.session_id -eq $sid)"
        "resume answer     : $($r.result)"
    }
}
finally { Pop-Location }

$ev = Join-Path $here 'events.jsonl'
if (Test-Path $ev) {
    $hook = Get-Content $ev -Encoding UTF8 | ForEach-Object { $_ | ConvertFrom-Json }
    "hook events       : $((($hook | Group-Object hook_event_name | ForEach-Object { $_.Name + ' x' + $_.Count }) -join ', '))"
} else {
    "hook events       : NONE (events.jsonl was not written)"
}
