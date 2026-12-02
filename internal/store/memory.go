package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Memories are facts about the user and their affairs that outlive a task: "this year's donation is done",
// "I file a tax return". The secretary notes them from what the user says and is shown them on later tasks,
// so it does not ask the same thing twice. The user can read, correct and remove every one of them.

// Who wrote a memory.
const (
	MemoryBySecretary = "secretary"
	MemoryByHuman     = "human"
)

// MaxMemoryText is how long one memory may be: a fact, not a document.
const MaxMemoryText = 200

type Memory struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Origin is who wrote it last. A memory the human wrote or corrected is never changed by the secretary.
	Origin string `json:"origin"`
	// TaskID is the task it was learned from; empty for one the human typed in.
	TaskID    string `json:"task_id"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// MemoryNote is a fact the secretary proposes to remember. Replaces names a memory it supersedes.
type MemoryNote struct {
	Text     string
	Replaces string
}

const memoryCols = `id,text,origin,task_id,created_at,updated_at`

func scanMemories(rows *sql.Rows) ([]Memory, error) {
	defer rows.Close()
	out := []Memory{}
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.Text, &m.Origin, &m.TaskID, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListMemories returns the memories, most recently written first. limit <= 0 means all.
func (s *Store) ListMemories(ctx context.Context, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+memoryCols+` FROM memories ORDER BY updated_at DESC, id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanMemories(rows)
}

func taskMemories(ctx context.Context, q querier, taskID string) ([]Memory, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+memoryCols+` FROM memories WHERE task_id=? ORDER BY updated_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	return scanMemories(rows)
}

func cleanMemory(text string) (string, error) {
	text = strings.Join(strings.Fields(text), " ")
	switch {
	case text == "":
		return "", fmt.Errorf("%w: text is required", ErrBadInput)
	case len([]rune(text)) > MaxMemoryText:
		return "", fmt.Errorf("%w: a memory is at most %d characters", ErrBadInput, MaxMemoryText)
	}
	return text, nil
}

// SaveMemory is the human writing a memory (empty id) or correcting one. Either way it becomes the human's.
func (s *Store) SaveMemory(ctx context.Context, id, text string) (Memory, error) {
	text, err := cleanMemory(text)
	if err != nil {
		return Memory{}, err
	}
	now := nowMS()
	m := Memory{ID: id, Text: text, Origin: MemoryByHuman, CreatedAt: now, UpdatedAt: now}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if id == "" {
			m.ID = newID("mem")
			_, err := tx.ExecContext(ctx, `INSERT INTO memories(`+memoryCols+`) VALUES(?,?,?,?,?,?)`, m.ID, m.Text, m.Origin, "", now, now)
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE memories SET text=?, origin=?, updated_at=? WHERE id=?`, text, MemoryByHuman, now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return tx.QueryRowContext(ctx, `SELECT task_id,created_at FROM memories WHERE id=?`, id).Scan(&m.TaskID, &m.CreatedAt)
	})
	return m, err
}

func (s *Store) DeleteMemory(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM memories WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Remember stores what the secretary learned while working on a task and returns what was actually written.
// The secretary only proposes: a note that is empty, too long or already known is dropped; a note replacing
// one of its own earlier memories rewrites that one; a note replacing a memory the human wrote, or one that
// does not exist, is kept as a new memory beside it, so nothing the human wrote is ever overwritten.
func (s *Store) Remember(ctx context.Context, taskID string, notes []MemoryNote) ([]Memory, error) {
	saved := []Memory{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		now := nowMS()
		for _, n := range notes {
			text, err := cleanMemory(n.Text)
			if err != nil {
				continue
			}
			var known int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories WHERE text=?`, text).Scan(&known); err != nil {
				return err
			}
			if known > 0 {
				continue
			}
			m := Memory{ID: newID("mem"), Text: text, Origin: MemoryBySecretary, TaskID: taskID, CreatedAt: now, UpdatedAt: now}
			var origin string
			err = tx.QueryRowContext(ctx, `SELECT origin,created_at FROM memories WHERE id=?`, n.Replaces).Scan(&origin, &m.CreatedAt)
			switch {
			case err == nil && origin == MemoryBySecretary:
				m.ID = n.Replaces
				if _, err := tx.ExecContext(ctx, `UPDATE memories SET text=?, task_id=?, updated_at=? WHERE id=?`, text, taskID, now, m.ID); err != nil {
					return err
				}
			case err == nil || errors.Is(err, sql.ErrNoRows):
				m.CreatedAt = now
				if _, err := tx.ExecContext(ctx, `INSERT INTO memories(`+memoryCols+`) VALUES(?,?,?,?,?,?)`, m.ID, text, m.Origin, taskID, now, now); err != nil {
					return err
				}
			default:
				return err
			}
			if err := logActivity(ctx, tx, "memory_saved", taskID, "覚えました："+text, now); err != nil {
				return err
			}
			saved = append(saved, m)
		}
		return nil
	})
	return saved, err
}
