package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Running a coding step in its environment changes files, so it can be made to wait for the human first.
// A step waiting like that holds no resource and blocks only the steps that depend on it.

// HoldStep parks a running step until the human allows it to run (see DecideStep).
func (s *Store) HoldStep(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, id)
		if err != nil {
			return err
		}
		if st.State != StepRunning {
			return nil
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, started_at=0 WHERE id=?`, StepApproval, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		return logActivity(ctx, tx, "step_waiting", st.TaskID, "実行の承認待ち："+st.Title, now)
	})
}

// DecideStep is the human's answer for a step waiting to run: allowed, it is queued again and will run;
// refused, it fails and the steps depending on it are skipped or go on, as the plan says.
func (s *Store) DecideStep(ctx context.Context, id string, allow bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, id)
		if err != nil {
			return err
		}
		if st.State != StepApproval {
			return fmt.Errorf("%w: the step is not waiting for approval", ErrBadState)
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		// A step that stopped with a question is answered, not allowed or refused.
		if sq, err := pendingQuestion(ctx, tx, id); err != nil {
			return err
		} else if sq != nil {
			return fmt.Errorf("%w: the step waits with a question", ErrBadState)
		}
		// A step that already ran and waits with commands for Kanbo to run: the answer is about those.
		if ops, err := listOps(ctx, tx, id, OpPending); err != nil {
			return err
		} else if len(ops) > 0 {
			return decideOps(ctx, tx, st, allow, now)
		}
		if !allow {
			if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, error=?, finished_at=? WHERE id=?`,
				StepFailed, "実行を見送りました（人間の判断）", now, id); err != nil {
				return err
			}
			if err := logActivity(ctx, tx, "step_refused", st.TaskID, "実行を見送りました："+st.Title, now); err != nil {
				return err
			}
			return advance(ctx, tx, st.TaskID, st.Rev, now)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, approved=1 WHERE id=?`, StepQueued, id); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, "step_allowed", st.TaskID, "実行を許可しました："+st.Title, now); err != nil {
			return err
		}
		return enqueue(ctx, tx, JobStep, id, now)
	})
}

// SaveStepRun records what running a step left behind: the work branch and the changes on it.
func (s *Store) SaveStepRun(ctx context.Context, id, branch, diff string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET branch=?, diff=? WHERE id=?`, branch, diff, id)
	return err
}

// StepLog is one line of what happened while a step ran in its environment.
type StepLog struct {
	At   int64  `json:"at"`
	Text string `json:"text"`
}

func (s *Store) AppendStepLog(ctx context.Context, stepID, text string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO step_logs(step_id,at,text) VALUES(?,?,?)`, stepID, nowMS(), text)
	return err
}

// ListStepLog returns the step's log, oldest first.
func (s *Store) ListStepLog(ctx context.Context, stepID string) ([]StepLog, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at,text FROM step_logs WHERE step_id=? ORDER BY id`, stepID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StepLog{}
	for rows.Next() {
		var l StepLog
		if err := rows.Scan(&l.At, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ExtendStepJob pushes back the lease of the step's running job. A run in an environment takes longer than
// the usual lease, and must not be picked up a second time while it is still going.
func (s *Store) ExtendStepJob(ctx context.Context, stepID string, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET lease_until=? WHERE kind=? AND ref=? AND state='running'`, until.UnixMilli(), JobStep, stepID)
	return err
}

// RunningJobs counts the jobs being worked on right now. A job whose lease has run out is not: whoever
// worked on it is gone (Kanbo was killed, say), and it only waits to be picked up again.
func (s *Store) RunningJobs(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state='running' AND lease_until>?", nowMS()).Scan(&n)
	return n, err
}

// WaitingStep is a step waiting for the human to allow its run, with what is needed to decide.
type WaitingStep struct {
	Step
	TaskTitle string `json:"task_title"`
	EnvName   string `json:"environment_name"`
	// AllowShell and WillPush say what the run may do beyond changing files in the work folder.
	AllowShell bool `json:"allow_shell"`
	WillPush   bool `json:"will_push"`
	// WillMerge: the changes are taken into the user's branch by themselves once the task's steps are done.
	WillMerge bool `json:"will_merge"`
	// Operations are the commands the step asks Kanbo to run; empty when it waits to start its run.
	Operations []StepOp `json:"operations"`
	// Question is what the step stopped to ask the human; nil when it waits for something else.
	Question *StepQuestion `json:"question"`
}

// ListWaitingSteps returns the steps waiting for approval, oldest first.
func (s *Store) ListWaitingSteps(ctx context.Context) ([]WaitingStep, error) {
	out := []WaitingStep{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.id, t.title FROM steps s JOIN tasks t ON t.id=s.task_id AND t.plan_rev=s.rev
			WHERE s.state=? ORDER BY s.created_at, s.seq`, StepApproval)
		if err != nil {
			return err
		}
		var ids, titles []string
		for rows.Next() {
			var id, title string
			if err := rows.Scan(&id, &title); err != nil {
				rows.Close()
				return err
			}
			ids, titles = append(ids, id), append(titles, title)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		envs, err := listEnvironments(ctx, tx)
		if err != nil {
			return err
		}
		for i, id := range ids {
			st, err := getStep(ctx, tx, id)
			if err != nil {
				return err
			}
			w := WaitingStep{Step: st, TaskTitle: titles[i]}
			if w.Operations, err = listOps(ctx, tx, id, OpPending); err != nil {
				return err
			}
			if w.Question, err = pendingQuestion(ctx, tx, id); err != nil {
				return err
			}
			for _, e := range envs {
				if e.ID == st.EnvID {
					w.EnvName, w.AllowShell, w.WillMerge = e.Name, e.AllowShell, !e.ManualMerge
					for _, p := range e.PushRepos {
						w.WillPush = w.WillPush || Under(st.Repo, p)
					}
				}
			}
			out = append(out, w)
		}
		return nil
	})
	return out, err
}
