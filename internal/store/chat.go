package store

import (
	"context"
	"fmt"
	"strings"
)

// The conversation of a project's chat: what the user said there and what the secretary answered. It is kept
// per project, so that it is still there when the page is opened again, and goes with the project. Within a
// project each repository has a conversation of its own (repo_id), next to that of the project as a whole.
// The chat itself has been taken off the screens; the table and what was said in it are kept.

const (
	ChatHuman     = "human"
	ChatSecretary = "secretary"
	maxChatText   = 8000
)

type ChatMessage struct {
	ID        int64  `json:"id"`
	ProjectID string `json:"project_id"`
	// RepoID is the repository of the project the conversation is about; empty = the project as a whole.
	RepoID string `json:"repo_id"`
	Who    string `json:"who"`
	Text   string `json:"text"`
	At     int64  `json:"at"`
}

// AddChatMessage appends one message to the conversation about the project as a whole.
func (s *Store) AddChatMessage(ctx context.Context, projectID, who, text string) (ChatMessage, error) {
	return s.AddRepoChatMessage(ctx, projectID, "", who, text)
}

// AddRepoChatMessage appends one message to the conversation about one repository of the project ("" = the
// project as a whole).
func (s *Store) AddRepoChatMessage(ctx context.Context, projectID, repoID, who, text string) (ChatMessage, error) {
	text = strings.TrimSpace(text)
	switch {
	case who != ChatHuman && who != ChatSecretary:
		return ChatMessage{}, fmt.Errorf("%w: unknown speaker", ErrBadInput)
	case text == "" || len([]rune(text)) > maxChatText:
		return ChatMessage{}, fmt.Errorf("%w: a message needs 1 to %d characters", ErrBadInput, maxChatText)
	}
	if err := projectExists(ctx, s.db, projectID); err != nil {
		return ChatMessage{}, err
	}
	if err := checkRepo(ctx, s.db, projectID, repoID); err != nil {
		return ChatMessage{}, err
	}
	m := ChatMessage{ProjectID: projectID, RepoID: repoID, Who: who, Text: text, At: nowMS()}
	res, err := s.db.ExecContext(ctx, `INSERT INTO project_chat(project_id,repo_id,who,text,at) VALUES(?,?,?,?,?)`, m.ProjectID, m.RepoID, m.Who, m.Text, m.At)
	if err != nil {
		return ChatMessage{}, err
	}
	m.ID, err = res.LastInsertId()
	return m, err
}

// ListChat returns the project's conversation, all repositories together, oldest first. limit > 0 keeps
// only the latest messages.
func (s *Store) ListChat(ctx context.Context, projectID string, limit int) ([]ChatMessage, error) {
	return s.ListRepoChat(ctx, projectID, AllRepos, limit)
}

// ListRepoChat is ListChat narrowed to one repository's conversation by f.
func (s *Store) ListRepoChat(ctx context.Context, projectID string, f RepoFilter, limit int) ([]ChatMessage, error) {
	cond, args := f.where("repo_id")
	args = append([]any{projectID}, args...)
	q := `SELECT id,project_id,repo_id,who,text,at FROM project_chat WHERE project_id=?` + cond + ` ORDER BY id`
	if limit > 0 {
		q = `SELECT * FROM (SELECT id,project_id,repo_id,who,text,at FROM project_chat WHERE project_id=?` + cond + ` ORDER BY id DESC LIMIT ?) ORDER BY id`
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
		if err := rows.Scan(&m.ID, &m.ProjectID, &m.RepoID, &m.Who, &m.Text, &m.At); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ClearChat forgets the project's conversation, that of every repository included.
func (s *Store) ClearChat(ctx context.Context, projectID string) error {
	return s.ClearRepoChat(ctx, projectID, AllRepos)
}

// ClearRepoChat forgets the conversations of the project that f keeps.
func (s *Store) ClearRepoChat(ctx context.Context, projectID string, f RepoFilter) error {
	cond, args := f.where("repo_id")
	_, err := s.db.ExecContext(ctx, `DELETE FROM project_chat WHERE project_id=?`+cond, append([]any{projectID}, args...)...)
	return err
}
