package notify

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kanbo/internal/store"
)

type fakeNotifier struct {
	sent []string
	err  error
}

func (f *fakeNotifier) Notify(_ context.Context, title, body, url string) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, title+"|"+body+"|"+url)
	return nil
}

func TestReminder(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local)
	fake := &fakeNotifier{}
	r := &Reminder{Store: st, Notifier: fake, BaseURL: "http://127.0.0.1:8787", Now: func() time.Time { return now }}
	check := func(want int) {
		t.Helper()
		fake.sent = nil
		n, err := r.Check(ctx)
		if err != nil || n != want || len(fake.sent) != want {
			t.Fatalf("check: sent %d (%v), want %d: %v", n, err, want, fake.sent)
		}
	}
	ev, _, err := st.AddEvent(ctx, "", "手動", "自分", "ふるさと納税を覚えておいて", "")
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "ふるさと納税の対応", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	save := func(res store.WorkResult) {
		t.Helper()
		if err := st.StartTask(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.SaveWorkResult(ctx, task.ID, res, []string{ev.ID}); err != nil {
			t.Fatal(err)
		}
	}
	check(0) // no date, no question: nothing to say

	// A question is announced at once, and only once.
	save(store.WorkResult{Question: "寄付はもう済んでいますか。", Due: "2026-12-24", DueReason: "締め切りの1週間前"})
	check(1)
	if got := fake.sent[0]; got != "Kanbo：秘書から質問|寄付はもう済んでいますか。（ふるさと納税の対応）|http://127.0.0.1:8787/#"+task.ID {
		t.Fatalf("question notification: %s", got)
	}
	check(0)

	// Three days ahead it is announced again, as an unanswered question; then on the day; then once overdue.
	now = time.Date(2026, 12, 21, 9, 0, 0, 0, time.Local)
	check(1)
	if !strings.HasPrefix(fake.sent[0], "Kanbo：未回答の質問があります|寄付はもう済んでいますか。（期限 12/24 · あと3日）") {
		t.Fatalf("soon notification: %s", fake.sent[0])
	}
	now = now.AddDate(0, 0, 1)
	check(0) // still "soon": not repeated every day
	now = time.Date(2026, 12, 24, 3, 0, 0, 0, time.Local)
	check(0) // the middle of the night: wait
	now = time.Date(2026, 12, 24, 8, 0, 0, 0, time.Local)
	check(1)
	if !strings.Contains(fake.sent[0], "· 今日）") {
		t.Fatalf("today notification: %s", fake.sent[0])
	}

	// Answered: the task is no longer a question, and a new date starts over.
	if err := st.ReplyToTask(ctx, task.ID, "済んでいる", nil); err != nil {
		t.Fatal(err)
	}
	save(store.WorkResult{Summary: "申請書を出しましょう。", Due: "2026-12-26", UserAction: true})
	check(1)
	if !strings.HasPrefix(fake.sent[0], "Kanbo：期限が近いタスク|ふるさと納税の対応（期限 12/26 · あと2日）") {
		t.Fatalf("after answer: %s", fake.sent[0])
	}
	now = time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local)
	check(1)
	if !strings.Contains(fake.sent[0], "· 2日超過）") {
		t.Fatalf("overdue notification: %s", fake.sent[0])
	}
	now = now.AddDate(0, 0, 3)
	check(0) // overdue is said once

	// A notification that could not be delivered is tried again; one that was is not.
	if err := st.SetDue(ctx, task.ID, "2026-12-31"); err != nil {
		t.Fatal(err)
	}
	fake.err = errors.New("no desktop")
	if n, err := r.Check(ctx); err == nil || n != 0 {
		t.Fatalf("failed delivery: %d %v", n, err)
	}
	fake.err = nil
	check(1)

	// Turned off in the settings: nothing is sent, and nothing is used up.
	if err := st.SetDue(ctx, task.ID, "2027-01-01"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, store.SettingNotifications, "off"); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err := st.SetSetting(ctx, store.SettingNotifications, "on"); err != nil {
		t.Fatal(err)
	}
	check(1)

	// A finished task is silent.
	if err := st.CompleteTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDue(ctx, task.ID, "2027-01-02"); err != nil {
		t.Fatal(err)
	}
	check(0)
}

// A step waiting for a go-ahead is announced once, like a question.
func TestReminderForWaitingRun(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	fake := &fakeNotifier{}
	r := &Reminder{Store: st, Notifier: fake, BaseURL: "http://127.0.0.1:8787",
		Now: func() time.Time { return time.Date(2026, 12, 20, 9, 0, 0, 0, time.Local) }}
	env, err := st.SaveEnvironment(ctx, store.Environment{Name: "このPC", Kind: store.EnvLocal, MaxParallel: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := st.AddEvent(ctx, "", "手動", "自分", "メモを足して", "")
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := st.CreateTaskFromEvent(ctx, ev.ID, "メモを足す", false, "依頼")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.StartTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	root, err := st.BeginRound(ctx, task.ID, []string{ev.ID})
	if err != nil {
		t.Fatal(err)
	}
	part := store.PlanPart{Key: "run", Title: "NOTES.md を足す", Category: store.CategoryCoding, Route: store.Route{EnvID: env.ID}}
	if err := st.CreatePlan(ctx, root.ID, store.CategoryCoding, []store.PlanPart{part}); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Check(ctx); err != nil || n != 0 {
		t.Fatalf("nothing waits yet: %d %v", n, err)
	}
	// The engine claims the step's job and parks the step.
	for {
		j, err := st.ClaimJob(ctx, time.Now().Add(time.Second), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if j == nil {
			t.Fatal("the step's job was not found")
		}
		if j.Kind == store.JobStep {
			if err := st.HoldStep(ctx, j.Ref); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if n, err := r.Check(ctx); err != nil || n != 1 || !strings.Contains(fake.sent[0], "実行の承認待ち|NOTES.md を足す（このPC）|http://127.0.0.1:8787/#"+task.ID) {
		t.Fatalf("waiting run: %d %v %v", n, err, fake.sent)
	}
	if n, err := r.Check(ctx); err != nil || n != 0 {
		t.Fatalf("announced once only: %d %v", n, err)
	}
}
