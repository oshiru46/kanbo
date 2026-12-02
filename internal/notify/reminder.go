package notify

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"kanbo/internal/store"
)

// How many days ahead of its date a task is announced.
const soonDays = 3

// Notifications are only sent between these local hours; one that falls outside waits for the morning.
const (
	quietUntil = 8
	quietFrom  = 22
)

// Reminder watches the tasks and notifies the user when the secretary asks a question and when a task's date
// comes close: three days ahead, on the day, and once it is overdue. A task with an unanswered question is
// announced as such. Each of these is sent once; the store remembers which, so a restart does not repeat them
// and a reminder that came due while Kanbo was not running is sent when it starts.
type Reminder struct {
	Store    *store.Store
	Notifier Notifier
	// BaseURL is where the UI is served, e.g. http://127.0.0.1:8787. A notification opens the task there.
	BaseURL string
	Now     func() time.Time

	once sync.Once
	wake chan struct{}
}

// Run checks once a minute until ctx is cancelled.
func (r *Reminder) Run(ctx context.Context) {
	r.once.Do(func() { r.wake = make(chan struct{}, 1) })
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if _, err := r.Check(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("reminder", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.wake:
		}
	}
}

type note struct{ key, title, body, taskID string }

// Check sends the notifications that are due and reports how many were sent.
func (r *Reminder) Check(ctx context.Context) (int, error) {
	if on, err := r.Store.GetSetting(ctx, store.SettingNotifications); err != nil || on == "off" {
		return 0, err
	}
	now := r.Now()
	if h := now.Hour(); h < quietUntil || h >= quietFrom {
		return 0, nil
	}
	tasks, err := r.Store.ListTasks(ctx)
	if err != nil {
		return 0, err
	}
	// A step waiting for a go-ahead holds its task up, so it is announced like a question.
	waiting, err := r.Store.ListWaitingSteps(ctx)
	if err != nil {
		return 0, err
	}
	runs := map[string][]note{}
	for _, w := range waiting {
		n := note{"run:" + w.ID, "Kanbo：実行の承認待ち", w.Title + "（" + w.EnvName + "）", w.TaskID}
		if len(w.Operations) > 0 {
			// A step can stop for commands more than once: each batch is announced.
			n.key, n.title, n.body = fmt.Sprintf("ops:%d", w.Operations[0].ID), "Kanbo：操作の承認待ち", w.Operations[0].Command
		}
		runs[w.TaskID] = append(runs[w.TaskID], n)
	}
	sent := 0
	for _, t := range tasks {
		for _, n := range append(runs[t.ID], notesFor(t, now)...) {
			claimed, err := r.Store.ClaimNotification(ctx, n.key, n.taskID, n.title+"："+n.body)
			if err != nil {
				return sent, err
			}
			if !claimed {
				continue
			}
			if err := r.Notifier.Notify(ctx, n.title, n.body, r.BaseURL+"/#"+n.taskID); err != nil {
				// Not delivered: forget it, so the next check tries again.
				if rerr := r.Store.ReleaseNotification(context.WithoutCancel(ctx), n.key); rerr != nil {
					slog.Warn("reminder", "err", rerr)
				}
				return sent, err
			}
			sent++
		}
	}
	return sent, nil
}

// notesFor lists what the user should have been told about a task by now. Keys identify each notification:
// a changed date or a new question makes a new key, and so a new notification.
func notesFor(t store.Task, now time.Time) []note {
	if t.State == store.TaskDone {
		return nil
	}
	var notes []note
	asking := t.State == store.TaskWaitingHuman && t.Question != ""
	if asking {
		notes = append(notes, note{fmt.Sprintf("ask:%s:%d", t.ID, t.UpdatedAt), "Kanbo：秘書から質問", t.Question + "（" + t.Title + "）", t.ID})
	}
	due, err := time.ParseInLocation(time.DateOnly, t.Due, now.Location())
	if t.Due == "" || err != nil {
		return notes
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	days := int(due.Sub(today).Hours()/24 + 0.5)
	if due.Before(today) {
		days = -int(today.Sub(due).Hours()/24 + 0.5)
	}
	var step, when string
	switch {
	case days < 0:
		step, when = "over", fmt.Sprintf("%d日超過", -days)
	case days == 0:
		step, when = "today", "今日"
	case days <= soonDays:
		step, when = "soon", fmt.Sprintf("あと%d日", days)
	default:
		return notes
	}
	date := strings.TrimLeft(due.Format("1/2"), "0")
	if asking {
		return append(notes, note{fmt.Sprintf("due:%s:%s:%s:ask", t.ID, t.Due, step), "Kanbo：未回答の質問があります",
			fmt.Sprintf("%s（期限 %s · %s）", t.Question, date, when), t.ID})
	}
	return append(notes, note{fmt.Sprintf("due:%s:%s:%s", t.ID, t.Due, step), "Kanbo：期限が近いタスク",
		fmt.Sprintf("%s（期限 %s · %s）", t.Title, date, when), t.ID})
}

// Wake makes Run check now instead of at the next tick. Safe to call from any goroutine, before or during Run.
func (r *Reminder) Wake() {
	r.once.Do(func() { r.wake = make(chan struct{}, 1) })
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
