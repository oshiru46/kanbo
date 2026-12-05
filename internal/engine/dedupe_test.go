package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type triageIn struct {
	Text      string `json:"text"`
	OpenTasks []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	} `json:"open_tasks"`
}

func parseTriageIn(t *testing.T, req llm.Request) triageIn {
	t.Helper()
	var in triageIn
	if err := json.Unmarshal([]byte(req.Input), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

// joinFirst is a triage reply that attaches the message to the first task it was offered.
func joinFirst(t *testing.T) func(llm.Request) any {
	return func(req llm.Request) any {
		in := parseTriageIn(t, req)
		if len(in.OpenTasks) == 0 {
			t.Error("triage was offered no open task")
			return errors.New("no candidates")
		}
		return m{"decision": "existing_task", "task_id": in.OpenTasks[0].ID, "needs_reply": true, "title": "", "reason": "同じ依頼の追加情報"}
	}
}

func (h *harness) tasks() []store.Task {
	h.t.Helper()
	ts, err := h.st.ListTasks(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	return ts
}

func (h *harness) detail(id string) store.TaskDetail {
	h.t.Helper()
	d, err := h.st.GetTaskDetail(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func TestFollowUpJoinsExistingTask(t *testing.T) {
	h := newHarness(t,
		triageTask("認証設計のレビュー"), workOut("金曜までに確認", "金曜までに確認します。", ""),
		nil, workOut("期限は木曜に変更", "木曜までに確認します。", ""))
	h.llm.replies[2] = joinFirst(t)
	first := h.add("認証設計のレビューを金曜までにお願いします")
	h.drain()
	task := h.onlyTask()
	if task.State != store.TaskAwaitingApproval {
		t.Fatalf("state %q", task.State)
	}

	second := h.add("認証設計のレビュー、すみませんが木曜までにお願いできますか")
	if n := h.drain(); n != 2 {
		t.Fatalf("want triage + redone work, ran %d", n)
	}
	// Triage saw the open task with its original message.
	in := parseTriageIn(t, h.llm.calls[2])
	if len(in.OpenTasks) != 1 || in.OpenTasks[0].ID != task.ID || in.OpenTasks[0].Messages[0].Text != first.Body {
		t.Fatalf("open_tasks: %+v", in.OpenTasks)
	}
	// Still one task; it now has both messages and was worked on again with the previous result.
	d := h.detail(h.onlyTask().ID)
	if len(d.Sources) != 2 || d.Sources[1].ID != second.ID || d.Task.State != store.TaskAwaitingApproval || d.Task.Draft != "木曜までに確認します。" {
		t.Fatalf("task after follow-up: %+v", d)
	}
	var work struct {
		Sources          []any  `json:"sources"`
		PreviousResearch string `json:"previous_research"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[3].Input), &work); err != nil {
		t.Fatal(err)
	}
	if len(work.Sources) != 2 || work.PreviousResearch != "金曜までに確認" {
		t.Fatalf("redone work input: %+v", work)
	}
	ev, _ := h.st.GetEvent(context.Background(), second.ID)
	if ev.State != store.EventTask || ev.TaskID != task.ID {
		t.Fatalf("follow-up event: %+v", ev)
	}
}

// The model can only pick a task it was offered, and only an unfinished one. Otherwise the message
// becomes a task of its own instead of being dropped or attached somewhere arbitrary.
func TestInvalidExistingTaskBecomesNewTask(t *testing.T) {
	bogus := m{"decision": "existing_task", "task_id": "task_does_not_exist", "needs_reply": false, "title": "", "reason": "同じ用件"}
	h := newHarness(t, triageTask("一件目"), workOut("ok", "承知しました。", ""), bogus, workOut("ok", "", ""), nil, workOut("ok", "", ""))
	ctx := context.Background()
	h.add("会議室の予約をお願いします")
	h.drain()
	first := h.onlyTask()

	h.add("会議室の予約、もう一件お願いします")
	h.drain()
	if ts := h.tasks(); len(ts) != 2 {
		t.Fatalf("want 2 tasks, got %d", len(ts))
	}

	// The first task is approved while triage of a third message is choosing it.
	h.llm.replies[0] = func(req llm.Request) any {
		if err := h.st.ApproveTask(ctx, first.ID, ""); err != nil {
			t.Error(err)
		}
		return m{"decision": "existing_task", "task_id": first.ID, "needs_reply": false, "title": "", "reason": "同じ用件"}
	}
	third := h.add("会議室の予約、時間を変更してください")
	h.drain()
	ts := h.tasks()
	if len(ts) != 3 {
		t.Fatalf("want 3 tasks, got %d", len(ts))
	}
	if d := h.detail(first.ID); len(d.Sources) != 1 || d.Task.State != store.TaskDone {
		t.Fatalf("finished task was changed: %+v", d.Task)
	}
	if ev, _ := h.st.GetEvent(ctx, third.ID); ev.TaskID == first.ID || ev.State != store.EventTask {
		t.Fatalf("third event: %+v", ev)
	}
}

// A message that joins a task while the secretary is working on it must not be lost:
// the result in flight is stale, so the work runs again with both messages.
func TestMessageJoinsWhileWorking(t *testing.T) {
	h := newHarness(t, triageTask("見積もりの回答"))
	ctx := context.Background()
	h.add("見積もりを送ってください")
	var late store.Event
	h.llm.replies = append(h.llm.replies, func(llm.Request) any {
		late = h.add("見積もりは税込みでお願いします")
		if ok, err := h.st.AttachEventToTask(ctx, late.ID, h.onlyTask().ID, "同じ依頼"); err != nil || !ok {
			t.Errorf("attach: %v %v", ok, err)
		}
		return workOut("税抜きで作成", "税抜きの見積もりです。", "")
	}, workOut("税込みで作成", "税込みの見積もりです。", ""))

	h.drain()
	d := h.detail(h.onlyTask().ID)
	if d.Task.State != store.TaskAwaitingApproval || d.Task.Draft != "税込みの見積もりです。" || len(d.Sources) != 2 {
		t.Fatalf("task: %+v sources=%d", d.Task, len(d.Sources))
	}
	// triage, stale work, redone work. The late event's own triage job finds it already handled.
	if len(h.llm.calls) != 3 {
		t.Fatalf("model calls: %d, want 3", len(h.llm.calls))
	}
}

func TestHumanMergesAndSplits(t *testing.T) {
	h := newHarness(t, triageTask("出張の日程"), workOut("a", "日程の案です。", ""), triageTask("出張のホテル"), workOut("b", "", "どのホテルですか"),
		workOut("統合後", "統合後の案です。", ""), workOut("分離した方", "", ""), workOut("分離後の元", "", ""))
	ctx := context.Background()
	evA := h.add("出張の日程を決めてください")
	h.drain()
	a := h.onlyTask()
	evB, _, err := h.st.AddEvent(ctx, "", "メール", "総務", "宿泊先を選んでください", "")
	if err != nil {
		t.Fatal(err)
	}
	h.drain()
	if len(h.tasks()) != 2 {
		t.Fatalf("setup: want 2 tasks")
	}
	evBNow, _ := h.st.GetEvent(ctx, evB.ID)
	b := evBNow.TaskID

	for _, bad := range [][2]string{{a.ID, a.ID}, {a.ID, "task_nope"}} {
		if err := h.st.MergeTasks(ctx, bad[0], bad[1]); !store.IsGone(err) {
			t.Errorf("merge %v: %v, want a state or not-found error", bad, err)
		}
	}
	// Merge b (waiting for an answer) into a (waiting for approval): a is worked on again with both messages.
	if err := h.st.MergeTasks(ctx, b, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.onlyTask(); got.ID != a.ID || got.State != store.TaskTriaged {
		t.Fatalf("after merge: %+v", got)
	}
	h.drain()
	d := h.detail(a.ID)
	if len(d.Sources) != 2 || d.Task.Research != "統合後" || d.Task.State != store.TaskAwaitingApproval {
		t.Fatalf("merged task: %+v sources=%d", d.Task, len(d.Sources))
	}
	// b's conversation and decision traces moved with it, plus a record of the human's decision.
	if len(d.Messages) != 1 || d.Messages[0].Text != "どのホテルですか" {
		t.Fatalf("messages: %+v", d.Messages)
	}
	overrides := 0
	for _, tr := range d.Traces {
		if tr.Kind == "human_override" {
			overrides++
		}
	}
	if overrides != 1 || len(d.Traces) != 6 { // 2 triage + 3 work + 1 override
		t.Fatalf("traces: %d (overrides %d)", len(d.Traces), overrides)
	}

	// Split it back: the message leaves a and becomes its own task; both are worked on again.
	if _, err := h.st.SplitSource(ctx, a.ID, "ev_nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("split unknown event: %v", err)
	}
	created, err := h.st.SplitSource(ctx, a.ID, evB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.SplitSource(ctx, a.ID, evA.ID); !errors.Is(err, store.ErrBadState) {
		t.Errorf("splitting the last source: %v, want ErrBadState", err)
	}
	if n := h.drain(); n != 2 {
		t.Fatalf("after split ran %d jobs, want 2", n)
	}
	if d := h.detail(a.ID); len(d.Sources) != 1 || d.Sources[0].ID != evA.ID || d.Task.Research != "分離後の元" {
		t.Fatalf("original after split: %+v", d.Task)
	}
	if d := h.detail(created.ID); len(d.Sources) != 1 || d.Sources[0].ID != evB.ID || d.Task.Research != "分離した方" {
		t.Fatalf("split-off task: %+v", d.Task)
	}
	if ev, _ := h.st.GetEvent(ctx, evB.ID); ev.TaskID != created.ID {
		t.Fatalf("event points at %q", ev.TaskID)
	}
}

// A task merged away while its work job is still queued or running must not fail the job.
func TestMergeWhileWorkIsQueued(t *testing.T) {
	h := newHarness(t, triageTask("一つ目"), workOut("a", "資料の案です。", ""), triageTask("二つ目"))
	ctx := context.Background()
	h.add("資料を作ってください")
	h.drain()
	a := h.onlyTask()
	evB, _, err := h.st.AddEvent(ctx, "", "メール", "部長", "発表用のスライドをお願い", "")
	if err != nil {
		t.Fatal(err)
	}
	// While b is being worked on, the human merges it into a.
	h.llm.replies = append(h.llm.replies, func(llm.Request) any {
		ev, _ := h.st.GetEvent(ctx, evB.ID)
		if err := h.st.MergeTasks(ctx, ev.TaskID, a.ID); err != nil {
			t.Error(err)
		}
		return workOut("捨てられる結果", "", "")
	}, workOut("統合後", "", ""))
	h.drain()
	d := h.detail(h.onlyTask().ID)
	if d.Task.ID != a.ID || d.Task.Research != "統合後" || len(d.Sources) != 2 || d.Task.State != store.TaskDone {
		t.Fatalf("task: %+v sources=%d", d.Task, len(d.Sources))
	}
}
