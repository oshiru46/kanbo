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
	LandGone      = "gone" // the branch was no longer there: the human dealt with it by hand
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

// ListOpenBranches returns the work branches waiting for the human, oldest first. Tasks still being worked
// on are left out: their branch is taken in when their steps are done.
func (s *Store) ListOpenBranches(ctx context.Context) ([]OpenBranch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.task_id, t.title, s.branch, MIN(s.repo), MAX(s.land_note)
		FROM steps s JOIN tasks t ON t.id=s.task_id
		WHERE s.branch<>'' AND s.landed='' AND t.state NOT IN (?,?)
		GROUP BY s.task_id, s.branch ORDER BY MIN(s.created_at)`, TaskRunning, TaskTriaged)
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
