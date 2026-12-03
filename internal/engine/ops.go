package engine

import (
	"context"
	"encoding/json"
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
	`"commands":{"type":"array","items":{"type":"object","properties":{"command":{"type":"string"},"reason":{"type":"string"}},"required":["command","reason"],"additionalProperties":false}},` +
	`"question":{"type":"string"},"question_options":{"type":"array","items":{"type":"string"}},"notes":{"type":"string"}},` +
	`"required":["result","succeeded","failure_reason","commands","question","question_options","notes"],"additionalProperties":false}`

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

// runOps runs the operations the human allowed, in order, and returns all of the step's operations as they
// stand afterwards.
func (e *Engine) runOps(ctx context.Context, h host, dir string, ops []store.StepOp, say func(string)) ([]store.StepOp, error) {
	for i, o := range ops {
		if o.State != store.OpAllowed {
			continue
		}
		say("$ " + o.Command)
		output, code := h.runCommand(ctx, dir, o.Command)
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
// and whether it may ask for more. shell is the shell its commands are run with.
func withOps(input any, ops []store.StepOp, soFar, shell string) (map[string]any, error) {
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
	in["operations"], in["command_shell"], in["may_request_commands"] = results, shell, len(ops) < maxStepOps
	in["progress_so_far"] = ""
	if len(ops) > 0 {
		in["progress_so_far"] = soFar
	}
	return in, nil
}
