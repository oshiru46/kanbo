package store

import (
	"context"
	"database/sql"
	"strings"
)

// What became of a work branch. Kanbo takes finished work into the user's branch by itself; a branch stays
// "open" (Landed empty) only while its task is still going or when that could not be done.
const (
	LandMerged    = "merged"
	LandDiscarded = "discarded"
	LandGone      = "gone"     // the branch was no longer there: the human dealt with it by hand
	LandReverted  = "reverted" // taken in, and since taken back out by a revert commit
)

// OpenBranchSteps returns the task's steps, of every round, whose work branch is still there.
func (s *Store) OpenBranchSteps(ctx context.Context, taskID string) ([]Step, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+stepCols+` FROM steps WHERE task_id=? AND branch<>'' AND landed='' ORDER BY rev, seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Step
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// SetLanding records what became of the work branch of the given steps. With landed empty only the note
// changes: why the branch is still waiting. activity, when set, is written to the task's history.
func (s *Store) SetLanding(ctx context.Context, taskID string, stepIDs []string, landed, note, activity string) error {
	if len(stepIDs) == 0 {
		return nil
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		args := []any{landed, note}
		for _, id := range stepIDs {
			args = append(args, id)
		}
		q := `UPDATE steps SET landed=?, land_note=? WHERE id IN (?` + strings.Repeat(",?", len(stepIDs)-1) + `)`
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, taskID); err != nil {
			return err
		}
		if activity == "" {
			return nil
		}
		return logActivity(ctx, tx, "branch_"+landed, taskID, activity, now)
	})
}

// OpenBranch is finished work that was not taken in by itself and waits for the human to decide.
type OpenBranch struct {
	TaskID    string `json:"task_id"`
	TaskTitle string `json:"task_title"`
	Branch    string `json:"branch"`
	Repo      string `json:"repo"`
	Note      string `json:"note"`
}

// ListOpenBranches returns the work branches waiting for the human, oldest first, whatever state the task is
// in (a task waiting for an answer or marked failed still has a branch the human must be able to settle).
// Only a task with steps still to run is left out: its work is not finished, and its branch is taken in
// when those steps are done.
func (s *Store) ListOpenBranches(ctx context.Context) ([]OpenBranch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.task_id, t.title, s.branch, MIN(s.repo), MAX(s.land_note)
		FROM steps s JOIN tasks t ON t.id=s.task_id
		WHERE s.branch<>'' AND s.landed='' AND NOT EXISTS
			(SELECT 1 FROM steps o WHERE o.task_id=s.task_id AND o.state IN (?,?,?,?))
		GROUP BY s.task_id, s.branch ORDER BY MIN(s.created_at)`, StepPending, StepQueued, StepRunning, StepApproval)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OpenBranch{}
	for rows.Next() {
		var b OpenBranch
		if err := rows.Scan(&b.TaskID, &b.TaskTitle, &b.Branch, &b.Repo, &b.Note); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetMergeRange records where the work of the given steps went in: the branch it was taken into, and that
// branch's tip before (from) and after (to). It is what a later revert needs.
func (s *Store) SetMergeRange(ctx context.Context, stepIDs []string, into, from, to string) error {
	if len(stepIDs) == 0 {
		return nil
	}
	args := []any{into, from, to}
	for _, id := range stepIDs {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET merge_into=?, merge_from=?, merge_to=? WHERE id IN (?`+strings.Repeat(",?", len(stepIDs)-1)+`)`, args...)
	return err
}

// MergedRange is work of a task that was taken in and can be taken back out.
type MergedRange struct {
	StepIDs        []string
	Repo, EnvID    string
	Into, From, To string
	Branch         string
}

// MergedRanges returns what the task has taken in and not reverted, of every round, one entry per merge.
func (s *Store) MergedRanges(ctx context.Context, taskID string) ([]MergedRange, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, repo, env_id, merge_into, merge_from, merge_to, branch FROM steps
		WHERE task_id=? AND landed=? AND merge_to<>'' ORDER BY rev, seq`, taskID, LandMerged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MergedRange
	for rows.Next() {
		var id string
		var m MergedRange
		if err := rows.Scan(&id, &m.Repo, &m.EnvID, &m.Into, &m.From, &m.To, &m.Branch); err != nil {
			return nil, err
		}
		found := false
		for i := range out {
			if out[i].Into == m.Into && out[i].From == m.From && out[i].To == m.To {
				out[i].StepIDs, found = append(out[i].StepIDs, id), true
			}
		}
		if !found {
			m.StepIDs = []string{id}
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// RestartTask puts a task the secretary had finished with back to work, for a round Kanbo plans itself
// (no question goes to the secretary first). why is written to the task's history.
func (s *Store) RestartTask(ctx context.Context, id, why string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := transition(ctx, tx, id, TaskTriaged); err != nil {
			return err
		}
		if _, err := transition(ctx, tx, id, TaskRunning); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET question='', question_options='' WHERE id=?`, id); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_requeued", id, why, nowMS())
	})
}

// SetChecked records what passed the checks before merging (the commit of the work branch and, after a
// space, that of the branch it goes into), so that taking the
// work in does not have to run them again.
func (s *Store) SetChecked(ctx context.Context, stepIDs []string, head string) error {
	if len(stepIDs) == 0 {
		return nil
	}
	args := []any{head}
	for _, id := range stepIDs {
		args = append(args, id)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET checked_head=? WHERE id IN (?`+strings.Repeat(",?", len(stepIDs)-1)+`)`, args...)
	return err
}

// CheckedHead returns the commit recorded by SetChecked for the steps ("" when none).
func (s *Store) CheckedHead(ctx context.Context, stepIDs []string) (string, error) {
	if len(stepIDs) == 0 {
		return "", nil
	}
	args := []any{}
	for _, id := range stepIDs {
		args = append(args, id)
	}
	var head string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(checked_head),'') FROM steps WHERE id IN (?`+strings.Repeat(",?", len(stepIDs)-1)+`)`, args...).Scan(&head)
	return head, err
}

// UnfinishedSteps counts the task's steps that are still to run, running, or waiting to be allowed.
func (s *Store) UnfinishedSteps(ctx context.Context, taskID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM steps WHERE task_id=? AND state IN (?,?,?,?)`,
		taskID, StepPending, StepQueued, StepRunning, StepApproval).Scan(&n)
	return n, err
}
