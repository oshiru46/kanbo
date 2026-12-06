package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// A task can be made from several messages about the same matter (task_sources is many-to-many by design).
// The secretary attaches a new message to an existing task at triage; a human can undo that (SplitSource)
// or join two tasks the secretary kept apart (MergeTasks).

// taskSources returns the messages a task was made from, oldest first.
func taskSources(ctx context.Context, q querier, taskID string) ([]Event, error) {
	rows, err := q.QueryContext(ctx, `SELECT e.id,e.channel,e.sender,e.body,e.state,e.reason,e.task_id,e.received_at,e.agent,e.repo_id
		FROM events e JOIN task_sources ts ON ts.event_id=e.id WHERE ts.task_id=? ORDER BY e.received_at, e.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, fillImages(ctx, q, out)
}

// sourcesChanged makes the secretary redo a task whose set of source messages changed.
// A queued task needs nothing. A running one is caught when its result is saved (see SaveWorkResult).
// A task waiting for the human goes back to the queue, keeping its result as the previous result.
func sourcesChanged(ctx context.Context, tx *sql.Tx, t Task, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, t.ID); err != nil {
		return err
	}
	switch t.State {
	case TaskWaitingHuman, TaskAwaitingApproval, TaskTodo, TaskFailed:
		if _, err := transition(ctx, tx, t.ID, TaskTriaged); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET question='', question_options='' WHERE id=?`, t.ID); err != nil {
			return err
		}
		return enqueue(ctx, tx, JobWork, t.ID, now)
	}
	return nil
}

// AttachEventToTask records that an untriaged event is about the same matter as an existing task.
// It returns attached=false when the event was already triaged. A finished task returns ErrBadState:
// the caller should make a new task instead.
func (s *Store) AttachEventToTask(ctx context.Context, eventID, taskID, reason string) (attached bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		ev, err := getEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if ev.State != EventReceived {
			return nil
		}
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.State == TaskDone {
			return fmt.Errorf("%w: task is already done", ErrBadState)
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_sources(task_id,event_id) VALUES(?,?)`, t.ID, ev.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE events SET state=?, reason=?, task_id=? WHERE id=?`, EventTask, reason, t.ID, ev.ID); err != nil {
			return err
		}
		if err := sourcesChanged(ctx, tx, t, now); err != nil {
			return err
		}
		attached = true
		return logActivity(ctx, tx, "task_source_added", t.ID, "既存のタスクに追加："+t.Title, now)
	})
	return attached, err
}

// SplitSource is the human undoing a merge: one source message leaves the task and becomes a task of its own.
// A task must keep at least one source.
func (s *Store) SplitSource(ctx context.Context, taskID, eventID string) (created Task, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		sources, err := taskSources(ctx, tx, taskID)
		if err != nil {
			return err
		}
		var ev *Event
		for i := range sources {
			if sources[i].ID == eventID {
				ev = &sources[i]
			}
		}
		if ev == nil {
			return ErrNotFound
		}
		if len(sources) < 2 {
			return fmt.Errorf("%w: a task needs at least one source message", ErrBadState)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_sources WHERE task_id=? AND event_id=?`, taskID, eventID); err != nil {
			return err
		}
		created, err = createTask(ctx, tx, *ev, TitleFrom(ev.Body), true, "人間が別のタスクに分けた（秘書の判定："+ev.Reason+"）", "人間の指示で分離")
		if err != nil {
			return err
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `INSERT INTO traces(kind,event_id,task_id,output,at) VALUES('human_override',?,?,?,?)`,
			ev.ID, created.ID, "秘書がタスク「"+t.Title+"」に追加した受信を、人間が別のタスクに分けた。元の理由："+ev.Reason, now); err != nil {
			return err
		}
		if t.State == TaskDone {
			return nil
		}
		return sourcesChanged(ctx, tx, t, now)
	})
	return created, err
}

// MergeTasks is the human joining two unfinished tasks about the same matter: everything from `from`
// (sources, conversation, decision traces) moves to `into`, `from` disappears, and `into` is worked on again.
func (s *Store) MergeTasks(ctx context.Context, fromID, intoID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if fromID == intoID {
			return fmt.Errorf("%w: cannot merge a task into itself", ErrBadState)
		}
		from, err := getTask(ctx, tx, fromID)
		if err != nil {
			return err
		}
		into, err := getTask(ctx, tx, intoID)
		if err != nil {
			return err
		}
		if from.State == TaskDone || into.State == TaskDone {
			return fmt.Errorf("%w: a finished task cannot be merged", ErrBadState)
		}
		now := nowMS()
		for _, q := range []string{
			`INSERT OR IGNORE INTO task_sources(task_id,event_id) SELECT ?1, event_id FROM task_sources WHERE task_id=?2`,
			`DELETE FROM task_sources WHERE task_id=?2`,
			`UPDATE events SET task_id=?1 WHERE task_id=?2`,
			`UPDATE task_messages SET task_id=?1 WHERE task_id=?2`,
			`UPDATE traces SET task_id=?1 WHERE task_id=?2`,
			`DELETE FROM steps WHERE task_id=?2`,
			`DELETE FROM tasks WHERE id=?2`,
		} {
			if _, err := tx.ExecContext(ctx, q, intoID, fromID); err != nil {
				return err
			}
		}
		if err := dropDoc(ctx, tx, "task", fromID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO traces(kind,task_id,output,at) VALUES('human_override',?,?,?)`,
			intoID, "人間がタスク「"+from.Title+"」をこのタスクに統合した。", now); err != nil {
			return err
		}
		if err := sourcesChanged(ctx, tx, into, now); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_merged", intoID, "人間の指示で統合："+from.Title+" → "+into.Title, now)
	})
}

// IsGone reports whether err means the task or event no longer exists or can no longer take the operation,
// which is how a job finds out that a human changed things while it was running.
func IsGone(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrBadState)
}
