package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// A question a running step has for the human. The step stops with it, like it does with commands it
// asks for, and goes on once the human answered.
type StepQuestion struct {
	ID       int64    `json:"id"`
	StepID   string   `json:"step_id"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
	// Answer is what the human said; Answered tells an empty answer ("go on without one") from none yet.
	Answer   string `json:"answer"`
	Answered bool   `json:"answered"`
	At       int64  `json:"at"`
}

func listQuestions(ctx context.Context, q querier, stepID string) ([]StepQuestion, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,step_id,question,options,answer,answered,at FROM step_questions WHERE step_id=? ORDER BY id`, stepID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StepQuestion{}
	for rows.Next() {
		var sq StepQuestion
		var options string
		if err := rows.Scan(&sq.ID, &sq.StepID, &sq.Question, &options, &sq.Answer, &sq.Answered, &sq.At); err != nil {
			return nil, err
		}
		sq.Options = []string{}
		json.Unmarshal([]byte(options), &sq.Options)
		out = append(out, sq)
	}
	return out, rows.Err()
}

// ListStepQuestions returns what the step asked so far, oldest first.
func (s *Store) ListStepQuestions(ctx context.Context, stepID string) ([]StepQuestion, error) {
	return listQuestions(ctx, s.db, stepID)
}

func pendingQuestion(ctx context.Context, q querier, stepID string) (*StepQuestion, error) {
	qs, err := listQuestions(ctx, q, stepID)
	if err != nil {
		return nil, err
	}
	for i := range qs {
		if !qs[i].Answered {
			return &qs[i], nil
		}
	}
	return nil, nil
}

// AskStep records that a running step stopped with a question: it waits for the human, keeping what it
// reported so far.
func (s *Store) AskStep(ctx context.Context, stepID, resultSoFar, question string, options []string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, stepID)
		if err != nil {
			return err
		}
		if st.State != StepRunning {
			return nil // cancelled meanwhile
		}
		now := nowMS()
		if options == nil {
			options = []string{}
		}
		opts, _ := json.Marshal(options)
		if _, err := tx.ExecContext(ctx, `INSERT INTO step_questions(step_id,question,options,at) VALUES(?,?,?,?)`, stepID, question, string(opts), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, result=?, started_at=0 WHERE id=?`, StepApproval, resultSoFar, stepID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		return logActivity(ctx, tx, "step_question", st.TaskID, "作業の途中で質問があります："+st.Title, now)
	})
}

// AnswerStep is the human's answer to the question a step waits with; the step goes on. An empty answer
// tells it to go on without one.
func (s *Store) AnswerStep(ctx context.Context, stepID, answer string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, stepID)
		if err != nil {
			return err
		}
		sq, err := pendingQuestion(ctx, tx, stepID)
		if err != nil {
			return err
		}
		if st.State != StepApproval || sq == nil {
			return fmt.Errorf("%w: the step is not waiting with a question", ErrBadState)
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE step_questions SET answer=?, answered=1 WHERE id=?`, strings.TrimSpace(answer), sq.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=? WHERE id=?`, StepQueued, stepID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, "step_answered", st.TaskID, "質問に答えました："+st.Title, now); err != nil {
			return err
		}
		return enqueue(ctx, tx, JobStep, stepID, now)
	})
}

// StepNote is what a finished step left for the steps of its task that come after it.
type StepNote struct {
	Title string `json:"step"`
	Notes string `json:"notes"`
}

// SetStepNotes keeps what a step wants the later steps of its task to know.
func (s *Store) SetStepNotes(ctx context.Context, stepID, notes string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET notes=? WHERE id=?`, notes, stepID)
	return err
}

// TaskNotes returns the notes the other steps of the same round of the task left, in the plan's order.
func (s *Store) TaskNotes(ctx context.Context, st Step) ([]StepNote, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT title, notes FROM steps WHERE task_id=? AND rev=? AND id<>? AND notes<>'' ORDER BY seq`, st.TaskID, st.Rev, st.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StepNote{}
	for rows.Next() {
		var n StepNote
		if err := rows.Scan(&n.Title, &n.Notes); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// StepResumes is how often the step was started again after running out of time.
func (s *Store) StepResumes(ctx context.Context, stepID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT resumes FROM steps WHERE id=?`, stepID).Scan(&n)
	return n, err
}

// ResumeStep queues a running step again after it ran out of time, keeping what is known of its progress.
func (s *Store) ResumeStep(ctx context.Context, stepID, soFar string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, stepID)
		if err != nil {
			return err
		}
		if st.State != StepRunning {
			return nil
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, result=?, started_at=0, resumes=resumes+1 WHERE id=?`, StepQueued, soFar, stepID); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, "step_resumed", st.TaskID, "時間切れのため、続きから再開します："+st.Title, now); err != nil {
			return err
		}
		return enqueue(ctx, tx, JobStep, stepID, now)
	})
}
