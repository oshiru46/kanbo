package store

import (
	"context"
	"fmt"
	"strings"
)

// The conversation of a project's chat: what the user said there and what the secretary answered. It is kept
// per project, so that it is still there when the page is opened again, and goes with the project.
// The chat itself has been taken off the project screen; the table and what was said in it are kept.

const (
	ChatHuman     = "human"
	ChatSecretary = "secretary"
	maxChatText   = 8000
)

type ChatMessage struct {
	ID        int64  `json:"id"`
	ProjectID string `json:"project_id"`
	Who       string `json:"who"`
	Text      string `json:"text"`
	At        int64  `json:"at"`
}

// AddChatMessage appends one message to the project's conversation.
func (s *Store) AddChatMessage(ctx context.Context, projectID, who, text string) (ChatMessage, error) {
	text = strings.TrimSpace(text)
	switch {
	case who != ChatHuman && who != ChatSecretary:
		return ChatMessage{}, fmt.Errorf("%w: unknown speaker", ErrBadInput)
	case text == "" || len([]rune(text)) > maxChatText:
		return ChatMessage{}, fmt.Errorf("%w: a message needs 1 to %d characters", ErrBadInput, maxChatText)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id=?`, projectID).Scan(&n); err != nil {
		return ChatMessage{}, err
	} else if n == 0 {
		return ChatMessage{}, ErrNotFound
	}
	m := ChatMessage{ProjectID: projectID, Who: who, Text: text, At: nowMS()}
	res, err := s.db.ExecContext(ctx, `INSERT INTO project_chat(project_id,who,text,at) VALUES(?,?,?,?)`, m.ProjectID, m.Who, m.Text, m.At)
	if err != nil {
		return ChatMessage{}, err
	}
	m.ID, err = res.LastInsertId()
	return m, err
}

// ListChat returns the project's conversation, oldest first. limit > 0 keeps only the latest messages.
func (s *Store) ListChat(ctx context.Context, projectID string, limit int) ([]ChatMessage, error) {
	q := `SELECT id,project_id,who,text,at FROM project_chat WHERE project_id=? ORDER BY id`
	args := []any{projectID}
	if limit > 0 {
		q = `SELECT * FROM (SELECT id,project_id,who,text,at FROM project_chat WHERE project_id=? ORDER BY id DESC LIMIT ?) ORDER BY id`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatMessage{}
	for rows.Next() {
		var m ChatMessage
		if err := rows.Scan(&m.ID, &m.ProjectID, &m.Who, &m.Text, &m.At); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClearChat forgets the project's conversation.
func (s *Store) ClearChat(ctx context.Context, projectID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM project_chat WHERE project_id=?`, projectID)
	return err
}
