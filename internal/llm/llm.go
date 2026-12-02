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
		return c.run(ctx, req, os.TempDir(), nil, "--tools", "WebSearch", "--allowedTools", "WebSearch")
	}
	return c.run(ctx, req, os.TempDir(), nil, "--tools", "")
}

// CodeRequest asks an agent to change the files in Dir and report what it did as structured output.
type CodeRequest struct {
	Request
	// Dir is the folder the agent works in. Its file tools cannot reach outside it.
	Dir string
	// AllowShell also lets it run commands. Commands are not confined to Dir.
	AllowShell bool
	// Progress, when set, is called while the agent works with short lines saying what it is doing.
	Progress func(line string)
}

// Coder is implemented by providers that can change files in a folder.
type Coder interface {
	Code(ctx context.Context, req CodeRequest) (Response, error)
	CanCode(spec string) bool
}

// Code runs the CLI inside req.Dir with the file tools. Edits are accepted without asking, which the CLI
// allows only inside the working directory; --safe-mode keeps the file tools confined to it as well.
func (c *ClaudeCLI) Code(ctx context.Context, req CodeRequest) (Response, error) {
	tools := "Read,Edit,Write,Glob,Grep"
	if req.AllowShell {
		tools += ",Bash"
	}
	return c.run(ctx, req.Request, req.Dir, req.Progress, "--permission-mode", "acceptEdits", "--tools", tools, "--allowedTools", tools)
}

func (c *ClaudeCLI) CanCode(string) bool { return true }

// run starts the CLI and reads its answer. With progress set, the CLI streams what it does as it goes and
// the answer is the stream's closing line.
func (c *ClaudeCLI) run(ctx context.Context, req Request, dir string, progress func(string), toolArgs ...string) (Response, error) {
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

	args := []string{"-p", "--safe-mode", "--no-session-persistence", "--system-prompt-file", f.Name(),
		"--json-schema", req.Schema, "--model", req.Model}
	if progress == nil {
		args = append(args, "--output-format", "json")
	} else {
		args = append(args, "--output-format", "stream-json", "--verbose")
	}
	cmd := exec.CommandContext(ctx, c.Bin, append(args, toolArgs...)...)
	cmd.Dir = dir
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
