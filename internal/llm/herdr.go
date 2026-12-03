package llm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Running a coding step in herdr (https://herdr.dev), a terminal multiplexer for coding agents. Instead of
// a headless CLI call nobody sees, the agent runs as an interactive session in a herdr workspace: the human
// can watch it there and step in. Kanbo drives it from outside through the herdr CLI: it starts the agent,
// hands it the step, waits for it to settle, and takes the result from a file the agent writes. When the
// agent stops at a question or an approval, Kanbo answers nothing itself: it tells the human and waits.
//
// What was checked by hand against herdr 0.9.5 and Claude Code 2.1 is in spike/README.md.

// HerdrRun asks for a CodeRequest to be run in herdr.
type HerdrRun struct {
	// Label names the herdr workspace, so the human finds the step there.
	Label string
	// Blocked, when set, is called each time the agent stops and waits for the human in herdr.
	Blocked func(what string)
}

// place is where herdr and the agent run: this machine, or a WSL distribution on it.
type place struct{ distro string }

// command prepares a program found on the user's PATH there.
func (p place) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	if p.distro == "" {
		return exec.CommandContext(ctx, name, args...)
	}
	// Through a login shell, so that programs are found where the user's profile puts them on PATH.
	return wslCommand(ctx, p.distro, "", "bash", append([]string{"-lc", `exec "$0" "$@"`, name}, args...)...)
}

func (p place) join(elem ...string) string {
	if p.distro == "" {
		return filepath.Join(elem...)
	}
	return path.Join(elem...)
}

func (p place) writeFile(ctx context.Context, name, content string) error {
	if p.distro == "" {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		return os.WriteFile(name, []byte(content), 0o644)
	}
	cmd := wslCommand(ctx, p.distro, "", "sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", name)
	cmd.Stdin = strings.NewReader(content)
	return cmd.Run()
}

func (p place) readFile(ctx context.Context, name string) ([]byte, error) {
	if p.distro == "" {
		return os.ReadFile(name)
	}
	return wslCommand(ctx, p.distro, "", "cat", name).Output()
}

func (p place) removeAll(ctx context.Context, name string) {
	if p.distro == "" {
		os.RemoveAll(name)
	} else if strings.HasPrefix(name, "/") {
		wslCommand(ctx, p.distro, "", "rm", "-rf", "--", name).Run()
	}
}

// herdrError is an error the herdr server or CLI reported, with its code ("agent_blocked", "timeout", …).
type herdrError struct{ Code, Message string }

func (e *herdrError) Error() string { return "herdr: " + e.Message }

func herdrCode(err error) string {
	var he *herdrError
	if errors.As(err, &he) {
		return he.Code
	}
	return ""
}

// herdrCLI runs herdr commands at a place and reads their JSON answers.
type herdrCLI struct {
	at place
	// run is replaced in tests.
	run func(ctx context.Context, args ...string) (stdout, stderr []byte, err error)
}

func newHerdrCLI(at place) *herdrCLI {
	h := &herdrCLI{at: at}
	h.run = func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		cmd := at.command(ctx, "herdr", args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.Bytes(), stderr.Bytes(), err
	}
	return h
}

// call runs one herdr command and returns the "result" of its answer.
func (h *herdrCLI) call(ctx context.Context, args ...string) (json.RawMessage, error) {
	stdout, stderr, err := h.run(ctx, args...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// The answer is one JSON object; errors come on either stream, depending on who noticed them.
	for _, b := range [][]byte{stdout, stderr} {
		var env struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(bytes.TrimSpace(b), &env) != nil {
			continue
		}
		if env.Error != nil {
			return nil, &herdrError{env.Error.Code, env.Error.Message}
		}
		if err == nil && len(env.Result) > 0 {
			return env.Result, nil
		}
	}
	if err != nil {
		return nil, &herdrError{"failed", firstLine(string(stderr) + "\n" + err.Error())}
	}
	return nil, &herdrError{"unreadable", "unreadable answer to herdr " + strings.Join(args[:min(len(args), 2)], " ")}
}

// status reads the agent's lifecycle state out of an answer that carries the agent.
func agentStatus(result json.RawMessage) string {
	var r struct {
		Agent struct {
			Status string `json:"agent_status"`
		} `json:"agent"`
	}
	json.Unmarshal(result, &r)
	return r.Agent.Status
}

// HerdrStatus says whether herdr is installed where steps run and whether its server is up. distro is the
// WSL distribution, or empty for this machine.
func HerdrStatus(ctx context.Context, distro string) (installed, running bool, version string) {
	at := place{distro}
	out, err := at.command(ctx, "herdr", "--version").Output()
	if err != nil {
		return false, false, ""
	}
	version = strings.TrimSpace(string(out))
	_, err = newHerdrCLI(at).call(ctx, "workspace", "list")
	return true, err == nil, version
}

// The folder in the work folder that carries the step to the agent and its result back. It is removed
// before the caller looks at what changed.
const herdrStepDir = ".kanbo-step"

const herdrBrief = `

## 作業の受け取り方と、結果の返し方

あなたは herdr の画面の中で、対話型のセッションとして動いています。ユーザーが画面を見ていて、途中で口を出すことがあります。

- 上で「入力」と呼んでいるJSONは、作業フォルダの ` + "`" + herdrStepDir + `/input.json` + "`" + ` にあります。最初にそれを読んでください
- 上で「出力」と呼んでいるものは、JSONとして ` + "`" + herdrStepDir + `/result.json` + "`" + ` に書いてください。次の JSON Schema に合う、1つのJSONオブジェクトだけを書きます。前後に説明やコードブロックの記号を付けません

%s

- ` + "`" + herdrStepDir + `/result.json` + "`" + ` を書いたら作業は終わりです。Kanbo がそれを読んで続きを行います。書いたあとは何もせず、入力を待ってください
- ` + "`" + herdrStepDir + `` + "`" + ` の中のファイルは受け渡し用です。それ以外の目的で書き換えず、作業の成果として数えません
`

// How often the agent is reminded to write its result before the run is given up.
const herdrNudges = 2

// codeInHerdr runs the request as an interactive agent session in a herdr workspace and returns what the
// agent wrote as its result.
func (c *ClaudeCLI) codeInHerdr(ctx context.Context, req CodeRequest, tools string) (Response, error) {
	return runInHerdr(ctx, newHerdrCLI(place{req.Distro}), req, tools)
}

func runInHerdr(ctx context.Context, h *herdrCLI, req CodeRequest, tools string) (Response, error) {
	bg := context.WithoutCancel(ctx)
	say := func(line string) {
		if req.Progress != nil {
			req.Progress(line)
		}
	}
	blocked := func(what string) {
		say("herdr で入力待ちです：" + what)
		if req.Herdr.Blocked != nil {
			req.Herdr.Blocked(what)
		}
	}
	at := h.at
	stepDir := at.join(req.Dir, herdrStepDir)
	at.removeAll(bg, stepDir) // left behind by an attempt that was cut short
	defer at.removeAll(bg, stepDir)
	system, input, result := at.join(stepDir, "system.md"), at.join(stepDir, "input.json"), at.join(stepDir, "result.json")
	if err := at.writeFile(ctx, system, req.System+fmt.Sprintf(herdrBrief, req.Schema)); err != nil {
		return Response{}, fmt.Errorf("herdr: the step could not be written to the work folder: %w", err)
	}
	if err := at.writeFile(ctx, input, req.Input); err != nil {
		return Response{}, fmt.Errorf("herdr: the step could not be written to the work folder: %w", err)
	}

	label := strings.TrimSpace(req.Herdr.Label)
	if label == "" {
		label = "Kanbo"
	}
	created, err := h.call(ctx, "workspace", "create", "--cwd", req.Dir, "--label", label, "--no-focus")
	if err != nil {
		return Response{}, err
	}
	var ws struct {
		Workspace struct {
			ID string `json:"workspace_id"`
		} `json:"workspace"`
		RootPane struct {
			ID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	if json.Unmarshal(created, &ws) != nil || ws.Workspace.ID == "" || ws.RootPane.ID == "" {
		return Response{}, errors.New("herdr: unreadable answer to workspace create")
	}
	// Closing the workspace ends the agent with it, also when Kanbo is shutting down.
	defer func() {
		cctx, cancel := context.WithTimeout(bg, 20*time.Second)
		defer cancel()
		h.call(cctx, "workspace", "close", ws.Workspace.ID)
	}()

	raw := make([]byte, 4)
	rand.Read(raw)
	name := "kanbo-" + hex.EncodeToString(raw)
	say("herdr の作業場所「" + label + "」でエージェントを起動します（herdr の画面で見られます）")
	// The same confinement as a headless run: no customizations from the repository, the file tools only,
	// edits accepted without asking inside the work folder.
	args := []string{"agent", "start", name, "--kind", "claude", "--pane", ws.RootPane.ID, "--timeout", "60000", "--",
		"--safe-mode", "--model", req.Model, "--permission-mode", "acceptEdits", "--tools", tools, "--allowedTools", tools, "--system-prompt-file", system}
	status := ""
	if _, err := h.call(ctx, args...); herdrCode(err) == "agent_not_ready" {
		// It asks something before it is ready: whether the folder is trusted, say. That is the human's to answer.
		blocked("エージェントが起動時の確認で止まっています。herdr の「" + label + "」で答えてください")
		if status, err = waitAgent(ctx, h, name, "idle", "done"); err != nil {
			return Response{}, gone(err)
		}
	} else if err != nil {
		return Response{}, err
	}

	prompt := "`" + herdrStepDir + "/input.json` を読んで、作業を始めてください。終わったら結果を `" + herdrStepDir + "/result.json` に書いてください。"
	if status, err = promptAgent(ctx, h, name, prompt); err != nil {
		return Response{}, gone(err)
	}
	for nudges := 0; ; {
		switch status {
		case "blocked":
			blocked("エージェントが確認か質問で止まっています。herdr の「" + label + "」で答えてください")
			if status, err = waitAgent(ctx, h, name, "idle", "done", "working"); err != nil {
				return Response{}, gone(err)
			}
			if status == "working" {
				say("herdr で作業を再開しました")
				if status, err = waitAgent(ctx, h, name); err != nil {
					return Response{}, gone(err)
				}
			}
			continue
		case "idle", "done":
			// Settled: the work is over once the result is there. Otherwise the agent stopped early, or the
			// human talked to it about something else.
			if b, err := at.readFile(ctx, result); err == nil {
				if b = bytes.TrimSpace(b); json.Valid(b) && bytes.HasPrefix(b, []byte("{")) {
					say("herdr での作業が終わりました")
					return Response{JSON: json.RawMessage(b)}, nil
				}
			}
			if nudges == herdrNudges {
				return Response{}, errors.New("herdr: the agent settled without writing its result")
			}
			nudges++
			say("結果がまだ書かれていないので、エージェントに続きを頼みます")
			if status, err = promptAgent(ctx, h, name, "作業が終わっていれば、結果を `"+herdrStepDir+"/result.json` に、指定の形式のJSONオブジェクトだけで書いてください。終わっていなければ、続けてから書いてください。"); err != nil {
				return Response{}, gone(err)
			}
		default:
			// "working" after a timeout of ours, or "unknown": herdr cannot tell; keep waiting for a settled state.
			if status, err = waitAgent(ctx, h, name); err != nil {
				return Response{}, gone(err)
			}
		}
	}
}

// gone words the errors that mean the session is no longer there to wait for.
func gone(err error) error {
	switch herdrCode(err) {
	case "not_found", "agent_not_found", "pane_not_found":
		return errors.New("herdr: the agent's session ended before it wrote its result (it was closed in herdr)")
	}
	return err
}

// remaining is how long ctx still allows, as herdr wants its timeouts, with a margin to notice it ourselves.
func remaining(ctx context.Context) string {
	ms := int64(30 * 60 * 1000)
	if dl, ok := ctx.Deadline(); ok {
		ms = max(time.Until(dl).Milliseconds()-2000, 1000)
	}
	return strconv.FormatInt(ms, 10)
}

// promptAgent hands text to the agent and waits until it settled. An agent that is waiting at a question
// takes no prompt; that is reported as "blocked" like the state it is.
func promptAgent(ctx context.Context, h *herdrCLI, name, text string) (string, error) {
	res, err := h.call(ctx, "agent", "prompt", name, text, "--wait", "--timeout", remaining(ctx))
	switch herdrCode(err) {
	case "agent_blocked":
		return "blocked", nil
	case "agent_prompt_stalled":
		// The text went in but no activity was seen. It may still have been taken: look instead of sending again.
		return waitAgent(ctx, h, name)
	}
	if err != nil {
		return "", err
	}
	return agentStatus(res), nil
}

// waitAgent waits until the agent reaches one of the states (none: any settled state) and returns it.
func waitAgent(ctx context.Context, h *herdrCLI, name string, until ...string) (string, error) {
	args := []string{"agent", "wait", name}
	for _, u := range until {
		args = append(args, "--until", u)
	}
	res, err := h.call(ctx, append(args, "--timeout", remaining(ctx))...)
	if herdrCode(err) == "timeout" && ctx.Err() == nil {
		return "", context.DeadlineExceeded
	}
	if err != nil {
		return "", err
	}
	return agentStatus(res), nil
}
