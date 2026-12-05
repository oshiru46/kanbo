package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"kanbo/internal/store"
)

// asking sets up a coding request whose agent first asks Kanbo to run the given command and, once it goes
// on, writes LATER.md. own makes it the user's own request; otherwise it comes from someone else and its
// run is allowed by hand.
func asking(t *testing.T, env store.Environment, own bool, command string) (*harness, *fakeCoder, string) {
	t.Helper()
	repo := newRepo(t)
	env.Workdirs, env.AutoRun = []string{filepath.Dir(repo)}, true
	h, coder, _ := codingHarness(t, repo, env, workOut("終わりました", "", ""))
	coder.asks = [][]askedCommand{{{Command: command, Reason: "動作の確認に必要です"}}}
	coder.later = map[string]string{"LATER.md": "later\n"}
	if own {
		h.addSelf("リポジトリにメモを足して")
	} else {
		h.add("リポジトリにメモを足して")
		h.drainAll()
		if err := h.st.DecideStep(context.Background(), h.steps()[1].ID, true); err != nil {
			t.Fatal(err)
		}
	}
	h.drainAll()
	return h, coder, repo
}

func stepOps(t *testing.T, h *harness) []store.StepOp {
	t.Helper()
	ops, err := h.st.ListStepOps(context.Background(), h.steps()[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	return ops
}

// A step that needs a command run stops and shows it; once allowed, Kanbo runs it and the step goes on with
// what it printed. The work of both halves counts as the step's changes.
func TestStepStopsForCommandsAndGoesOn(t *testing.T) {
	ctx := context.Background()
	h, coder, repo := asking(t, store.Environment{}, true, "echo kanbo-op-ok")
	st := h.steps()[1]
	waiting, err := h.st.ListWaitingSteps(ctx)
	if err != nil || st.State != store.StepApproval || len(waiting) != 1 || len(waiting[0].Operations) != 1 || waiting[0].Operations[0].Command != "echo kanbo-op-ok" {
		t.Fatalf("the step must wait with its command: %s, waiting: %+v %v", stepSummary(h.steps()), waiting, err)
	}
	if len(coder.calls) != 1 || !strings.Contains(st.Result, "NOTES.md") || stepOps(t, h)[0].Output != "" {
		t.Fatalf("nothing may have run yet: calls %d, result %q", len(coder.calls), st.Result)
	}
	if err := h.st.DecideStep(ctx, st.ID, true); err != nil {
		t.Fatal(err)
	}
	h.drainAll()

	st = h.steps()[1]
	ops := stepOps(t, h)
	if st.State != store.StepDone || len(ops) != 1 || ops[0].State != store.OpDone || !strings.Contains(ops[0].Output, "kanbo-op-ok") {
		t.Fatalf("step: %s, ops: %+v", stepSummary(h.steps()), ops)
	}
	if len(coder.calls) != 2 {
		t.Fatalf("coder calls: %d", len(coder.calls))
	}
	if in := coder.calls[1].Input; !strings.Contains(in, "kanbo-op-ok") || !strings.Contains(in, `"progress_so_far":"NOTES.md`) {
		t.Errorf("the agent must be told how its command went: %s", in)
	}
	if !strings.Contains(st.Diff, "NOTES.md") || !strings.Contains(st.Diff, "LATER.md") {
		t.Errorf("the diff must cover the whole step: %s", st.Diff)
	}
	if st.Landed != store.LandMerged || mustGit(t, repo, "status", "--porcelain") != "" {
		t.Errorf("landed %q (%s)", st.Landed, st.LandNote)
	}
}

// Refusing the commands does not fail the step: it goes on knowing that they were not run.
func TestRefusedCommandsAreNotRun(t *testing.T) {
	h, coder, _ := asking(t, store.Environment{}, true, "echo kanbo-op-ok")
	if err := h.st.DecideStep(context.Background(), h.steps()[1].ID, false); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	ops := stepOps(t, h)
	if st := h.steps()[1]; st.State != store.StepDone || len(ops) != 1 || ops[0].State != store.OpRefused || ops[0].Output != "" {
		t.Fatalf("step: %s, ops: %+v", stepSummary(h.steps()), ops)
	}
	if in := coder.calls[1].Input; !strings.Contains(in, `"state":"refused"`) {
		t.Errorf("the agent must be told about the refusal: %s", in)
	}
}

// An environment can let the commands through without asking, but only for the user's own requests.
func TestCommandsWithoutAsking(t *testing.T) {
	h, _, _ := asking(t, store.Environment{AutoOps: true}, true, "echo kanbo-op-ok")
	if ops := stepOps(t, h); h.steps()[1].State != store.StepDone || len(ops) != 1 || ops[0].State != store.OpDone {
		t.Fatalf("own request: %s, ops: %+v", stepSummary(h.steps()), ops)
	}
	h2, _, _ := asking(t, store.Environment{AutoOps: true}, false, "echo kanbo-op-ok")
	if ops := stepOps(t, h2); h2.steps()[1].State != store.StepApproval || len(ops) != 1 || ops[0].State != store.OpPending {
		t.Fatalf("a request from someone else must wait: %s, ops: %+v", stepSummary(h2.steps()), ops)
	}
}

// A tool the check needs is missing: the agent is told to ask before installing it, and the question waits
// for the human even where commands run without asking. Once the human says yes, the install goes the usual
// way of commands, and the agent goes on with how it went.
func TestMissingToolIsAskedBeforeInstalling(t *testing.T) {
	for _, want := range []string{"## 確かめるためのツールが足りないとき", "「インストールする」「今回は確認なしで進める」", "同じ質問を繰り返さない", "このタスクでは〜を入れないとユーザーが答えた"} {
		if !strings.Contains(codePrompt, want) {
			t.Errorf("the coding prompt must say %q", want)
		}
	}
	ctx := context.Background()
	q := "ブラウザでの動作確認に要る node と playwright が、この環境（このPC）にありません。インストールしますか？"
	h, coder, _ := started(t, store.Environment{AutoOps: true}, func(_ *harness, coder *fakeCoder, _ string) {
		coder.extra = []m{{"question": q, "question_options": []string{"インストールする", "今回は確認なしで進める"}}}
		coder.asks = [][]askedCommand{nil, {{Command: "echo kanbo-installed", Reason: "動作確認に要る playwright を入れます"}}}
		coder.later = map[string]string{"LATER.md": "checked\n"}
	})
	st := h.steps()[1]
	waiting, err := h.st.ListWaitingSteps(ctx)
	if err != nil || st.State != store.StepApproval || len(waiting) != 1 || waiting[0].Question == nil || waiting[0].Question.Question != q {
		t.Fatalf("the step must wait with the question, also with auto_ops: %s, waiting: %+v %v", stepSummary(h.steps()), waiting, err)
	}
	if ops := stepOps(t, h); len(ops) != 0 || len(coder.calls) != 1 {
		t.Fatalf("nothing may be installed before the answer: ops %+v, calls %d", ops, len(coder.calls))
	}
	if err := h.st.AnswerStep(ctx, st.ID, "インストールする"); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	ops := stepOps(t, h)
	if st := h.steps()[1]; st.State != store.StepDone || len(ops) != 1 || ops[0].State != store.OpDone || len(coder.calls) != 3 {
		t.Fatalf("step: %s, ops: %+v, calls %d", stepSummary(h.steps()), ops, len(coder.calls))
	}
	if in := coder.calls[1].Input; !strings.Contains(in, `"answer":"インストールする"`) {
		t.Errorf("the agent must be given the answer: %s", in)
	}
	if in := coder.calls[2].Input; !strings.Contains(in, "kanbo-installed") || !strings.Contains(in, `"state":"done"`) {
		t.Errorf("the agent must be told how the install went: %s", in)
	}
}

// A command that fails is reported to the agent as failed, with its exit code.
func TestFailedCommand(t *testing.T) {
	h, coder, _ := asking(t, store.Environment{AutoOps: true}, true, "exit 3")
	ops := stepOps(t, h)
	if len(ops) != 1 || ops[0].State != store.OpFailed || ops[0].ExitCode != 3 {
		t.Fatalf("ops: %+v", ops)
	}
	if in := coder.calls[1].Input; !strings.Contains(in, `"state":"failed"`) || !strings.Contains(in, `"exit_code":3`) {
		t.Errorf("input: %s", in)
	}
}

// A step cannot keep asking: its allowance is limited, and unusable commands are dropped.
func TestCommandAllowance(t *testing.T) {
	many := make([]askedCommand, 10)
	for i := range many {
		many[i] = askedCommand{Command: "echo x"}
	}
	if got := len(wanted(many, 0)); got != maxOpsAtOnce {
		t.Errorf("at once: %d", got)
	}
	if got := len(wanted(many, maxStepOps-1)); got != 1 {
		t.Errorf("near the limit: %d", got)
	}
	if got := len(wanted(many, maxStepOps)); got != 0 {
		t.Errorf("at the limit: %d", got)
	}
	if got := wanted([]askedCommand{{Command: "  "}, {Command: strings.Repeat("x", store.MaxOpCommand+1)}, {Command: " echo ok "}}, 0); len(got) != 1 || got[0].Command != "echo ok" {
		t.Errorf("unusable commands: %+v", got)
	}
}
