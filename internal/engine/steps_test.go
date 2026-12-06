package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type dep = map[string]string

// planPart is one entry of a plan in a fake work reply. deps are "key" (needs success) or "key?" (finished is enough).
func planPart(key, title, resource string, deps ...string) m {
	on := []dep{}
	for _, d := range deps {
		need := store.NeedSuccess
		if strings.HasSuffix(d, "?") {
			d, need = strings.TrimSuffix(d, "?"), store.NeedFinished
		}
		on = append(on, dep{"key": d, "need": need})
	}
	return m{"key": key, "title": title, "category": "research", "instructions": title + "を調べる", "resource": resource, "depends_on": on}
}

func planReply(parts ...m) m { return m{"category": "research", "plan": parts} }

func partReply(result string, ok bool) m {
	reason := ""
	if !ok {
		reason = "見つからなかった"
	}
	return m{"result": result, "succeeded": ok, "failure_reason": reason}
}

// drainAll runs jobs to the end, moving the clock past retry backoffs.
func (h *harness) drainAll() int {
	h.t.Helper()
	n := 0
	for idle := 0; idle < 2; {
		if did := h.drain(); did > 0 {
			n, idle = n+did, 0
			continue
		}
		idle++
		h.clock = h.clock.Add(time.Minute)
	}
	return n
}

func (h *harness) steps() []store.Step {
	h.t.Helper()
	steps, err := h.st.ListSteps(context.Background(), h.onlyTask().ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return steps
}

// summary renders steps as "kind:title=state" for compact comparisons.
func stepSummary(steps []store.Step) string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Kind+":"+s.Title+"="+s.State)
	}
	return strings.Join(out, " ")
}

type stepIn struct {
	MayPlan bool `json:"may_plan"`
	Step    struct {
		Title        string `json:"title"`
		Instructions string `json:"instructions"`
	} `json:"step"`
	Inputs      []stepResult `json:"inputs"`
	StepResults []stepResult `json:"step_results"`
}

func parseStepIn(t *testing.T, req llm.Request) stepIn {
	t.Helper()
	var in stepIn
	if err := json.Unmarshal([]byte(req.Input), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

// A task answered directly still has one step, so it shows up in the graph.
func TestDirectAnswerIsOneStep(t *testing.T) {
	out := workOut("調べた", "", "")
	out["category"], out["summary"] = "admin", "締め切りは12月31日です。"
	h := newHarness(t, triageTask("手続き"), out)
	h.add("手続きをお願いします")
	if n := h.drain(); n != 2 {
		t.Fatalf("ran %d jobs, want 2", n)
	}
	steps := h.steps()
	if got := stepSummary(steps); got != "answer:調査と回答=done" {
		t.Fatalf("steps: %s", got)
	}
	if steps[0].Category != "admin" || steps[0].Result != "締め切りは12月31日です。" || h.onlyTask().Category != "admin" || h.onlyTask().PlanRev != 1 {
		t.Fatalf("step %+v task %+v", steps[0], h.onlyTask())
	}
	if !parseStepIn(t, h.llm.calls[1]).MayPlan {
		t.Error("the root step must be allowed to plan")
	}
}

// The root step splits the task; parts run as their dependencies allow; the final step gets every result.
func TestPlanRunsPartsThenFinal(t *testing.T) {
	final := workOut("3つの結果のまとめ", "", "")
	final["summary"], final["category"] = "Bが最適です。", "research"
	// A plan in the final step's output is ignored: a task is split once per round.
	final["plan"] = []m{planPart("x", "さらに分割", ""), planPart("y", "さらに分割2", "")}
	h := newHarness(t, triageTask("製品の比較"),
		planReply(planPart("a", "製品A", ""), planPart("b", "製品B", ""), planPart("c", "Aの価格", "", "a")),
		partReply("Aの結果", true), partReply("Bの結果", true), partReply("Cの結果", true), final)
	h.add("製品AとBを比べてください")

	// triage, root (plan), three parts, final
	if n := h.drain(); n != 6 {
		t.Fatalf("ran %d jobs, want 6", n)
	}
	steps := h.steps()
	if got := stepSummary(steps); got != "plan:計画=done part:製品A=done part:製品B=done part:Aの価格=done final:まとめと回答=done" {
		t.Fatalf("steps: %s", got)
	}
	if len(steps[3].Depends) != 1 || steps[3].Depends[0] != (store.Dep{Step: steps[1].ID, Need: store.NeedSuccess}) {
		t.Fatalf("dependency of c: %+v", steps[3].Depends)
	}
	if len(steps[4].Depends) != 3 || steps[4].Depends[0].Need != store.NeedFinished {
		t.Fatalf("the final step waits for every part: %+v", steps[4].Depends)
	}
	// a and b have no dependencies and ran first; c ran after a and was given a's result.
	a, c := parseStepIn(t, h.llm.calls[2]), parseStepIn(t, h.llm.calls[4])
	if a.Step.Title != "製品A" || a.Step.Instructions != "製品Aを調べる" || len(a.Inputs) != 0 {
		t.Fatalf("input of a: %+v", a)
	}
	if c.Step.Title != "Aの価格" || len(c.Inputs) != 1 || c.Inputs[0].Result != "Aの結果" || c.Inputs[0].State != store.StepDone {
		t.Fatalf("input of c: %+v", c)
	}
	fin := parseStepIn(t, h.llm.calls[5])
	if fin.MayPlan || len(fin.StepResults) != 3 || fin.StepResults[1].Result != "Bの結果" {
		t.Fatalf("input of the final step: %+v", fin)
	}
	task := h.onlyTask()
	if task.State != store.TaskDone || task.Research != "3つの結果のまとめ" || task.Summary != "Bが最適です。" || task.Category != "research" {
		t.Fatalf("task: %+v", task)
	}
	if h.llm.calls[2].Model != "work-model" {
		t.Errorf("parts use the work agent, got %q", h.llm.calls[2].Model)
	}
}

// A part that fails (by its own judgement or because its job gave up) does not fail the task: steps that
// needed it to succeed are skipped, steps that only needed it to be over go on, and the final step is told.
func TestFailedPartsSkipDependents(t *testing.T) {
	boom := errors.New("model unavailable")
	h := newHarness(t, triageTask("調査"),
		planReply(planPart("a", "前提", ""), planPart("b", "前提が要る", "", "a"), planPart("c", "前提なしでも進む", "", "a?"), planPart("d", "落ちる", "")),
		partReply("", false), // a judges itself failed
		boom,                 // d, first attempt
		partReply("cの結果", true),
		boom, boom, // d, second and third attempt
		workOut("分かった範囲のまとめ", "", ""))
	h.add("調べてください")
	h.drainAll()

	steps := h.steps()
	if got := stepSummary(steps); got != "plan:計画=done part:前提=failed part:前提が要る=skipped part:前提なしでも進む=done part:落ちる=failed final:まとめと回答=done" {
		t.Fatalf("steps: %s", got)
	}
	if steps[1].Error != "見つからなかった" || steps[4].Error != "model unavailable" || steps[2].Error == "" {
		t.Fatalf("errors: %q %q %q", steps[1].Error, steps[4].Error, steps[2].Error)
	}
	if c := parseStepIn(t, h.llm.calls[4]); len(c.Inputs) != 1 || c.Inputs[0].State != store.StepFailed {
		t.Fatalf("input of c: %+v", c)
	}
	fin := parseStepIn(t, h.llm.calls[len(h.llm.calls)-1])
	var states []string
	for _, r := range fin.StepResults {
		states = append(states, r.State)
	}
	if got := strings.Join(states, " "); got != "failed skipped done failed" {
		t.Fatalf("states given to the final step: %s", got)
	}
	// With parts failed the task waits for the human to have it done again, whatever the secretary said.
	if task := h.onlyTask(); task.State != store.TaskTodo || task.ActionKind != store.ActionRetry || !task.UserAction || task.Research != "分かった範囲のまとめ" {
		t.Fatalf("task: %+v", task)
	}
}

// The kind of answer the secretary names decides where the task goes and which buttons the screen shows;
// its own buttons are trimmed, deduplicated and capped, and kept only beside a to-do.
func TestActionKind(t *testing.T) {
	answer := func(kind string, userAction bool, buttons ...string) m {
		out := workOut("調べた", "", "")
		out["action_kind"], out["user_action"], out["action_buttons"] = kind, userAction, buttons
		return out
	}
	for _, c := range []struct {
		name    string
		out     m
		state   string
		kind    string
		buttons string
	}{
		{"ack wins over user_action", answer("ack", true, "押さなくてよい"), store.TaskDone, store.ActionAck, ""},
		{"do makes a to-do", answer("do", false), store.TaskTodo, store.ActionDo, ""},
		{"retry with own buttons", answer("retry", false, " 1Password を解除した。やり直して ", "", "1Password を解除した。やり直して", "別の方法で", "三つ目", "四つ目は捨てられる"),
			store.TaskTodo, store.ActionRetry, "1Password を解除した。やり直して|別の方法で|三つ目"},
		{"unknown kind is not said", answer("whatever", true), store.TaskTodo, "", ""},
		{"no kind, as before", answer("", false), store.TaskDone, "", ""},
		// A reply drafted for work that did not get through must not take the task to approval: approving
		// closes it, and the approval screen has no "やり直す" (the 1Password commit failure did just that).
		{"retry outranks a draft", func() m {
			out := answer("retry", false, "1Password を解除した。やり直して")
			out["draft_reply"] = "コミットに失敗しました。"
			return out
		}(), store.TaskTodo, store.ActionRetry, "1Password を解除した。やり直して"},
		{"choose without a question offers its buttons", answer("choose", false, "案A", "案B"), store.TaskTodo, store.ActionChoose, "案A|案B"},
		{"choose without a question or buttons is not said", answer("choose", false), store.TaskDone, "", ""},
		{"own buttons alone keep a to-do", answer("", false, "続きを進めて"), store.TaskTodo, "", "続きを進めて"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, triageTask("用件"), c.out)
			h.add("お願いします")
			h.drain()
			task := h.onlyTask()
			if task.State != c.state || task.ActionKind != c.kind || strings.Join(task.ActionButtons, "|") != c.buttons {
				t.Fatalf("task: state %s kind %q buttons %q", task.State, task.ActionKind, task.ActionButtons)
			}
			if task.ActionKind == store.ActionRetry && (task.Draft != "" || !task.UserAction) {
				t.Fatalf("a task to do again has no draft to approve and work left: %+v", task)
			}
		})
	}
}

// When the final step itself gives up, the task has no result and fails; the human can retry it.
func TestFailedFinalStepFailsTask(t *testing.T) {
	boom := errors.New("model unavailable")
	h := newHarness(t, triageTask("調査"), planReply(planPart("a", "一つ目", ""), planPart("b", "二つ目", "")),
		partReply("a", true), partReply("b", true), boom, boom, boom, workOut("やり直しの結果", "", ""))
	h.add("調べてください")
	h.drainAll()
	task := h.onlyTask()
	if task.State != store.TaskFailed || !strings.Contains(task.LastError, "model unavailable") {
		t.Fatalf("task: %+v", task)
	}
	if got := stepSummary(h.steps()); !strings.HasSuffix(got, "final:まとめと回答=failed") {
		t.Fatalf("steps: %s", got)
	}
	// Retrying starts a new round; the old steps are no longer the current ones.
	if err := h.st.ReplyToTask(context.Background(), task.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	h.drainAll()
	if got := stepSummary(h.steps()); got != "answer:調査と回答=done" || h.onlyTask().PlanRev != 2 || h.onlyTask().Research != "やり直しの結果" {
		t.Fatalf("after retry: %s %+v", got, h.onlyTask())
	}
}

// A message joining the task while its parts run makes the round obsolete: the final result is not handed to
// the human, and a new round starts with both messages.
func TestSourceChangeDuringPlanStartsNewRound(t *testing.T) {
	h := newHarness(t, triageTask("見積もり"), planReply(planPart("a", "価格", ""), planPart("b", "納期", "")))
	ctx := context.Background()
	h.add("見積もりをお願いします")
	h.llm.replies = append(h.llm.replies, func(llm.Request) any {
		late := h.add("見積もりは税込みでお願いします")
		if ok, err := h.st.AttachEventToTask(ctx, late.ID, h.onlyTask().ID, "同じ依頼"); err != nil || !ok {
			t.Errorf("attach: %v %v", ok, err)
		}
		return partReply("税抜きの価格", true)
	}, partReply("納期", true), workOut("古いまとめ", "", ""), workOut("税込みで作り直し", "", ""))
	h.drainAll()

	d := h.detail(h.onlyTask().ID)
	if d.Task.State != store.TaskDone || d.Task.Research != "税込みで作り直し" || len(d.Sources) != 2 || d.Task.PlanRev != 2 {
		t.Fatalf("task: %+v sources=%d", d.Task, len(d.Sources))
	}
	if got := stepSummary(h.steps()); got != "answer:調査と回答=done" {
		t.Fatalf("current steps: %s", got)
	}
}

func TestPlanPartsValidation(t *testing.T) {
	var plan []planOut
	decode := func(parts ...m) {
		t.Helper()
		b, _ := json.Marshal(parts)
		plan = nil
		if err := json.Unmarshal(b, &plan); err != nil {
			t.Fatal(err)
		}
	}
	// Unknown and self dependencies are dropped; a part without a title or with a repeated key is dropped.
	decode(planPart("a", "A", " Repo:Kanbo ", "zzz", "a"), planPart("b", "B", "", "a?"), planPart("b", "重複", ""), planPart("c", "  ", ""))
	parts := planParts(plan)
	if len(parts) != 2 || len(parts[0].Deps) != 0 || parts[0].Resource != "repo:kanbo" ||
		len(parts[1].Deps) != 1 || parts[1].Deps[0] != (store.PlanDep{Key: "a", Need: store.NeedFinished}) {
		t.Fatalf("parts: %+v", parts)
	}
	// A cycle would leave every part waiting forever: its dependencies are dropped.
	decode(planPart("a", "A", "", "b"), planPart("b", "B", "", "a"))
	if parts := planParts(plan); len(parts) != 2 || len(parts[0].Deps)+len(parts[1].Deps) != 0 {
		t.Fatalf("cycle not broken: %+v", parts)
	}
	// The number of parts is capped.
	var many []m
	for _, k := range strings.Split("a b c d e f g h", " ") {
		many = append(many, planPart(k, k, ""))
	}
	decode(many...)
	if parts := planParts(plan); len(parts) != maxPlanParts {
		t.Fatalf("%d parts, want %d", len(parts), maxPlanParts)
	}
	// An unknown category becomes "other".
	if category("cooking") != "other" || category("coding") != "coding" {
		t.Error("category mapping")
	}
}
