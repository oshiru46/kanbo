package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// envWorkHarness sets up one request the secretary answers by asking for work in the environment "このPC":
// action is "check" or "run". The rest of replies are what the model says afterwards.
func envWorkHarness(t *testing.T, env store.Environment, action string, coder llm.Coder, replies ...any) *harness {
	t.Helper()
	out := workOut("このPCの状態を確かめる", "", "")
	out["title"], out["category"], out["environment"], out["environment_action"] = "環境を確かめる", "other", "このpc", action
	h := newHarness(t, append([]any{triageTask("環境を確かめる"), out}, replies...)...)
	h.eng.Coder, h.eng.WorkRoot = coder, t.TempDir()
	h.eng.Agents = func(context.Context) []llm.Status {
		return []llm.Status{{ID: "claude", Installed: true, LoggedIn: true, Detail: "claude.ai", LoginCommand: "claude auth login"}}
	}
	env.Name, env.Kind, env.Agent, env.MaxParallel, env.Enabled, env.Default = "このPC", store.EnvLocal, "claude:sonnet", 1, true, true
	if _, err := h.st.SaveEnvironment(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	return h
}

// Asked to see whether an environment works, the secretary has Kanbo really check it, without waiting for
// the human, and answers from what was found.
func TestEnvironmentCheckStep(t *testing.T) {
	repo := newRepo(t)
	coder := &probeCoder{}
	h := envWorkHarness(t, store.Environment{Workdirs: []string{filepath.Dir(repo)}}, "check", coder, workOut("使える状態です", "", ""))
	h.add("このPCで Claude が動くか確かめて")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	check := steps[1]
	if check.Action != store.ActionCheck || check.State != store.StepDone || check.EnvID == "" {
		t.Fatalf("check step: %+v", check)
	}
	for _, want := range []string{"[OK] エージェント：claude:sonnet", "[OK] エージェントを動かす", "実行できます"} {
		if !strings.Contains(check.Result, want) {
			t.Errorf("result lacks %q: %s", want, check.Result)
		}
	}
	if coder.lastSpec != "claude:sonnet" {
		t.Errorf("the agent must really be started, as the environment's agent: %q", coder.lastSpec)
	}
	// The secretary is shown the environments, and what was found when it writes the answer.
	if in := h.llm.calls[1].Input; !strings.Contains(in, `"environments":[{"name":"このPC","kind":"local","can_run_commands":false,"settings":{`) {
		t.Errorf("the secretary must be shown the environments: %s", in)
	}
	if in := h.llm.calls[len(h.llm.calls)-1].Input; !strings.Contains(in, "[OK] エージェントを動かす") {
		t.Errorf("the answer must be written from the checks: %s", in)
	}
	if task := h.onlyTask(); task.State != store.TaskAwaitingApproval || task.Research != "使える状態です" {
		t.Errorf("task: %+v", task)
	}
}

// What the check finds wrong fails the step, with everything that was looked at in its result.
func TestEnvironmentCheckStepFindsProblems(t *testing.T) {
	coder := &probeCoder{}
	h := envWorkHarness(t, store.Environment{}, "check", coder, workOut("フォルダが未登録です", "", ""))
	h.add("このPCで Claude が動くか確かめて")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].State != store.StepFailed || !strings.Contains(steps[1].Error, "直すところ") {
		t.Fatalf("steps: %s", stepSummary(steps))
	}
	if !strings.Contains(steps[1].Result, "[NG] 作業してよいフォルダ") || !strings.Contains(steps[1].Result, "[OK] エージェントを動かす") {
		t.Errorf("result: %s", steps[1].Result)
	}
	if steps[2].State != store.StepDone {
		t.Errorf("the answer must still be written: %s", stepSummary(steps))
	}
}

// With the environment's option on, a request that is not about a repository is done by an agent running
// commands there, from an empty folder that is removed afterwards, once the human allowed it.
func TestHostWorkStep(t *testing.T) {
	coder := &fakeCoder{}
	h := envWorkHarness(t, store.Environment{HostWork: true}, "run", coder, workOut("入れました", "", ""))
	ctx := context.Background()
	h.add("このPCに jq を入れて")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 3 || steps[1].Action != store.ActionHost || steps[1].State != store.StepApproval || len(coder.calls) != 0 {
		t.Fatalf("the run must wait for approval: %s (coder calls: %d)", stepSummary(steps), len(coder.calls))
	}
	if steps[1].Resource != "env:"+steps[1].EnvID {
		t.Errorf("steps changing the same environment must not run at once: %q", steps[1].Resource)
	}
	waiting, err := h.st.ListWaitingSteps(ctx)
	if err != nil || len(waiting) != 1 || waiting[0].EnvName != "このPC" || waiting[0].Action != store.ActionHost {
		t.Fatalf("waiting: %+v %v", waiting, err)
	}
	if in := h.llm.calls[1].Input; !strings.Contains(in, `"can_run_commands":true`) {
		t.Errorf("the secretary must be told that commands can be run there: %s", in)
	}
	if err := h.st.DecideStep(ctx, steps[1].ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()

	steps = h.steps()
	if steps[1].State != store.StepDone || !strings.Contains(steps[1].Result, "NOTES.md を足しました") || !strings.Contains(steps[1].Result, "実際に実行した結果") {
		t.Fatalf("run: %+v", steps[1])
	}
	if len(coder.calls) != 1 {
		t.Fatalf("coder calls: %d", len(coder.calls))
	}
	call := coder.calls[0]
	if !call.AllowShell || call.System != hostPrompt || call.Model != "claude:sonnet" || strings.HasPrefix(call.Dir, h.eng.WorkRoot) {
		t.Errorf("call: shell %v, model %q, dir %q", call.AllowShell, call.Model, call.Dir)
	}
	if _, err := os.Stat(call.Dir); !os.IsNotExist(err) {
		t.Errorf("the work folder must be gone: %v", err)
	}
	if !strings.Contains(call.Input, `"environment":{"command_shell":`) || !strings.Contains(call.Input, `"name":"このPC"`) {
		t.Errorf("the agent must be told where it works: %s", call.Input)
	}
	if steps[2].State != store.StepDone {
		t.Errorf("steps: %s", stepSummary(steps))
	}
}

// With the option off (the default), nothing is run: the secretary's answer stands as written.
func TestHostWorkIsOffByDefault(t *testing.T) {
	coder := &fakeCoder{}
	h := envWorkHarness(t, store.Environment{}, "run", coder)
	h.add("このPCに jq を入れて")
	h.drainAll()

	if steps := h.steps(); len(steps) != 1 || steps[0].State != store.StepDone || len(coder.calls) != 0 {
		t.Fatalf("steps: %s (coder calls: %d)", stepSummary(steps), len(coder.calls))
	}
	if task := h.onlyTask(); task.State != store.TaskAwaitingApproval || task.Research != "このPCの状態を確かめる" {
		t.Errorf("task: %+v", task)
	}
}

// A part of a plan that asks for commands where they may not be run is answered in writing, saying why.
func TestHostWorkPartWithoutTheOption(t *testing.T) {
	plan := m{"category": "other", "plan": []m{
		{"key": "a", "title": "jq を入れる", "category": "other", "instructions": "jq を入れる", "environment": "このPC", "environment_action": "run"},
		{"key": "b", "title": "使い方を調べる", "category": "research", "instructions": "jq の使い方を調べる"}}}
	h := newHarness(t, triageTask("jq を入れる"), plan, partReply("手順です", true), partReply("使い方です", true), workOut("まとめ", "", ""))
	coder := &fakeCoder{}
	h.eng.Coder, h.eng.WorkRoot = coder, t.TempDir()
	if _, err := h.st.SaveEnvironment(context.Background(), store.Environment{Name: "このPC", Kind: store.EnvLocal, MaxParallel: 1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	h.add("このPCに jq を入れて、使い方も教えて")
	h.drainAll()

	steps := h.steps()
	if len(steps) != 4 || len(coder.calls) != 0 {
		t.Fatalf("steps: %s (coder calls: %d)", stepSummary(steps), len(coder.calls))
	}
	if a := steps[1]; a.Action != store.ActionHost || a.State != store.StepDone || !strings.Contains(a.Result, "コマンドは実行していません") || !strings.Contains(a.Result, "設定になっていません") {
		t.Errorf("part a: %+v", a)
	}
	if b := steps[2]; b.Action != "" || b.EnvID != "" {
		t.Errorf("part b: %+v", b)
	}
}

func TestEnvRoute(t *testing.T) {
	envs := []store.Environment{{ID: "a", Name: "このPC", Enabled: true, Default: true}, {ID: "b", Name: "WSL(Ubuntu)", Enabled: true}, {ID: "c", Name: "止めた環境"}}
	for name, want := range map[string]string{"WSL(Ubuntu)": "b", " wsl(ubuntu) ": "b", "": "a", "止めた環境": "", "ない環境": ""} {
		if got := envRoute(envs, name); got.EnvID != want || got.Note == "" {
			t.Errorf("envRoute(%q) = %+v, want %q", name, got, want)
		}
	}
}
