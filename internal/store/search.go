package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
)

// Full-text search over events and tasks, on SQLite FTS5.
//
// FTS5's own tokenizers cannot find two-character Japanese words, so text is tokenized here and stored as
// space-separated tokens. Words in Latin script and digits are kept whole; runs of kanji and kana become
// overlapping two-character tokens, plus the last character alone so a one-character prefix query can reach it.
// Changing the tokenizer only requires bumping tokenizerVersion: the index is rebuilt on the next start.
const tokenizerVersion = "bigram-1"

const settingSearchVersion = "search_version"

type textRun struct {
	cjk  bool
	text []rune
}

func isCJK(r rune) bool {
	return r == 'ー' || (unicode.IsLetter(r) && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana))
}

// textRuns splits s into runs of one script class, lowercased, dropping punctuation and spaces.
func textRuns(s string) []textRun {
	var out []textRun
	var cur []rune
	curCJK := false
	flush := func() {
		if len(cur) > 0 {
			out = append(out, textRun{curCJK, cur})
			cur = nil
		}
	}
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E { // full-width ASCII
			r -= 0xFEE0
		}
		r = unicode.ToLower(r)
		switch {
		case isCJK(r):
			if !curCJK {
				flush()
			}
			curCJK = true
			cur = append(cur, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if curCJK {
				flush()
			}
			curCJK = false
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func bigrams(r []rune) []string {
	out := make([]string, 0, len(r))
	for i := 0; i+1 < len(r); i++ {
		out = append(out, string(r[i:i+2]))
	}
	return out
}

// indexText is what gets stored in the FTS table for s.
func indexText(s string) string {
	var toks []string
	for _, run := range textRuns(s) {
		if !run.cjk {
			toks = append(toks, string(run.text))
			continue
		}
		toks = append(toks, bigrams(run.text)...)
		toks = append(toks, string(run.text[len(run.text)-1:]))
	}
	return strings.Join(toks, " ")
}

// matchAll builds an FTS5 query in which every part of q must appear.
// Tokens only contain letters and digits, so quoting them is enough to keep user input out of the query syntax.
func matchAll(q string) string {
	var parts []string
	for _, run := range textRuns(q) {
		switch {
		case !run.cjk || len(run.text) == 1:
			parts = append(parts, `"`+string(run.text)+`"*`)
		default:
			parts = append(parts, `"`+strings.Join(bigrams(run.text), " ")+`"`)
		}
	}
	return strings.Join(parts, " ")
}

func hasHiragana(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Hiragana, r) {
			return true
		}
	}
	return false
}

// matchAny builds an FTS5 query that ranks documents by how much vocabulary they share with text.
// Tokens containing hiragana (particles, verb endings, and pairs that straddle a particle) and one-letter words
// are left out as noise.
func matchAny(text string, max int) string {
	seen := map[string]bool{}
	var parts []string
	add := func(tok string) {
		if len(parts) < max && !seen[tok] {
			seen[tok] = true
			parts = append(parts, `"`+tok+`"`)
		}
	}
	for _, run := range textRuns(text) {
		if !run.cjk {
			if len(run.text) > 1 {
				add(string(run.text))
			}
			continue
		}
		for _, b := range bigrams(run.text) {
			if !hasHiragana(b) {
				add(b)
			}
		}
	}
	return strings.Join(parts, " OR ")
}

func putDoc(ctx context.Context, q querier, kind, ref, text string) error {
	if err := dropDoc(ctx, q, kind, ref); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO search(kind,ref,text) VALUES(?,?,?)`, kind, ref, indexText(text))
	return err
}

func dropDoc(ctx context.Context, q querier, kind, ref string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM search WHERE kind=? AND ref=?`, kind, ref)
	return err
}

func indexEvent(ctx context.Context, q querier, e Event) error {
	return putDoc(ctx, q, "event", e.ID, e.Sender+"\n"+e.Body)
}

func indexTask(ctx context.Context, q querier, id string) error {
	t, err := getTask(ctx, q, id)
	if err != nil {
		return err
	}
	return putDoc(ctx, q, "task", id, t.Title+"\n"+t.Summary+"\n"+t.Research+"\n"+t.Draft)
}

// rebuildSearch refills the index when it was built by a different tokenizer (or never built).
func (s *Store) rebuildSearch(ctx context.Context) error {
	v, err := s.GetSetting(ctx, settingSearchVersion)
	if err != nil || v == tokenizerVersion {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM search`); err != nil {
			return err
		}
		events, err := listEvents(ctx, tx, -1)
		if err != nil {
			return err
		}
		for _, e := range events {
			if err := indexEvent(ctx, tx, e); err != nil {
				return err
			}
		}
		ids, err := queryStrings(ctx, tx, `SELECT id FROM tasks`)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := indexTask(ctx, tx, id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			settingSearchVersion, tokenizerVersion)
		return err
	})
}

func queryStrings(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

type docRef struct{ kind, ref string }

func matchDocs(ctx context.Context, q querier, match string, limit int) ([]docRef, error) {
	if match == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT kind,ref FROM search WHERE search MATCH ? ORDER BY rank LIMIT ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []docRef
	for rows.Next() {
		var d docRef
		if err := rows.Scan(&d.kind, &d.ref); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SearchHit is one search result: a task, or a received message that never became a task.
type SearchHit struct {
	TaskID  string `json:"task_id"`
	EventID string `json:"event_id"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Snippet string `json:"snippet"`
	At      int64  `json:"at"`
}

// Search finds tasks and messages containing every part of q, best match first.
// A message that belongs to a task is reported as that task, once.
func (s *Store) Search(ctx context.Context, q string, limit int) ([]SearchHit, error) {
	out := []SearchHit{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		docs, err := matchDocs(ctx, tx, matchAll(q), limit*4)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, d := range docs {
			if len(out) >= limit {
				break
			}
			taskID, where := d.ref, ""
			if d.kind == "event" {
				ev, err := getEvent(ctx, tx, d.ref)
				if errors.Is(err, ErrNotFound) {
					continue
				} else if err != nil {
					return err
				}
				if ev.TaskID == "" {
					out = append(out, SearchHit{EventID: ev.ID, Title: ev.Channel + " · " + ev.Sender, State: ev.State,
						Snippet: snippet(ev.Sender+"\n"+ev.Body, q), At: ev.ReceivedAt})
					continue
				}
				taskID, where = ev.TaskID, ev.Sender+"\n"+ev.Body
			}
			if seen[taskID] {
				continue
			}
			t, err := getTask(ctx, tx, taskID)
			if errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return err
			}
			seen[taskID] = true
			if where == "" {
				where = t.Title + "\n" + t.Research + "\n" + t.Draft
			}
			out = append(out, SearchHit{TaskID: t.ID, Title: t.Title, State: t.State, Snippet: snippet(where, q), At: t.CreatedAt})
		}
		return nil
	})
	return out, err
}

// snippet cuts the part of text around the first place a search term appears.
func snippet(text, q string) string {
	const before, width = 20, 90
	src := []rune(strings.Join(strings.Fields(text), " "))
	low := []rune(strings.ToLower(string(src)))
	start := 0
	if len(low) == len(src) {
		best := -1
		for _, run := range textRuns(q) {
			if i := runeIndex(low, run.text); i >= 0 && (best < 0 || i < best) {
				best = i
			}
		}
		if best > before {
			start = best - before
		}
	}
	end := min(start+width, len(src))
	s := string(src[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(src) {
		s += "…"
	}
	return s
}

func runeIndex(hay, needle []rune) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		j := 0
		for j < len(needle) && hay[i+j] == needle[j] {
			j++
		}
		if j == len(needle) {
			return i
		}
	}
	return -1
}

// RelatedTask is an unfinished task that a new message might belong to.
type RelatedTask struct {
	ID      string
	Title   string
	State   string
	Sources []Event
}

// RelatedOpenTasks returns the unfinished tasks most likely to be about the same matter as ev:
// those sharing vocabulary with it, then recent ones from the same sender on the same channel.
// It only proposes candidates; whether ev really belongs to one of them is the secretary's call.
func (s *Store) RelatedOpenTasks(ctx context.Context, ev Event, limit int) ([]RelatedTask, error) {
	var out []RelatedTask
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var ids []string
		docs, err := matchDocs(ctx, tx, matchAny(ev.Body, 64), 30)
		if err != nil {
			return err
		}
		for _, d := range docs {
			if d.kind == "task" {
				ids = append(ids, d.ref)
			} else if d.ref != ev.ID {
				linked, err := queryStrings(ctx, tx, `SELECT task_id FROM task_sources WHERE event_id=?`, d.ref)
				if err != nil {
					return err
				}
				ids = append(ids, linked...)
			}
		}
		sameSender, err := queryStrings(ctx, tx, `SELECT t.id FROM tasks t JOIN task_sources ts ON ts.task_id=t.id JOIN events e ON e.id=ts.event_id
			WHERE e.sender=? AND e.channel=? AND e.id<>? GROUP BY t.id ORDER BY MAX(t.updated_at) DESC LIMIT 3`, ev.Sender, ev.Channel, ev.ID)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		add := func(candidates []string, max int) error {
			for _, id := range candidates {
				if len(out) >= max {
					break
				}
				if seen[id] {
					continue
				}
				seen[id] = true
				t, err := getTask(ctx, tx, id)
				if errors.Is(err, ErrNotFound) || (err == nil && t.State == TaskDone) {
					continue
				} else if err != nil {
					return err
				}
				sources, err := taskSources(ctx, tx, id)
				if err != nil {
					return err
				}
				out = append(out, RelatedTask{ID: t.ID, Title: t.Title, State: t.State, Sources: sources})
			}
			return nil
		}
		if err := add(ids, limit); err != nil {
			return err
		}
		// A follow-up such as "that matter: Friday, please" shares no words with the original, so
		// tasks from the same sender always get a couple of places.
		return add(sameSender, limit+2)
	})
	return out, err
}

// PastTask is a finished task: what was asked, what the secretary found, and the reply the human approved.
type PastTask struct {
	ID       string
	Title    string
	Sources  []Event
	Research string
	Reply    string
	DoneAt   int64
}

// RelatedDoneTasks returns finished tasks that share vocabulary with the given task, best match first.
// Only finished tasks qualify: their content was approved by the human, so it is safe to build on.
func (s *Store) RelatedDoneTasks(ctx context.Context, taskID string, limit int) ([]PastTask, error) {
	var out []PastTask
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		sources, err := taskSources(ctx, tx, taskID)
		if err != nil {
			return err
		}
		text := t.Title
		for _, e := range sources {
			text += "\n" + e.Body
		}
		docs, err := matchDocs(ctx, tx, matchAny(text, 64), 50)
		if err != nil {
			return err
		}
		seen := map[string]bool{taskID: true}
		for _, d := range docs {
			if len(out) >= limit {
				break
			}
			ids := []string{d.ref}
			if d.kind == "event" {
				if ids, err = queryStrings(ctx, tx, `SELECT task_id FROM task_sources WHERE event_id=?`, d.ref); err != nil {
					return err
				}
			}
			for _, id := range ids {
				if seen[id] {
					continue
				}
				seen[id] = true
				p, err := getTask(ctx, tx, id)
				if errors.Is(err, ErrNotFound) || (err == nil && p.State != TaskDone) {
					continue
				} else if err != nil {
					return err
				}
				src, err := taskSources(ctx, tx, id)
				if err != nil {
					return err
				}
				out = append(out, PastTask{ID: p.ID, Title: p.Title, Sources: src, Research: p.Research, Reply: p.Draft, DoneAt: p.UpdatedAt})
			}
		}
		return nil
	})
	return out, err
}
