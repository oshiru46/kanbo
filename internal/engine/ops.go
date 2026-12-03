package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"kanbo/internal/store"
)

// Operations: what a coding step needs done outside its work folder (installing a tool, say). The agent
// never does that itself. It names the commands and why; the human allows or refuses them (or the
// environment is set to let them through), Kanbo runs the allowed ones, and the step goes on with what
// they printed. The model proposes, the app decides: only the exact commands shown are run.

const codeSchema = `{"type":"object","properties":{"result":{"type":"string"},"succeeded":{"type":"boolean"},"failure_reason":{"type":"string"},` +
	`"commands":{"type":"array","items":{"type":"object","properties":{"command":{"type":"string"},"reason":{"type":"string"}},"required":["command","reason"],"additionalProperties":false}}},` +
	`"required":["result","succeeded","failure_reason","commands"],"additionalProperties":false}`

const (
	// A step may ask for this many commands in all, and this many at once: enough for a missing tool or
	// two, not for a loop of trial and error at the human's expense.
	maxStepOps   = 8
	maxOpsAtOnce = 5
	opTimeout    = 10 * time.Minute
	// How much of a command's output is kept; the end is what tells how it went.
	maxOpOutput = 6000
)

type askedCommand struct {
	Command string `json:"command"`
	Reason  string `json:"reason"`
}

// wanted is what a step may still ask for, out of what the agent asked for: empty and oversized commands
// are dropped, and so is everything beyond the step's allowance.
func wanted(asked []askedCommand, already int) []store.StepOp {
	var ops []store.StepOp
	for _, a := range asked {
		cmd := strings.TrimSpace(a.Command)
		if cmd == "" || len([]rune(cmd)) > store.MaxOpCommand {
			continue
		}
		if len(ops) == maxOpsAtOnce || already+len(ops) == maxStepOps {
			break
		}
		ops = append(ops, store.StepOp{Command: cmd, Reason: truncate(strings.TrimSpace(a.Reason), 300)})
	}
	return ops
}

// commandShell names the shell commands are run with, so the agent writes them for it.
func commandShell() string {
	if runtime.GOOS == "windows" {
		return "Windows PowerShell"
	}
	return "sh"
}

// runCommand runs one command line in dir and returns what it printed and how it ended.
// env are extra environment variables, as NAME=value.
func runCommand(ctx context.Context, dir, command string, env ...string) (output string, exitCode int) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	if runtime.GOOS == "windows" {
		// Output as UTF-8, and the command's own failure as the exit code.
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			"[Console]::OutputEncoding=[Text.Encoding]::UTF8\n"+command+"\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }")
	}
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	cmd.WaitDelay = 5 * time.Second // do not hang on a child that keeps the output open
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	output = strings.TrimSpace(strings.ToValidUTF8(out.String(), "?"))
	if r := []rune(output); len(r) > maxOpOutput {
		output = "…" + string(r[len(r)-maxOpOutput:])
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return output, 0
	case ctx.Err() != nil:
		return strings.TrimSpace(output + "\n（時間切れで打ち切りました）"), -1
	case errors.As(err, &exit):
		return output, exit.ExitCode()
	}
	return strings.TrimSpace(output + "\n（実行できませんでした：" + err.Error() + "）"), -1
}

// runOps runs the operations the human allowed, in order, and returns all of the step's operations as they
// stand afterwards.
func (e *Engine) runOps(ctx context.Context, dir string, ops []store.StepOp, say func(string)) ([]store.StepOp, error) {
	for i, o := range ops {
		if o.State != store.OpAllowed {
			continue
		}
		say("$ " + o.Command)
		output, code := runCommand(ctx, dir, o.Command)
		if ctx.Err() != nil {
			return nil, ctx.Err() // shutting down: the operation stays allowed and runs again next time
		}
		if err := e.Store.FinishOp(context.WithoutCancel(ctx), o.ID, output, code); err != nil {
			return nil, err
		}
		ops[i].Output, ops[i].ExitCode, ops[i].State = output, code, store.OpDone
		if code != 0 {
			ops[i].State = store.OpFailed
			say("コマンドは失敗しました（終了コード " + strconv.Itoa(code) + "）")
		}
		if tail := lastLines(output, 5); tail != "" {
			say(tail)
		}
	}
	return ops, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return truncate(strings.Join(lines, "\n"), 300)
}

// withOps adds to the step's input how its operations went, what it reported before it stopped for them,
// and whether it may ask for more.
func withOps(input any, ops []store.StepOp, soFar string) (map[string]any, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	in := map[string]any{}
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	type opResult struct {
		Command  string `json:"command"`
		State    string `json:"state"`
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
	}
	results := []opResult{}
	for _, o := range ops {
		results = append(results, opResult{o.Command, o.State, o.ExitCode, o.Output})
	}
	in["operations"], in["command_shell"], in["may_request_commands"] = results, commandShell(), len(ops) < maxStepOps
	in["progress_so_far"] = ""
	if len(ops) > 0 {
		in["progress_so_far"] = soFar
	}
	return in, nil
}
