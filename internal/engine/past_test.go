package engine

import (
	"context"
	"encoding/json"
	"testing"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

type pastIn struct {
	PastTasks []struct {
		Title         string `json:"title"`
		FinishedOn    string `json:"finished_on"`
		Research      string `json:"research"`
		ApprovedReply string `json:"approved_reply"`
		Messages      []struct {
			Text string `json:"text"`
		} `json:"messages"`
	} `json:"past_tasks"`
}

func parsePast(t *testing.T, req llm.Request) pastIn {
	t.Helper()
	var in pastIn
	if err := json.Unmarshal([]byte(req.Input), &in); err != nil {
		t.Fatal(err)
	}
	if in.PastTasks == nil {
		t.Fatal("past_tasks must be an array, even when empty")
	}
	return in
}

// The secretary is shown finished tasks on the same subject, with the reply the human approved,
// and never an unfinished one: unapproved output must not feed the next answer.
func TestWorkIsShownApprovedPastTasks(t *testing.T) {
	h := newHarness(t,
		triageTask("VPNの申請方法を回答"), workOut("申請はポータルから", "秘書の下書き", ""),
		triageTask("VPN申請の案内"), workOut("前回と同じ", "前回と同じ返信", ""),
		triageTask("VPN申請の期限"), workOut("ok", "", ""))
	ctx := context.Background()
	first := h.add("VPNの申請方法を教えてください")
	h.drain()
	if got := parsePast(t, h.llm.calls[1]); len(got.PastTasks) != 0 {
		t.Fatalf("first task has no past: %+v", got.PastTasks)
	}
	// The human edits the draft before approving; the edited text is what gets reused.
	if err := h.st.ApproveTask(ctx, h.onlyTask().ID, "人間が直して承認した返信", false); err != nil {
		t.Fatal(err)
	}

	h.add("新しく入った人向けに、VPNの申請方法を案内してもらえますか")
	h.drain()
	got := parsePast(t, h.llm.calls[3])
	if len(got.PastTasks) != 1 {
		t.Fatalf("want the finished task as reference, got %+v", got.PastTasks)
	}
	p := got.PastTasks[0]
	if p.Title != "VPNの申請方法を回答" || p.ApprovedReply != "人間が直して承認した返信" || p.Research != "申請はポータルから" ||
		len(p.Messages) != 1 || p.Messages[0].Text != first.Body || len(p.FinishedOn) != len("2006-01-02") {
		t.Fatalf("past task: %+v", p)
	}

	// The second task is still waiting for approval, so a third one is shown only the first.
	h.add("VPNの申請はいつまでに出せばよいですか")
	h.drain()
	if got := parsePast(t, h.llm.calls[5]); len(got.PastTasks) != 1 || got.PastTasks[0].Title != "VPNの申請方法を回答" {
		t.Fatalf("unapproved task offered as reference: %+v", got.PastTasks)
	}
}

func TestWorkRetitlesTask(t *testing.T) {
	retitled := workOut("期限は木曜に変更", "", "")
	retitled["title"] = "設計書のレビュー（木曜午前まで）"
	h := newHarness(t, triageTask("設計書のレビュー（金曜まで）"), workOut("金曜まで", "", ""), nil, retitled)
	h.llm.replies[2] = joinFirst(t)
	ctx := context.Background()
	h.add("設計書のレビューを金曜までにお願いします")
	h.drain()
	// A result without a title keeps the one triage gave.
	if got := h.onlyTask().Title; got != "設計書のレビュー（金曜まで）" {
		t.Fatalf("title changed to %q", got)
	}
	h.add("設計書のレビュー、木曜の午前までにお願いできますか")
	h.drain()
	if got := h.onlyTask().Title; got != "設計書のレビュー（木曜午前まで）" {
		t.Fatalf("title after follow-up: %q", got)
	}
	// The work was told the current title, and search finds the task by the new one.
	var in struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[3].Input), &in); err != nil || in.Title != "設計書のレビュー（金曜まで）" {
		t.Fatalf("work input title %q: %v", in.Title, err)
	}
	if hits, err := h.st.Search(ctx, "木曜午前", 10); err != nil || len(hits) != 1 || hits[0].State != store.TaskAwaitingApproval {
		t.Fatalf("search by new title: %+v %v", hits, err)
	}
}

// The short answer is stored separately from the research behind it, and is searchable.
func TestSummaryIsStored(t *testing.T) {
	out := workOut("根拠と場合分けの長い説明", "", "")
	out["summary"] = "  寄付の締め切りは12月31日です。  "
	h := newHarness(t, triageTask("ふるさと納税の対応"), out)
	h.add("ふるさと納税の対応をお願いします")
	h.drain()
	task := h.onlyTask()
	if task.Summary != "寄付の締め切りは12月31日です。" || task.Research != "根拠と場合分けの長い説明" {
		t.Fatalf("task: %+v", task)
	}
	if hits, err := h.st.Search(context.Background(), "締め切りは12月31日", 10); err != nil || len(hits) != 1 {
		t.Fatalf("search by summary: %+v %v", hits, err)
	}
}
