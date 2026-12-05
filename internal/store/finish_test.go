package store

import (
	"context"
	"errors"
	"testing"
)

// Where a task goes when the secretary's work is over: only a reply draft waits for the human's approval.
// Without one the task is done, or a to-do when work of the human's own remains. A finished task is
// reopened by an instruction.
func TestWorkResultEndsWithoutConfirmation(t *testing.T) {
	st, path := openTest(t)
	ctx := context.Background()
	work := func(title string, res WorkResult) Task {
		t.Helper()
		ev, _, err := st.AddEvent(ctx, "", ChannelManual, SenderSelf, title, "")
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, title, false, "依頼")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.StartTask(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveWorkResult(ctx, task.ID, res, []string{ev.ID}); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	done := work("調べて", WorkResult{Research: "調べた"})
	todo := work("書類を出す", WorkResult{Research: "調べた", UserAction: true})
	draft := work("返信して", WorkResult{Research: "調べた", Draft: "承知しました。", UserAction: true})
	asked := work("比べて", WorkResult{Question: "予算は？"})
	for _, c := range []struct {
		task Task
		want string
	}{{done, TaskDone}, {todo, TaskTodo}, {draft, TaskAwaitingApproval}, {asked, TaskWaitingHuman}} {
		if c.task.State != c.want {
			t.Errorf("%s: state %s, want %s", c.task.Title, c.task.State, c.want)
		}
	}

	// A task with a date stays open although nothing is left for the secretary: the human says when it is met.
	if dated := work("金曜までに調べて", WorkResult{Research: "調べた", Due: "2031-01-10"}); dated.State != TaskTodo {
		t.Errorf("a dated task must not be closed unseen: %s", dated.State)
	}

	// Only a reply draft can be approved.
	for _, id := range []string{done.ID, todo.ID, asked.ID} {
		if err := st.ApproveTask(ctx, id, ""); !errors.Is(err, ErrBadState) {
			t.Errorf("approve %s: %v, want ErrBadState", id, err)
		}
	}
	if err := st.ApproveTask(ctx, draft.ID, "承知しました！"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, draft.ID); got.State != TaskDone || got.Draft != "承知しました！" {
		t.Errorf("approved: %+v", got)
	}

	// An instruction reopens a finished task.
	if err := st.ReplyToTask(ctx, done.ID, "もう少し詳しく", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTask(ctx, done.ID); got.State != TaskTriaged {
		t.Errorf("reopened: %s", got.State)
	}

	// Tasks left waiting for the confirmation that no longer exists are moved on when the store is opened.
	// One with a reply draft keeps waiting.
	stuckDone, stuckTodo, keeps := work("古い1", WorkResult{Draft: "x"}), work("古い2", WorkResult{Draft: "x", UserAction: true}), work("古い3", WorkResult{Draft: "x"})
	if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET draft='' WHERE id IN (?,?)`, stuckDone.ID, stuckTodo.ID); err != nil {
		t.Fatal(err)
	}
	// The store as it was before the confirmation went away: the move has not happened yet.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM settings WHERE key='moved_unconfirmed'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	for id, want := range map[string]string{stuckDone.ID: TaskDone, stuckTodo.ID: TaskTodo, keeps.ID: TaskAwaitingApproval} {
		if got, _ := st2.GetTask(ctx, id); got.State != want {
			t.Errorf("after reopening the store, %s: %s, want %s", got.Title, got.State, want)
		}
	}

	// It happens once: a task that gets there later is left for the human.
	if _, err := st2.db.ExecContext(ctx, `UPDATE tasks SET draft='' WHERE id=?`, keeps.ID); err != nil {
		t.Fatal(err)
	}
	st2.Close()
	st3, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	if got, _ := st3.GetTask(ctx, keeps.ID); got.State != TaskAwaitingApproval {
		t.Errorf("moved a second time: %s", got.State)
	}
}
