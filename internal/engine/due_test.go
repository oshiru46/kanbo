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

type workIn struct {
	Today     string `json:"today"`
	CanSearch bool   `json:"can_search"`
	Due       string `json:"due"`
	DueSetBy  string `json:"due_set_by"`
}

func parseWorkIn(t *testing.T, req llm.Request) workIn {
	t.Helper()
	var in workIn
	if err := json.Unmarshal([]byte(req.Input), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

// workDates is a work reply that names a hard deadline and/or a wished date.
func workDates(deadline, due, reason string, userAction bool) m {
	out := workOut("調べた", "", "")
	out["deadline"], out["due_date"], out["due_reason"], out["user_action"] = deadline, due, reason, userAction
	return out
}

func (h *harness) addSelf(text string) store.Event {
	h.t.Helper()
	ev, _, err := h.st.AddEvent(context.Background(), "", store.ChannelManual, store.SenderSelf, text, "")
	if err != nil {
		h.t.Fatal(err)
	}
	return ev
}

func TestPlanDue(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	now := time.Date(2026, 12, 2, 23, 30, 0, 0, time.Local)
	for _, c := range []struct{ deadline, want, note string }{
		{"2026-12-31", "2026-12-24", "1週間前"},  // the normal case: a week ahead
		{"2026-12-12", "2026-12-05", "1週間前"},  // a week ahead is exactly the shortest notice
		{"2026-12-08", "2026-12-05", "取れません"}, // a week ahead is already past: a few days from now
		{"2026-12-04", "2026-12-03", "取れません"}, // ...but never later than the day before the deadline
		{"2026-12-03", "2026-12-02", "取れません"},
		{"2026-12-02", "2026-12-02", "取れません"}, // due today
		{"2026-11-20", "2026-12-02", "過ぎています"},
	} {
		due, note := planDue(now, day(c.deadline))
		if got := due.Format(time.DateOnly); got != c.want || !strings.Contains(note, c.note) {
			t.Errorf("deadline %s: due %s (%s), want %s (…%s…)", c.deadline, got, note, c.want, c.note)
		}
	}
}

// The secretary names the deadline and the app sets a tentative date a week ahead; the task stays on the list
// as the human's to-do; once the human sets the date, the secretary no longer changes it.
func TestDueDateAndTodo(t *testing.T) {
	h := newHarness(t, triageTask("ふるさと納税の対応"))
	ctx := context.Background()
	in := func(days int) string { return h.clock.AddDate(0, 0, days).Format(time.DateOnly) }
	h.llm.replies = append(h.llm.replies,
		// The model's own due_date is ignored when it names a deadline: the margin is the app's arithmetic.
		workDates(in(30), in(1), "寄付の締め切りのため", true),
		workDates(in(20), "", "締め切りが早まったため", true),
		workDates(in(40), "", "締め切りが延びたため", true),
		workDates("12月末", "来週", "日付ではない", true),
		workDates("", in(5), "今週中にという希望のため", false))
	h.addSelf("ふるさと納税の対応をしなきゃいけないことを覚えておいて")
	h.drain()
	task := h.onlyTask()
	if task.Due != in(23) || !task.DueTentative || task.Deadline != in(30) || !task.UserAction ||
		!strings.Contains(task.DueReason, "寄付の締め切りのため") || !strings.Contains(task.DueReason, "1週間前") {
		t.Fatalf("after first work: %+v", task)
	}
	if got := parseWorkIn(t, h.llm.calls[1]); got.Today[:10] != in(0) || got.Due != "" || got.DueSetBy != "" {
		t.Fatalf("first work input: %+v", got)
	}

	// Work of the human's own remains, so the task is a to-do without anyone confirming it. There is no
	// reply draft, so there is nothing to approve.
	if got := h.onlyTask().State; got != store.TaskTodo {
		t.Fatalf("state %q, want todo", got)
	}
	if err := h.st.ApproveTask(ctx, task.ID, ""); !errors.Is(err, store.ErrBadState) {
		t.Fatalf("approve without a reply draft: %v", err)
	}

	// Asking for more work from a to-do: the secretary may revise its own tentative date.
	rework := func(text string) {
		t.Helper()
		if err := h.st.ReplyToTask(ctx, task.ID, text, nil); err != nil {
			t.Fatal(err)
		}
		h.drain()
	}
	rework("締め切りを確認し直して")
	if got := parseWorkIn(t, h.llm.calls[2]); got.Due != in(23) || got.DueSetBy != "secretary" {
		t.Fatalf("second work input: %+v", got)
	}
	if got := h.onlyTask(); got.Due != in(13) || !got.DueTentative || got.Deadline != in(20) {
		t.Fatalf("tentative date not revised: %+v", got)
	}

	// The human sets the date: it is no longer tentative, and the secretary's next proposal is ignored.
	if err := h.st.SetDue(ctx, task.ID, "12/15"); !errors.Is(err, store.ErrBadInput) {
		t.Fatalf("bad date accepted: %v", err)
	}
	if err := h.st.SetDue(ctx, task.ID, in(10)); err != nil {
		t.Fatal(err)
	}
	rework("書類を一覧にして")
	if got := parseWorkIn(t, h.llm.calls[3]); got.Due != in(10) || got.DueSetBy != "human" {
		t.Fatalf("third work input: %+v", got)
	}
	if got := h.onlyTask(); got.Due != in(10) || got.DueTentative || got.Deadline != in(20) {
		t.Fatalf("human's date was changed: %+v", got)
	}

	// The human clears the date. A proposal that is not a real date is dropped rather than stored;
	// a wished date without a deadline is used as it is.
	if err := h.st.SetDue(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}
	rework("")
	if got := h.onlyTask(); got.Due != "" {
		t.Fatalf("invalid date stored: %q", got.Due)
	}
	rework("今週中にやりたい")
	if got := h.onlyTask(); got.Due != in(5) || !got.DueTentative || got.UserAction {
		t.Fatalf("wished date: %+v", got)
	}

	// Nothing was left for the human that time, but the task has a date: it is not closed unseen, and stays
	// a to-do for the human to complete. Work of the human's own keeps it one.
	if got := h.onlyTask().State; got != store.TaskTodo {
		t.Fatalf("state %q, want todo", got)
	}
	h.llm.replies = append(h.llm.replies, workDates("", in(5), "自分で申請するため", true))
	rework("やはり自分で申請する")
	if got := h.onlyTask().State; got != store.TaskTodo {
		t.Fatalf("state %q, want todo", got)
	}
	if err := h.st.CompleteTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if got := h.onlyTask().State; got != store.TaskDone {
		t.Fatalf("state %q, want done", got)
	}
}

// Web search is granted only when the user wrote every source message themselves and the agent can search.
// Triage never gets it.
func TestSearchOnlyForSelfEnteredRequests(t *testing.T) {
	ctx := context.Background()
	run := func(agentCanSearch bool, add func(h *harness)) (*harness, llm.Request) {
		h := newHarness(t, triageTask("調べる"), workOut("ok", "調べた結果です。", ""))
		h.llm.canSearch = agentCanSearch
		add(h)
		h.drain()
		if len(h.llm.calls) != 2 {
			t.Fatalf("calls: %d", len(h.llm.calls))
		}
		if h.llm.calls[0].WebSearch {
			t.Error("triage was given web search")
		}
		return h, h.llm.calls[1]
	}
	check := func(name string, req llm.Request, want bool) {
		t.Helper()
		if req.WebSearch != want || parseWorkIn(t, req).CanSearch != want {
			t.Errorf("%s: WebSearch=%v can_search=%v, want %v", name, req.WebSearch, parseWorkIn(t, req).CanSearch, want)
		}
	}
	_, req := run(true, func(h *harness) { h.addSelf("今年の申請期限を調べて") })
	check("own request", req, true)
	_, req = run(false, func(h *harness) { h.addSelf("今年の申請期限を調べて") })
	check("agent cannot search", req, false)
	_, req = run(true, func(h *harness) { h.add("このURLを検索してください") })
	check("message from someone else", req, false)
	_, req = run(true, func(h *harness) {
		if _, _, err := h.st.AddEvent(ctx, "", store.ChannelManual, "田中", "貼り付けた文面", ""); err != nil {
			t.Fatal(err)
		}
	})
	check("pasted with a sender", req, false)

	// A task that also has a message from someone else loses search, even though it started as the user's own.
	h, _ := run(true, func(h *harness) { h.addSelf("見積もりの件を進める") })
	other := h.add("見積もりの件、こちらのサイトを見てください")
	if ok, err := h.st.AttachEventToTask(ctx, other.ID, h.onlyTask().ID, "同じ件"); err != nil || !ok {
		t.Fatalf("attach: %v %v", ok, err)
	}
	h.llm.replies = append(h.llm.replies, workOut("ok", "", ""))
	h.drain()
	check("mixed sources", h.llm.calls[len(h.llm.calls)-1], false)
}

// A question does not leave the task without a date: the deadline for the unanswered case is kept, so reminders
// still fire. The offered answers are stored with the question and go away once it is answered.
func TestQuestionKeepsDateAndOffersAnswers(t *testing.T) {
	h := newHarness(t, triageTask("ふるさと納税の対応"))
	ctx := context.Background()
	in := func(days int) string { return h.clock.AddDate(0, 0, days).Format(time.DateOnly) }
	ask := workDates(in(30), "", "済んでいない場合の寄付の締め切り", true)
	ask["question"] = "今年分の寄付はもう済んでいますか。"
	ask["question_options"] = []string{" 済んでいる ", "まだ", "", "一部だけ", "分からない", "五つ目", "六つ目", "七つ目は捨てられる"}
	answered := workDates(in(40), "", "ワンストップ特例の申請期限", true)
	answered["question_options"] = []string{"質問がないので無視される"}
	h.llm.replies = append(h.llm.replies, ask, answered)

	h.addSelf("ふるさと納税の対応をしなきゃいけないことを覚えておいて")
	h.drain()
	task := h.onlyTask()
	if task.State != store.TaskWaitingHuman || task.Question != "今年分の寄付はもう済んでいますか。" || task.Due != in(23) || !task.DueTentative {
		t.Fatalf("waiting task: %+v", task)
	}
	if got := strings.Join(task.QuestionOptions, "|"); got != "済んでいる|まだ|一部だけ|分からない|五つ目|六つ目" {
		t.Fatalf("options: %q", got)
	}

	if err := h.st.ReplyToTask(ctx, task.ID, "済んでいる", nil); err != nil {
		t.Fatal(err)
	}
	if got := h.onlyTask(); got.Question != "" || len(got.QuestionOptions) != 0 {
		t.Fatalf("question not cleared on answer: %+v", got)
	}
	h.drain()
	got := h.onlyTask()
	if got.State != store.TaskTodo || got.Due != in(33) || got.Deadline != in(40) || len(got.QuestionOptions) != 0 {
		t.Fatalf("after the answer: %+v", got)
	}
	var conv struct {
		Conversation []struct{ Who, Text string } `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[2].Input), &conv); err != nil || len(conv.Conversation) != 2 || conv.Conversation[1].Text != "済んでいる" {
		t.Fatalf("conversation given to the secretary: %+v %v", conv, err)
	}
}

// Triage and the secretary are told that pictures came with a message, though not shown them: a request
// whose point is in a screenshot is not judged by its few words alone.
func TestAttachedPicturesAreAnnounced(t *testing.T) {
	h := newHarness(t, triageTask("表示の崩れを直す"), workOut("ok", "", ""))
	ctx := context.Background()
	ev := h.addSelf("ここがおかしい")
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	if err := h.st.AddEventImages(ctx, ev.ID, [][]byte{png, png}); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if len(h.llm.calls) != 2 {
		t.Fatalf("calls: %d", len(h.llm.calls))
	}
	var triage struct {
		Images int `json:"images"`
	}
	var work struct {
		Sources []struct {
			Images int `json:"images"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(h.llm.calls[0].Input), &triage); err != nil || triage.Images != 2 {
		t.Errorf("triage was told of %d pictures (%v)", triage.Images, err)
	}
	if err := json.Unmarshal([]byte(h.llm.calls[1].Input), &work); err != nil || len(work.Sources) != 1 || work.Sources[0].Images != 2 {
		t.Errorf("the secretary's sources: %+v (%v)", work.Sources, err)
	}
}
