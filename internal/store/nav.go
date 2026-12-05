package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// The kinds of project: how its work is done. The kind decides which tabs and panels its screen shows.
const (
	KindDev      = "dev"      // implement tasks on branches, check them, take them in
	KindCoord    = "coord"    // arrange things with other people: replies, dates, deadlines
	KindResearch = "research" // look into a matter and write it up with sources
	KindOther    = "other"    // plain: deadlines, work in progress and candidates only
)

// Tab ids of a project's screen.
const (
	TabOverview   = "overview"
	TabBoard      = "board"
	TabProcessing = "processing" // the AI's work on the project's tasks (see ProjectActivity)
	TabCandidates = "candidates"
	TabSettings   = "settings"
)

type ProjectKind struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Tabs are the tabs of the project's screen, in order.
	Tabs []string `json:"tabs"`
	// Panels are the panels of its overview, in order.
	Panels []string `json:"panels"`
}

// ProjectKinds lists the kinds a project can have, the first being the one the screen offers first.
func ProjectKinds() []ProjectKind {
	return []ProjectKind{
		{KindDev, "開発", "実装タスクをブランチで進め、確認してマージする",
			[]string{TabOverview, TabBoard, TabProcessing, TabCandidates, TabSettings},
			[]string{"needs", "tasks", "devActive", "branches", "failed", "candidates", "env", "due", "timeline", "decisions"}},
		{KindCoord, "調整", "相手とのやり取り・日程・期限を管理する",
			[]string{TabOverview, TabBoard, TabProcessing, TabSettings},
			[]string{"needs", "tasks", "waiting", "schedule", "due", "people", "drafts", "env", "timeline", "decisions"}},
		{KindResearch, "調査・執筆", "論点を調べ、出典つきでまとめ、下書きにする",
			[]string{TabOverview, TabBoard, TabProcessing, TabSettings},
			[]string{"needs", "tasks", "topics", "findings", "sources", "drafts", "env", "timeline", "decisions"}},
		{KindOther, "その他", "汎用。期限・進行中・候補だけの素朴な表示",
			[]string{TabOverview, TabBoard, TabProcessing, TabCandidates, TabSettings},
			[]string{"needs", "tasks", "due", "active", "candidates", "env", "timeline", "decisions"}},
	}
}

func validProjectKind(id string) bool {
	for _, k := range ProjectKinds() {
		if k.ID == id {
			return true
		}
	}
	return false
}

// The items of the left-hand column. A project is NavProject+its id; the others are fixed items outside
// any project. Settings are not listed: they stay at the foot of the column.
const (
	NavProject = "p:"
	NavTasks   = "g:tasks"      // the tasks: the inbox, what needs the user and all tasks are its tabs
	NavProcess = "g:processing" // the AI's work on everything
)

var globalNav = []string{NavTasks, NavProcess}

// The inbox and what needs the user had icons of their own before they became tabs of the tasks. An order
// saved then still names them: each stands for the tasks, which take the place of the first of the three.
var navMerged = map[string]string{"g:inbox": NavTasks, "g:attention": NavTasks}

func navID(id string) string {
	if to, ok := navMerged[id]; ok {
		return to
	}
	return id
}

// NavItem is one icon of the left-hand column.
type NavItem struct {
	ID string `json:"id"`
	// Type is "project" or "global".
	Type string `json:"type"`
	// ProjectID is set for a project.
	ProjectID string `json:"project_id,omitempty"`
}

// NavOrder returns the items of the left-hand column in the order the user set. Items the user has not
// placed yet (new projects, the fixed items at first) follow, fixed items first, then projects by name; items
// whose project is gone are left out.
func (s *Store) NavOrder(ctx context.Context) ([]NavItem, error) {
	var out []NavItem
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = navOrder(ctx, tx)
		return err
	})
	return out, err
}

func navOrder(ctx context.Context, q querier) ([]NavItem, error) {
	known := map[string]NavItem{}
	var natural []string
	for _, g := range globalNav {
		known[g] = NavItem{ID: g, Type: "global"}
		natural = append(natural, g)
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM projects ORDER BY name COLLATE NOCASE, created_at`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		known[NavProject+id] = NavItem{ID: NavProject + id, Type: "project", ProjectID: id}
		natural = append(natural, NavProject+id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	rows, err = q.QueryContext(ctx, `SELECT item FROM nav_order ORDER BY position, item`)
	if err != nil {
		return nil, err
	}
	var saved []string
	for rows.Next() {
		var it string
		if err := rows.Scan(&it); err != nil {
			rows.Close()
			return nil, err
		}
		saved = append(saved, navID(it))
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := []NavItem{}
	seen := map[string]bool{}
	for _, id := range append(saved, natural...) {
		if it, ok := known[id]; ok && !seen[id] {
			seen[id] = true
			out = append(out, it)
		}
	}
	return out, nil
}

// SaveNavOrder stores the order of the left-hand column. Items that do not exist are an error; items left
// out of the list keep their place after the listed ones. Returns the order as it is now.
func (s *Store) SaveNavOrder(ctx context.Context, items []string) ([]NavItem, error) {
	var out []NavItem
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		cur, err := navOrder(ctx, tx)
		if err != nil {
			return err
		}
		exists := map[string]bool{}
		for _, it := range cur {
			exists[it.ID] = true
		}
		var order []string
		seen := map[string]bool{}
		for _, id := range items {
			id = navID(strings.TrimSpace(id)) // a page loaded before the icons were merged still sends the old ones
			if !exists[id] {
				return fmt.Errorf("%w: unknown item %q", ErrBadInput, id)
			}
			if !seen[id] {
				seen[id] = true
				order = append(order, id)
			}
		}
		for _, it := range cur {
			if !seen[it.ID] {
				order = append(order, it.ID)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM nav_order`); err != nil {
			return err
		}
		for i, id := range order {
			if _, err := tx.ExecContext(ctx, `INSERT INTO nav_order(item,position) VALUES(?,?)`, id, i+1); err != nil {
				return err
			}
		}
		out, err = navOrder(ctx, tx)
		return err
	})
	return out, err
}
