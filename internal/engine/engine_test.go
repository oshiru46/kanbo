package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// fakeLLM answers from a queue of canned outputs (or errors), in call order.
type fakeLLM struct {
	replies   []any
	canSearch bool // what CanSearch reports for every agent
	calls     []llm.Request
}

func (f *fakeLLM) Structured(_ context.Context, req llm.Request) (llm.Response, error) {
	f.calls = append(f.calls, req)
	if len(f.replies) == 0 {
		return llm.Response{}, errors.New("fake: no reply queued")
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	if fn, ok := r.(func(llm.Request) any); ok {
		r = fn(req) // a reply that depends on the request, or that acts while the model is "thinking"
	}
	if err, ok := r.(error); ok {
		return llm.Response{}, err
	}
	b, _ := json.Marshal(r)
	return llm.Response{JSON: b, CostUSD: 0.001}, nil
}

type m = map[string]any

func triageTask(title string) m {
	return m{"decision": "task", "needs_reply": true, "title": title, "reason": "依頼のため"}
}
func workOut(research, draft, question string) m {
	return m{"research": research, "draft_reply": draft, "question": question}
}

type harness struct {
	t     *testing.T
	st    *store.Store
	llm   *fakeLLM
	eng   *Engine
	clock time.Time
}

func newHarness(t *testing.T, replies ...any) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// The store stamps jobs with the real time; start the test clock just ahead of it so they are due.
	h := &harness{t: t, st: st, llm: &fakeLLM{replies: replies}, clock: time.Now().Add(time.Second)}
	h.eng = New(st, h.llm, "triage-model", "work-model")
	h.eng.Now = func() time.Time { return h.clock }
	return h
}

// drain runs jobs until none is runnable at the current clock.
func (h *harness) drain() int {
	h.t.Helper()
	n := 0
	for {
		did, err := h.eng.ProcessOne(context.Background())
		if err != nil {
			h.t.Fatal(err)
		}
		if !did {
			return n
		}
		n++
	}
}

func (h *harness) add(text string) store.Event {
	h.t.Helper()
	ev, _, err := h.st.AddEvent(context.Background(), "", "Teams", "田中", text, "")
	if err != nil {
		h.t.Fatal(err)
	}
	return ev
}

func (h *harness) onlyTask() store.Task {
	h.t.Helper()
	ts, err := h.st.ListTasks(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if len(ts) != 1 {
		h.t.Fatalf("want 1 task, got %d", len(ts))
	}
	return ts[0]
}

func TestEventToApprovedTask(t *testing.T) {
	h := newHarness(t, triageTask("候補日を返信"), workOut("火曜と木曜が候補", "火曜はいかがでしょうか。", ""))
	ctx := context.Background()
	ev := h.add("来週の候補日を教えてください")

	if n := h.drain(); n != 2 {
		t.Fatalf("want 2 jobs (triage, work), ran %d", n)
	}
	task := h.onlyTask()
	if task.State != store.TaskAwaitingApproval || task.Draft != "火曜はいかがでしょうか。" || !task.NeedsReply {
		t.Fatalf("unexpected task: %+v", task)
	}
	if got, _ := h.st.GetEvent(ctx, ev.ID); got.State != store.EventTask || got.TaskID != task.ID {
		t.Fatalf("event not linked: %+v", got)
	}
	if h.llm.calls[0].Model != "triage-model" || h.llm.calls[1].Model != "work-model" {
		t.Fatalf("wrong models: %q %q", h.llm.calls[0].Model, h.llm.calls[1].Model)
	}

	if err := h.st.ApproveTask(ctx, task.ID, "木曜はいかがでしょうか。", false); err != nil {
		t.Fatal(err)
	}
	d, err := h.st.GetTaskDetail(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Task.State != store.TaskDone || d.Task.Draft != "木曜はいかがでしょうか。" {
		t.Fatalf("approve did not keep the human's edit: %+v", d.Task)
	}
	if len(d.Traces) != 2 || d.Traces[0].Kind != "triage" || d.Traces[1].Kind != "work" {
		t.Fatalf("want triage+work traces, got %+v", d.Traces)
	}
	if err := h.st.ApproveTask(ctx, task.ID, "x", false); !errors.Is(err, store.ErrBadState) {
		t.Fatalf("approving a done task must be rejected, got %v", err)
	}
}

func TestNoTaskThenHumanPromotes(t *testing.T) {
	h := newHarness(t,
		m{"decision": "no_task", "needs_reply": false, "title": "", "reason": "お礼のため"},
		workOut("対応不要と思われる", "", ""))
	ctx := context.Background()
	ev := h.add("ありがとうございました")
	h.drain()

	got, _ := h.st.GetEvent(ctx, ev.ID)
	if got.State != store.EventNoTask || got.Reason != "お礼のため" {
		t.Fatalf("unexpected event: %+v", got)
	}
	if ts, _ := h.st.ListTasks(ctx); len(ts) != 0 {
		t.Fatalf("no task expected, got %d", len(ts))
	}

	task, err := h.st.PromoteEvent(ctx, ev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.PromoteEvent(ctx, ev.ID); !errors.Is(err, store.ErrBadState) {
		t.Fatalf("second promote must be rejected, got %v", err)
	}
	h.drain()
	d, _ := h.st.GetTaskDetail(ctx, task.ID)
	if d.Task.State != store.TaskAwaitingApproval {
		t.Fatalf("promoted task should have been worked: %+v", d.Task)
	}
	kinds := []string{}
	for _, tr := range d.Traces {
		kinds = append(kinds, tr.Kind)
	}
	if len(kinds) != 3 || kinds[1] != "human_override" {
		t.Fatalf("want triage, human_override, work traces; got %v", kinds)
	}
}

func TestQuestionThenAnswerResumes(t *testing.T) {
	h := newHarness(t, triageTask("NAS比較"),
		workOut("候補を整理中", "", "予算の上限はいくらですか？"),
		workOut("5万円以内ならA", "Aをおすすめします。", ""))
	ctx := context.Background()
	h.add("NASを比較して")
	h.drain()

	task := h.onlyTask()
	if task.State != store.TaskWaitingHuman || task.Question == "" {
		t.Fatalf("want waiting_human with a question: %+v", task)
	}
	if err := h.st.ApproveTask(ctx, task.ID, "", false); !errors.Is(err, store.ErrBadState) {
		t.Fatalf("cannot approve while a question is open, got %v", err)
	}
	if err := h.st.ReplyToTask(ctx, task.ID, "5万円です", nil); err != nil {
		t.Fatal(err)
	}
	h.drain()

	d, _ := h.st.GetTaskDetail(ctx, task.ID)
	if d.Task.State != store.TaskAwaitingApproval || d.Task.Question != "" || d.Task.Research != "5万円以内ならA" {
		t.Fatalf("unexpected task after answer: %+v", d.Task)
	}
	if len(d.Messages) != 2 || d.Messages[0].Who != "secretary" || d.Messages[1].Who != "human" {
		t.Fatalf("conversation not recorded: %+v", d.Messages)
	}
	// The second work call must see the human's answer and the previous research.
	var in struct {
		Conversation []struct{ Who, Text string }
		Previous     string `json:"previous_research"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[2].Input), &in); err != nil {
		t.Fatal(err)
	}
	if len(in.Conversation) != 2 || in.Conversation[1].Text != "5万円です" || in.Previous != "候補を整理中" {
		t.Fatalf("answer not passed to the model: %+v", in)
	}
}

func TestRetryWithBackoffThenFailAndRequeue(t *testing.T) {
	boom := errors.New("provider down")
	h := newHarness(t, triageTask("調査"), boom, boom, boom, workOut("できた", "", ""))
	ctx := context.Background()
	h.add("調べて")

	if n := h.drain(); n != 2 { // triage ok, work attempt 1 fails
		t.Fatalf("want 2 jobs run, got %d", n)
	}
	if n := h.drain(); n != 0 {
		t.Fatalf("retry must wait for backoff, but %d job(s) ran immediately", n)
	}
	if task := h.onlyTask(); task.State != store.TaskRunning {
		t.Fatalf("task should stay running between retries: %+v", task)
	}
	h.clock = h.clock.Add(time.Minute)
	h.drain() // attempt 2 fails
	h.clock = h.clock.Add(time.Minute)
	h.drain() // attempt 3 fails -> final

	task := h.onlyTask()
	if task.State != store.TaskFailed || task.LastError != "provider down" {
		t.Fatalf("want failed task with error: %+v", task)
	}
	h.clock = h.clock.Add(time.Hour)
	if n := h.drain(); n != 0 {
		t.Fatalf("a failed job must not run again, ran %d", n)
	}

	if err := h.st.ReplyToTask(ctx, task.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	h.drain()
	d, _ := h.st.GetTaskDetail(ctx, task.ID)
	if d.Task.State != store.TaskAwaitingApproval || d.Task.LastError != "" {
		t.Fatalf("re-queued task should succeed: %+v", d.Task)
	}
	failed := 0
	for _, tr := range d.Traces {
		if tr.Error != "" {
			failed++
		}
	}
	if failed != 3 {
		t.Fatalf("want 3 failed traces recorded, got %d", failed)
	}
}

func TestTriageFailureLeavesEventForHuman(t *testing.T) {
	boom := errors.New("provider down")
	h := newHarness(t, boom, boom, boom)
	ev := h.add("調べて")
	for i := 0; i < 3; i++ {
		h.drain()
		h.clock = h.clock.Add(time.Minute)
	}
	got, _ := h.st.GetEvent(context.Background(), ev.ID)
	if got.State != store.EventError {
		t.Fatalf("want event in error state, got %+v", got)
	}
	if _, err := h.st.PromoteEvent(context.Background(), ev.ID); err != nil {
		t.Fatalf("human must be able to promote a failed event: %v", err)
	}
}

func TestDuplicateEventIDIsProcessedOnce(t *testing.T) {
	h := newHarness(t, triageTask("一度だけ"), workOut("ok", "", ""))
	ctx := context.Background()
	a, dupA, err := h.st.AddEvent(ctx, "teams-msg-1", "Teams", "田中", "お願いします", "")
	if err != nil || dupA {
		t.Fatalf("first add: dup=%v err=%v", dupA, err)
	}
	b, dupB, err := h.st.AddEvent(ctx, "teams-msg-1", "Teams", "田中", "お願いします（再送）", "")
	if err != nil || !dupB || b.Body != a.Body {
		t.Fatalf("second add must return the original: dup=%v err=%v body=%q", dupB, err, b.Body)
	}
	if n := h.drain(); n != 2 {
		t.Fatalf("want exactly triage+work, ran %d", n)
	}
	h.onlyTask()
}

func TestExpiredLeaseIsReclaimed(t *testing.T) {
	h := newHarness(t, triageTask("引き継ぎ"), workOut("ok", "", ""))
	ctx := context.Background()
	h.add("お願いします")

	// A worker claims the triage job and dies without finishing.
	job, err := h.st.ClaimJob(ctx, h.clock, h.eng.Lease)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if n := h.drain(); n != 0 {
		t.Fatalf("a leased job must not be claimed twice, ran %d", n)
	}
	h.clock = h.clock.Add(h.eng.Lease + time.Second)
	if n := h.drain(); n != 2 {
		t.Fatalf("after the lease expires the job must be picked up, ran %d", n)
	}
	if task := h.onlyTask(); task.State != store.TaskAwaitingApproval {
		t.Fatalf("unexpected task: %+v", task)
	}
}

func TestAgentSelection(t *testing.T) {
	h := newHarness(t,
		triageTask("既定のまま"), workOut("a", "", ""),
		triageTask("指定あり"), workOut("b", "", ""), workOut("c", "", ""), workOut("d", "", ""))
	ctx := context.Background()

	// Saved settings replace the startup defaults.
	if err := h.st.SetSetting(ctx, store.SettingWorkAgent, "codex"); err != nil {
		t.Fatal(err)
	}
	h.add("一件目")
	h.drain()
	if got := h.llm.calls[1].Model; got != "codex" {
		t.Fatalf("work should use the saved default, got %q", got)
	}
	if got := h.llm.calls[0].Model; got != "triage-model" {
		t.Fatalf("triage should keep its own default, got %q", got)
	}

	// The agent chosen for one message wins over the default for that task only.
	if _, _, err := h.st.AddEvent(ctx, "", "手動", "自分", "二件目", "claude:opus"); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if got := h.llm.calls[3].Model; got != "claude:opus" {
		t.Fatalf("work should use the task's agent, got %q", got)
	}

	// Re-running with another agent switches it; an empty choice returns to the default.
	ts, _ := h.st.ListTasks(ctx)
	var id string
	for _, task := range ts {
		if task.Agent == "claude:opus" {
			id = task.ID
		}
	}
	other, none := "claude:haiku", ""
	if err := h.st.ReplyToTask(ctx, id, "やり直し", &other); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if err := h.st.ReplyToTask(ctx, id, "もう一度", &none); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if a, b := h.llm.calls[4].Model, h.llm.calls[5].Model; a != "claude:haiku" || b != "codex" {
		t.Fatalf("re-run agents: got %q then %q", a, b)
	}
}

func (f *fakeLLM) CanSearch(string) bool { return f.canSearch }

// A restart that waits for idleness stops new jobs from starting, so that it gets there.
func TestDrainStartsNoNewJob(t *testing.T) {
	h := newHarness(t, triageTask("候補日を返信"), workOut("火曜と木曜が候補", "火曜はいかがでしょうか。", ""))
	h.add("来週の候補日を教えてください")
	h.eng.Drain(true)
	if n := h.drain(); n != 0 {
		t.Fatalf("a draining engine ran %d jobs", n)
	}
	h.eng.Drain(false)
	if n := h.drain(); n != 2 {
		t.Fatalf("want 2 jobs after draining ended, ran %d", n)
	}
}
