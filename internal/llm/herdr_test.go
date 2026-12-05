package llm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHerdr plays the herdr CLI: it answers each command from a script and remembers what it was asked.
type fakeHerdr struct {
	t     *testing.T
	dir   string
	calls []string
	// start is the error code "agent start" fails with; prompts and waits are what "agent prompt" and
	// "agent wait" answer, in order. An answer is a state, or "!code" for an error. "+idle" writes the
	// result file first, as the agent would.
	start   string
	prompts []string
	waits   []string
	result  string
}

func (f *fakeHerdr) answer(script *[]string) ([]byte, []byte, error) {
	if len(*script) == 0 {
		f.t.Fatalf("herdr was asked more than the test expects: %v", f.calls)
	}
	a := (*script)[0]
	*script = (*script)[1:]
	if code, ok := strings.CutPrefix(a, "!"); ok {
		return nil, []byte(`{"id":"x","error":{"code":"` + code + `","message":"` + code + `"}}`), errors.New("exit status 1")
	}
	if state, ok := strings.CutPrefix(a, "+"); ok {
		a = state
		if err := os.WriteFile(filepath.Join(f.dir, herdrStepDir, "result.json"), []byte(f.result), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	return []byte(`{"id":"x","result":{"agent":{"agent_status":"` + a + `"}}}`), nil, nil
}

func (f *fakeHerdr) run(_ context.Context, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] + " " + args[1] {
	case "workspace create":
		return []byte(`{"id":"x","result":{"workspace":{"workspace_id":"w7"},"root_pane":{"pane_id":"w7:p1"}}}`), nil, nil
	case "workspace close":
		return []byte(`{"id":"x","result":{"type":"ok"}}`), nil, nil
	case "agent start":
		if f.start != "" {
			return nil, []byte(`{"id":"x","error":{"code":"` + f.start + `","message":"not ready"}}`), errors.New("exit status 1")
		}
		return []byte(`{"id":"x","result":{"agent":{"agent_status":"idle"}}}`), nil, nil
	case "agent prompt":
		return f.answer(&f.prompts)
	case "agent wait":
		return f.answer(&f.waits)
	}
	f.t.Fatalf("unexpected herdr command: %v", args)
	return nil, nil, nil
}

func (f *fakeHerdr) called(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func herdrRun(t *testing.T, f *fakeHerdr) (Response, error, []string) {
	t.Helper()
	f.t, f.dir = t, t.TempDir()
	if f.result == "" {
		f.result = `{"result":"done","succeeded":true}`
	}
	var blocked []string
	req := CodeRequest{Request: Request{System: "SYSTEM", Input: `{"step":1}`, Schema: `{"type":"object"}`, Model: "sonnet"}, Dir: f.dir,
		Herdr: &HerdrRun{Label: "Kanbo: メモ", Blocked: func(what string) { blocked = append(blocked, what) }}}
	h := &herdrCLI{run: f.run}
	resp, err := runInHerdr(context.Background(), h, req, codeArgs(req))
	if _, statErr := os.Stat(filepath.Join(f.dir, herdrStepDir)); !os.IsNotExist(statErr) {
		t.Errorf("the hand-over folder must be gone afterwards: %v", statErr)
	}
	if f.called("workspace close w7") != 1 {
		t.Errorf("the workspace must be closed once: %v", f.calls)
	}
	return resp, err, blocked
}

func TestHerdrRun(t *testing.T) {
	f := &fakeHerdr{prompts: []string{"+idle"}}
	resp, err, blocked := herdrRun(t, f)
	if err != nil || string(resp.JSON) != f.result || len(blocked) != 0 {
		t.Fatalf("resp %s, err %v, blocked %v", resp.JSON, err, blocked)
	}
	if want := "workspace create --cwd " + f.dir + " --label Kanbo: メモ --no-focus"; f.calls[0] != want {
		t.Errorf("first call %q, want %q", f.calls[0], want)
	}
	start := f.calls[1]
	for _, want := range []string{"--kind claude --pane w7:p1", "-- --append-system-prompt-file " + filepath.Join(f.dir, herdrStepDir, "system.md") + " --model sonnet --safe-mode --permission-mode acceptEdits --tools Read,Edit,Write,Glob,Grep --allowedTools Read,Edit,Write,Glob,Grep"} {
		if !strings.Contains(start, want) {
			t.Errorf("agent start %q lacks %q", start, want)
		}
	}
}

// The agent is handed the step and the form of its answer through files in the work folder.
func TestHerdrRunHandsTheStepOver(t *testing.T) {
	f := &fakeHerdr{}
	var system, input string
	f.prompts = []string{"+idle"}
	f.t, f.dir, f.result = t, t.TempDir(), `{"result":"ok"}`
	h := &herdrCLI{run: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "agent" && args[1] == "prompt" {
			s, _ := os.ReadFile(filepath.Join(f.dir, herdrStepDir, "system.md"))
			i, _ := os.ReadFile(filepath.Join(f.dir, herdrStepDir, "input.json"))
			system, input = string(s), string(i)
		}
		return f.run(ctx, args...)
	}}
	req := CodeRequest{Request: Request{System: "SYSTEM", Input: `{"step":1}`, Schema: `{"type":"object","x":1}`, Model: "sonnet"}, Dir: f.dir, Herdr: &HerdrRun{}}
	if _, err := runInHerdr(context.Background(), h, req, codeArgs(req)); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(system, "SYSTEM") || !strings.Contains(system, `{"type":"object","x":1}`) || !strings.Contains(system, "result.json") || input != `{"step":1}` {
		t.Errorf("system %q, input %q", system, input)
	}
}

// Where the agent stops for the human, Kanbo answers nothing: it says so and waits.
func TestHerdrRunWaitsForTheHuman(t *testing.T) {
	f := &fakeHerdr{start: "agent_not_ready", waits: []string{"idle", "working", "+done"}, prompts: []string{"blocked"}}
	resp, err, blocked := herdrRun(t, f)
	if err != nil || string(resp.JSON) != f.result {
		t.Fatalf("resp %s, err %v", resp.JSON, err)
	}
	if len(blocked) != 2 || !strings.Contains(blocked[0], "起動時") || !strings.Contains(blocked[1], "Kanbo: メモ") {
		t.Errorf("blocked: %q", blocked)
	}
	if f.called("agent send-keys") != 0 || f.called("pane send") != 0 {
		t.Errorf("nothing may be typed into the agent's dialogs: %v", f.calls)
	}
	// A prompt the agent refuses because it is at a question counts as blocked too.
	f = &fakeHerdr{prompts: []string{"!agent_blocked"}, waits: []string{"+idle"}}
	if _, err, blocked := herdrRun(t, f); err != nil || len(blocked) != 1 {
		t.Errorf("err %v, blocked %q", err, blocked)
	}
}

func TestHerdrRunWithoutAResult(t *testing.T) {
	// Settled without the result: asked again, and then it is there.
	f := &fakeHerdr{prompts: []string{"idle", "+idle"}}
	if resp, err, _ := herdrRun(t, f); err != nil || string(resp.JSON) != f.result || f.called("agent prompt") != 2 {
		t.Errorf("resp %s, err %v, calls %v", resp.JSON, err, f.calls)
	}
	// What is not a JSON object is no result.
	f = &fakeHerdr{prompts: []string{"+idle", "+idle", "+idle"}, result: "done!"}
	if _, err, _ := herdrRun(t, f); err == nil || f.called("agent prompt") != 3 {
		t.Errorf("err %v, calls %v", err, f.calls)
	}
	// The session was closed in herdr.
	f = &fakeHerdr{prompts: []string{"!agent_not_found"}}
	if _, err, _ := herdrRun(t, f); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Errorf("err %v", err)
	}
	// Herdr itself fails.
	f = &fakeHerdr{start: "server_not_running"}
	if _, err, _ := herdrRun(t, f); herdrCode(err) != "server_not_running" {
		t.Errorf("err %v", err)
	}
}
