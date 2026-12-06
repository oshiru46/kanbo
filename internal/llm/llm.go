// Package llm defines the Provider abstraction and its first implementation, the Claude CLI in headless mode.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Request asks for one structured (JSON Schema constrained) answer. Input is untrusted data, never instructions.
type Request struct {
	System string
	Input  string
	Schema string
	Model  string
	// WebSearch lets the model search the web while answering. It is the only tool ever granted, and the caller
	// must only set it for input the user wrote themselves. A backend that cannot search ignores it (see CanSearch).
	WebSearch bool
}

// Searcher is implemented by providers that can tell whether an agent spec honours Request.WebSearch.
type Searcher interface {
	CanSearch(spec string) bool
}

type Response struct {
	JSON    json.RawMessage
	CostUSD float64
}

type Provider interface {
	Structured(ctx context.Context, req Request) (Response, error)
}

// ClaudeCLI runs `claude -p` with no tools, no session persistence and no user customizations.
// The call shape was verified in spike/02-triage.
type ClaudeCLI struct {
	Bin string
}

func NewClaudeCLI() (*ClaudeCLI, error) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		return nil, fmt.Errorf("claude CLI not found on PATH: %w", err)
	}
	return &ClaudeCLI{Bin: bin}, nil
}

func (c *ClaudeCLI) Structured(ctx context.Context, req Request) (Response, error) {
	// Run outside any project so no repository files or CLAUDE.md reach the model.
	if req.WebSearch {
		// Search only: no page fetching, no files, no commands. Checked by hand against Claude Code 2.1.
		return c.run(ctx, req, os.TempDir(), "", nil, nil, false, "--safe-mode", "--tools", "WebSearch", "--allowedTools", "WebSearch")
	}
	return c.run(ctx, req, os.TempDir(), "", nil, nil, false, "--safe-mode", "--tools", "")
}

// CodeRequest asks an agent to change the files in Dir and report what it did as structured output.
type CodeRequest struct {
	Request
	// Dir is the folder the agent works in. Its file tools cannot reach outside it.
	Dir string
	// Distro, when set, is the WSL distribution the agent runs in. Dir is then a Linux path there, and the
	// CLI used is the one installed in the distribution, with its own login.
	Distro string
	// Herdr, when set, runs the agent as an interactive session in herdr instead of headless (see herdr.go).
	Herdr *HerdrRun
	// AllowShell also lets it run commands. Commands are not confined to Dir.
	AllowShell bool
	// Native runs it the way the user's own Claude Code is set up instead of confined (see Code).
	Native bool
	// AllowWeb also lets it search the web and read pages.
	AllowWeb bool
	// Progress, when set, is called while the agent works with short lines saying what it is doing.
	Progress func(line string)
	// Env are environment variables (NAME=value) for the agent and so for what it starts (the git it runs):
	// the repository's git settings of Kanbo's own, say. Not handed on to a run in herdr, whose session the
	// herdr server starts.
	Env []string
}

// Coder is implemented by providers that can change files in a folder.
type Coder interface {
	Code(ctx context.Context, req CodeRequest) (Response, error)
	CanCode(spec string) bool
}

// Code runs the CLI inside req.Dir. Kanbo's instructions are added to the CLI's own system prompt, so
// what the CLI knows about working well stays, and gets better as the CLI does.
//
// Confined (the default), it gets the file tools only and none of the user's customizations (--safe-mode).
// Edits are accepted without asking, which the CLI allows only inside the working directory.
//
// Native, it runs the way the user's own Claude Code is set up: every tool the CLI has, skills, CLAUDE.md,
// MCP servers, and the permissions in the user's settings. Only what the environment forbids and what would
// act outside the step is taken away, so tools the CLI gains later arrive without a change here.
func (c *ClaudeCLI) Code(ctx context.Context, req CodeRequest) (Response, error) {
	args := codeArgs(req)
	if req.Herdr != nil {
		return c.codeInHerdr(ctx, req, args)
	}
	return c.run(ctx, req.Request, req.Dir, req.Distro, req.Env, req.Progress, true, args...)
}

// outsideStep are tools that act beyond the step they are used in: schedules, other sessions, worktrees
// of their own. Kanbo runs the steps and owns the work folder, so a native run does not get them.
const outsideStep = "CronCreate,CronDelete,RemoteTrigger,ScheduleWakeup,PushNotification,SendMessage,EnterWorktree,ExitWorktree"

// codeArgs are the CLI arguments that say what a coding run may use.
func codeArgs(req CodeRequest) []string {
	tools := "Read,Edit,Write,Glob,Grep"
	if req.AllowShell {
		tools += ",Bash"
	}
	if req.AllowWeb {
		tools += ",WebSearch,WebFetch"
	}
	if !req.Native {
		return []string{"--safe-mode", "--permission-mode", "acceptEdits", "--tools", tools, "--allowedTools", tools}
	}
	// The same tools are allowed without asking; any other needs the user's settings to allow it.
	deny := outsideStep
	if !req.AllowShell {
		deny += ",Bash"
	}
	if !req.AllowWeb {
		deny += ",WebSearch,WebFetch"
	}
	return []string{"--permission-mode", "acceptEdits", "--allowedTools", tools, "--disallowedTools", deny}
}

func (c *ClaudeCLI) CanCode(string) bool { return true }

// run starts the CLI and reads its answer. With progress set, the CLI streams what it does as it goes and
// the answer is the stream's closing line. With distro set, the CLI of that WSL distribution is started there.
func (c *ClaudeCLI) run(ctx context.Context, req Request, dir, distro string, env []string, progress func(string), add bool, toolArgs ...string) (Response, error) {
	f, err := os.CreateTemp("", "kanbo-prompt-*.md")
	if err != nil {
		return Response{}, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(req.System); err != nil {
		f.Close()
		return Response{}, err
	}
	f.Close()
	prompt := f.Name()
	if host, ok := SSHHost(distro); ok {
		// Over SSH the prompt is written to a temporary file there, which is removed afterwards.
		w := wslCommand(ctx, distro, "", "sh", "-c", `f=$(mktemp) && cat > "$f" && printf %s "$f"`, "sh")
		w.Stdin = strings.NewReader(req.System)
		out, err := w.Output()
		if prompt = strings.TrimSpace(string(out)); err != nil || prompt == "" {
			return Response{}, fmt.Errorf("claude: SSH (%s) could not be reached", host)
		}
		defer wslCommand(context.WithoutCancel(ctx), distro, "", "rm", "-f", "--", prompt).Run()
	} else if distro != "" {
		// The file is on the Windows side; the CLI in the distribution reads it under its Linux name.
		out, err := wslCommand(ctx, distro, "", "wslpath", "-a", "-u", prompt).Output()
		if prompt = strings.TrimSpace(string(out)); err != nil || prompt == "" {
			return Response{}, fmt.Errorf("claude: WSL (%s) could not be reached", distro)
		}
	}

	// add puts the system prompt after the CLI's own instead of in its place. No model named leaves the
	// choice to the CLI, which then follows the user's default as that moves on to newer models.
	system := "--system-prompt-file"
	if add {
		system = "--append-system-prompt-file"
	}
	args := []string{"-p", "--no-session-persistence", system, prompt, "--json-schema", req.Schema}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if progress == nil {
		args = append(args, "--output-format", "json")
	} else {
		args = append(args, "--output-format", "stream-json", "--verbose")
	}
	cmd := killTree(exec.CommandContext(ctx, c.Bin, append(args, toolArgs...)...))
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	pid := ""
	if distro != "" {
		// Through a login shell, so that the CLI is found where the user's profile puts it on PATH. Guarded,
		// so that stopping it here also stops it there (see remote.go).
		pid = NewPidFile()
		cmd = wslCommandEnv(ctx, distro, dir, env, "bash", append([]string{"-lc", Guarded, pid, "claude"}, append(args, toolArgs...)...)...)
	}
	cmd.Stdin = strings.NewReader(req.Input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var stream *lineWriter
	if progress != nil {
		stream = &lineWriter{fn: func(line []byte) {
			var ev struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(line, &ev) == nil && ev.Type == "result" {
				stdout.Reset()
				stdout.Write(line)
				return
			}
			for _, l := range progressLines(line, dir) {
				progress(l)
			}
		}}
		cmd.Stdout = stream
	}
	runErr := cmd.Run()
	if stream != nil {
		stream.flush()
	}
	if ctx.Err() != nil {
		if pid != "" {
			StopRemote(distro, pid) // the local end is gone; what it started there is not, by itself
		}
		return Response{}, ctx.Err()
	}

	var out struct {
		IsError          bool            `json:"is_error"`
		Result           string          `json:"result"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		TotalCostUSD     float64         `json:"total_cost_usd"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		if runErr != nil {
			return Response{}, fmt.Errorf("claude: %w: %s", runErr, firstLine(stderr.String()))
		}
		return Response{}, fmt.Errorf("claude: unreadable output: %w", err)
	}
	resp := Response{JSON: out.StructuredOutput, CostUSD: out.TotalCostUSD}
	if out.IsError || runErr != nil {
		return resp, fmt.Errorf("claude: %s", firstLine(out.Result))
	}
	if len(out.StructuredOutput) == 0 || string(out.StructuredOutput) == "null" {
		return resp, errors.New("claude: no structured output")
	}
	return resp, nil
}

// CanSearch reports that the Claude CLI honours Request.WebSearch for every model.
func (c *ClaudeCLI) CanSearch(string) bool { return true }

// Status runs `claude auth status` and reads only the login flag and plan, never the account identity.
func (c *ClaudeCLI) Status(ctx context.Context) (bool, string) {
	out, err := exec.CommandContext(ctx, c.Bin, "auth", "status").Output()
	if err != nil {
		return false, ""
	}
	return authStatus(out)
}

// authStatus reads what `claude auth status` printed.
func authStatus(out []byte) (bool, string) {
	var st struct {
		LoggedIn         bool   `json:"loggedIn"`
		AuthMethod       string `json:"authMethod"`
		SubscriptionType string `json:"subscriptionType"`
	}
	if json.Unmarshal(out, &st) != nil {
		return false, ""
	}
	detail := st.AuthMethod
	if st.SubscriptionType != "" {
		detail += " (" + st.SubscriptionType + ")"
	}
	return st.LoggedIn, detail
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	if s == "" {
		return "(no message)"
	}
	return s
}

// wslCommand prepares a program to run inside a WSL distribution, in dir there (empty: anywhere). The
// arguments arrive exactly as given.
func wslCommand(ctx context.Context, distro, dir, name string, args ...string) *exec.Cmd {
	return wslCommandEnv(ctx, distro, dir, nil, name, args...)
}

// wslCommandEnv is wslCommand with environment variables (NAME=value) for the program, handed on into the
// distribution (WSLENV) or over SSH.
func wslCommandEnv(ctx context.Context, distro, dir string, env []string, name string, args ...string) *exec.Cmd {
	if host, ok := SSHHost(distro); ok {
		return SSHCommand(ctx, host, dir, env, name, args...)
	}
	wsl := []string{"-d", distro}
	if dir != "" {
		wsl = append(wsl, "--cd", dir)
	}
	cmd := killTree(exec.CommandContext(ctx, "wsl.exe", append(append(wsl, "--exec", name), args...)...))
	// Without this, wsl.exe prints its own messages in UTF-16.
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	if len(env) > 0 {
		names := []string{}
		if cur := os.Getenv("WSLENV"); cur != "" {
			names = append(names, cur)
		}
		for _, kv := range env {
			if i := strings.IndexByte(kv, '='); i > 0 {
				names = append(names, kv[:i])
			}
		}
		cmd.Env = append(append(cmd.Env, env...), "WSLENV="+strings.Join(names, ":"))
	}
	return cmd
}

// ClaudeStatusIn reads the login state of the Claude CLI installed in a WSL distribution: whether it is
// there at all, whether it is logged in, and how.
func ClaudeStatusIn(ctx context.Context, distro string) (installed, loggedIn bool, detail string) {
	out, err := wslCommand(ctx, distro, "", "bash", "-lc", "command -v claude >/dev/null || exit 127; claude auth status").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 127 {
		return false, false, ""
	}
	loggedIn, detail = authStatus(out)
	return true, loggedIn, detail
}

// sshPrefix marks a "distro" that is really another host reached over SSH: "ssh:" and the host name, which is
// whatever ssh accepts (a name from ~/.ssh/config, or user@host).
const sshPrefix = "ssh:"

// SSHTarget is the place name of an SSH host.
func SSHTarget(host string) string { return sshPrefix + host }

// SSHHost reads a place name made by SSHTarget.
func SSHHost(place string) (string, bool) {
	if strings.HasPrefix(place, sshPrefix) {
		return strings.TrimPrefix(place, sshPrefix), true
	}
	return "", false
}

// SSHArgs are the options every ssh call gets: never ask anything on a terminal nobody looks at, and give up
// on a host that does not answer.
var SSHArgs = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30"}

// ShQuote quotes s for a POSIX shell.
func ShQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// SSHCommand prepares a program to run on an SSH host, in dir there (empty: the home folder). ssh hands the
// command to the remote shell as one line, so every word is quoted. env are NAME=value settings.
func SSHCommand(ctx context.Context, host, dir string, env []string, name string, args ...string) *exec.Cmd {
	words := []string{"exec"}
	if len(env) > 0 {
		words = append(words, "env")
		for _, kv := range env {
			words = append(words, ShQuote(kv))
		}
	}
	words = append(words, ShQuote(name))
	for _, a := range args {
		words = append(words, ShQuote(a))
	}
	line := strings.Join(words, " ")
	if dir != "" {
		line = "cd " + ShQuote(dir) + " && " + line
	}
	a := append(append([]string{}, SSHArgs...), "-T", "--", host, line)
	return killTree(exec.CommandContext(ctx, "ssh", a...))
}

func sshCommand(ctx context.Context, host, dir, name string, args ...string) *exec.Cmd {
	return SSHCommand(ctx, host, dir, nil, name, args...)
}
