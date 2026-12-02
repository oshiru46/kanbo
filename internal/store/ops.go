package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Operations: commands a running coding step asks Kanbo to run for it, because they reach outside its work
// folder (installing a tool, say) or because the agent may not run commands itself. The agent only proposes;
// each batch waits for the human, unless the environment lets them through. The step then goes on with what
// the commands printed.

const (
	OpPending = "pending" // waits for the human
	OpAllowed = "allowed" // will be run when the step goes on
	OpRefused = "refused"
	OpDone    = "done"
	OpFailed  = "failed" // ran and ended with an error
)

// MaxOpCommand is the longest command, in characters, a step may ask for.
const MaxOpCommand = 1000

type StepOp struct {
	ID       int64  `json:"id"`
	StepID   string `json:"step_id"`
	Command  string `json:"command"`
	Reason   string `json:"reason"`
	State    string `json:"state"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
	At       int64  `json:"at"`
}

const opCols = `id,step_id,command,reason,state,output,exit_code,at`

func listOps(ctx context.Context, q querier, stepID, state string) ([]StepOp, error) {
	query, args := `SELECT `+opCols+` FROM step_ops WHERE step_id=?`, []any{stepID}
	if state != "" {
		query, args = query+` AND state=?`, append(args, state)
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StepOp{}
	for rows.Next() {
		var o StepOp
		if err := rows.Scan(&o.ID, &o.StepID, &o.Command, &o.Reason, &o.State, &o.Output, &o.ExitCode, &o.At); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ListStepOps returns every operation the step asked for, oldest first.
func (s *Store) ListStepOps(ctx context.Context, stepID string) ([]StepOp, error) {
	return listOps(ctx, s.db, stepID, "")
}

// RequestOps records the operations a running step asks for, together with what it has done so far, and
// takes the step out of the running state: with auto the operations are allowed and the step is queued to
// go on at once; otherwise it waits for the human (see DecideStep).
func (s *Store) RequestOps(ctx context.Context, stepID, resultSoFar string, ops []StepOp, auto bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, stepID)
		if err != nil {
			return err
		}
		if st.State != StepRunning {
			return nil // cancelled meanwhile
		}
		now := nowMS()
		opState, stepState, typ, text := OpPending, StepApproval, "step_waiting", "操作の承認待ち："
		if auto {
			opState, stepState, typ, text = OpAllowed, StepQueued, "ops_allowed", "操作を承認なしで実行します："
		}
		for _, o := range ops {
			if _, err := tx.ExecContext(ctx, `INSERT INTO step_ops(step_id,command,reason,state,at) VALUES(?,?,?,?,?)`, stepID, o.Command, o.Reason, opState, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, result=?, started_at=0 WHERE id=?`, stepState, resultSoFar, stepID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, typ, st.TaskID, text+st.Title, now); err != nil {
			return err
		}
		if auto {
			return enqueue(ctx, tx, JobStep, stepID, now)
		}
		return nil
	})
}

// decideOps is the human's answer for the operations a step waits with. Either way the step goes on: with
// what the commands print, or knowing that they were not run.
func decideOps(ctx context.Context, tx *sql.Tx, st Step, allow bool, now int64) error {
	opState, typ, text := OpRefused, "ops_refused", "操作を見送りました："
	if allow {
		opState, typ, text = OpAllowed, "ops_allowed", "操作を許可しました："
	}
	if _, err := tx.ExecContext(ctx, `UPDATE step_ops SET state=? WHERE step_id=? AND state=?`, opState, st.ID, OpPending); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=? WHERE id=?`, StepQueued, st.ID); err != nil {
		return err
	}
	if err := logActivity(ctx, tx, typ, st.TaskID, text+st.Title, now); err != nil {
		return err
	}
	return enqueue(ctx, tx, JobStep, st.ID, now)
}

// FinishOp records how an allowed operation went.
func (s *Store) FinishOp(ctx context.Context, id int64, output string, exitCode int) error {
	state := OpDone
	if exitCode != 0 {
		state = OpFailed
	}
	res, err := s.db.ExecContext(ctx, `UPDATE step_ops SET state=?, output=?, exit_code=? WHERE id=? AND state=?`, state, output, exitCode, id, OpAllowed)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: the operation is not waiting to run", ErrBadState)
	}
	return nil
}
