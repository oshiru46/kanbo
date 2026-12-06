// Package store owns all persistent state: source events, tasks, jobs, traces and the activity log.
// Consistency rules (state transitions, idempotency, job leasing) live here, not in the model.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrBadState = errors.New("operation not allowed in the current state")
	ErrBadInput = errors.New("invalid input")
)

// Task states. Transitions are validated against allowedTransitions.
const (
	TaskTriaged          = "triaged"
	TaskRunning          = "running"
	TaskWaitingHuman     = "waiting_human"
	TaskAwaitingApproval = "awaiting_approval"
	// TaskAwaitingApproval: the secretary wrote a reply draft, and the human decides whether to accept it.
	// TaskTodo: the secretary's work is over, and what remains is for the human to do.
	TaskTodo   = "todo"
	TaskDone   = "done"
	TaskFailed = "failed"
)

// Event states.
const (
	EventReceived = "received"
	EventTask     = "task"
	EventNoTask   = "no_task"
	EventError    = "error"
)

const (
	JobTriage = "triage"
	JobWork   = "work"
)

var allowedTransitions = map[string][]string{
	TaskTriaged:          {TaskRunning},
	TaskRunning:          {TaskRunning, TaskTriaged, TaskWaitingHuman, TaskAwaitingApproval, TaskTodo, TaskDone, TaskFailed},
	TaskWaitingHuman:     {TaskTriaged},
	TaskAwaitingApproval: {TaskTriaged, TaskDone},
	TaskTodo:             {TaskTriaged, TaskDone},
	TaskFailed:           {TaskTriaged},
	// A finished task is reopened by a new instruction from the human, or by work on its branch.
	TaskDone: {TaskTriaged},
}

const schema = `
CREATE TABLE IF NOT EXISTS events (
  id TEXT PRIMARY KEY,
  channel TEXT NOT NULL,
  sender TEXT NOT NULL,
  body TEXT NOT NULL,
  state TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  task_id TEXT NOT NULL DEFAULT '',
  received_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS event_images (
  id TEXT PRIMARY KEY,
  event_id TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS event_images_event ON event_images(event_id);
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL,
  state TEXT NOT NULL,
  needs_reply INTEGER NOT NULL DEFAULT 0,
  research TEXT NOT NULL DEFAULT '',
  draft TEXT NOT NULL DEFAULT '',
  question TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS task_sources (
  task_id TEXT NOT NULL,
  event_id TEXT NOT NULL,
  PRIMARY KEY (task_id, event_id)
);
CREATE TABLE IF NOT EXISTS task_messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL,
  who TEXT NOT NULL,
  text TEXT NOT NULL,
  at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS approvals (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL,
  draft TEXT NOT NULL,
  at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  ref TEXT NOT NULL,
  state TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL,
  run_after INTEGER NOT NULL,
  lease_until INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS jobs_state ON jobs(state, run_after);
CREATE TABLE IF NOT EXISTS traces (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  event_id TEXT NOT NULL DEFAULT '',
  task_id TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  input TEXT NOT NULL DEFAULT '',
  output TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  cost_usd REAL NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS activity (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  at INTEGER NOT NULL,
  type TEXT NOT NULL,
  ref TEXT NOT NULL,
  text TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS steps (
  id TEXT PRIMARY KEY,
  task_id TEXT NOT NULL,
  rev INTEGER NOT NULL,
  seq INTEGER NOT NULL,
  kind TEXT NOT NULL,
  title TEXT NOT NULL,
  category TEXT NOT NULL DEFAULT '',
  instructions TEXT NOT NULL DEFAULT '',
  depends TEXT NOT NULL DEFAULT '[]',
  resource TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  result TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  started_at INTEGER NOT NULL DEFAULT 0,
  finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS steps_task ON steps(task_id, rev);
CREATE INDEX IF NOT EXISTS steps_resource ON steps(resource, state);
CREATE TABLE IF NOT EXISTS environments (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL,
  target TEXT NOT NULL DEFAULT '',
  agent TEXT NOT NULL DEFAULT '',
  workdirs TEXT NOT NULL DEFAULT '[]',
  max_parallel INTEGER NOT NULL DEFAULT 1,
  enabled INTEGER NOT NULL DEFAULT 1,
  is_default INTEGER NOT NULL DEFAULT 0,
  auto INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS routing_rules (
  id TEXT PRIMARY KEY,
  position INTEGER NOT NULL,
  name TEXT NOT NULL,
  path_prefix TEXT NOT NULL DEFAULT '',
  keywords TEXT NOT NULL DEFAULT '',
  environment_id TEXT NOT NULL,
  agent TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS step_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  step_id TEXT NOT NULL,
  at INTEGER NOT NULL,
  text TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS step_logs_step ON step_logs(step_id, id);
CREATE TABLE IF NOT EXISTS step_ops (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  step_id TEXT NOT NULL,
  command TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  output TEXT NOT NULL DEFAULT '',
  exit_code INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS step_ops_step ON step_ops(step_id, id);
CREATE TABLE IF NOT EXISTS projects (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  repo TEXT NOT NULL DEFAULT '',
  env_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS candidates (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  title TEXT NOT NULL,
  body TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  position INTEGER NOT NULL DEFAULT 0,
  event_id TEXT NOT NULL DEFAULT '',
  task_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS candidates_project ON candidates(project_id, position);
CREATE TABLE IF NOT EXISTS nav_order (
  item TEXT PRIMARY KEY,
  position INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS project_chat (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id TEXT NOT NULL,
  who TEXT NOT NULL,
  text TEXT NOT NULL,
  at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS project_chat_project ON project_chat(project_id, id);
CREATE TABLE IF NOT EXISTS step_questions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  step_id TEXT NOT NULL,
  question TEXT NOT NULL,
  options TEXT NOT NULL DEFAULT '[]',
  answer TEXT NOT NULL DEFAULT '',
  answered INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS step_questions_step ON step_questions(step_id, id);
CREATE TABLE IF NOT EXISTS memories (
  id TEXT PRIMARY KEY,
  text TEXT NOT NULL,
  origin TEXT NOT NULL,
  task_id TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS notifications (
  key TEXT PRIMARY KEY,
  task_id TEXT NOT NULL,
  at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS credentials (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL,
  backend TEXT NOT NULL,
  handle TEXT NOT NULL,
  public TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  uses INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS credential_uses (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  credential_id TEXT NOT NULL,
  credential_name TEXT NOT NULL,
  at INTEGER NOT NULL,
  purpose TEXT NOT NULL,
  ref TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS artifacts (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  title TEXT NOT NULL,
  task_id TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS artifacts_project ON artifacts(project_id, updated_at);
CREATE INDEX IF NOT EXISTS artifacts_task ON artifacts(task_id);
CREATE TABLE IF NOT EXISTS artifact_files (
  artifact_id TEXT NOT NULL,
  path TEXT NOT NULL,
  data BLOB NOT NULL,
  PRIMARY KEY (artifact_id, path)
);
CREATE TABLE IF NOT EXISTS project_repos (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  name TEXT NOT NULL,
  path TEXT NOT NULL,
  env_id TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  position INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS project_repos_project ON project_repos(project_id, position);
CREATE VIRTUAL TABLE IF NOT EXISTS search USING fts5(kind UNINDEXED, ref UNINDEXED, text);
`

// Columns added after the first release. CREATE TABLE IF NOT EXISTS does not alter existing tables.
var addedColumns = []struct{ table, column, ddl string }{
	{"events", "agent", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "agent", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "due", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "due_tentative", "INTEGER NOT NULL DEFAULT 0"},
	{"tasks", "due_reason", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "deadline", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "user_action", "INTEGER NOT NULL DEFAULT 0"},
	{"tasks", "question_options", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "summary", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "plan_rev", "INTEGER NOT NULL DEFAULT 0"},
	{"tasks", "category", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "round_sources", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "repo", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "env_id", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "env_note", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "agent", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "approved", "INTEGER NOT NULL DEFAULT 0"},
	{"steps", "branch", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "diff", "TEXT NOT NULL DEFAULT ''"},
	{"environments", "auto_run", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "allow_shell", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "push_repos", "TEXT NOT NULL DEFAULT '[]'"},
	{"environments", "release_push_repos", "TEXT NOT NULL DEFAULT '[]'"},
	{"environments", "manual_merge", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "auto_ops", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "after_merge", "TEXT NOT NULL DEFAULT '[]'"},
	{"environments", "before_merge", "TEXT NOT NULL DEFAULT '[]'"},
	{"steps", "landed", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "land_note", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "action", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "change", "TEXT NOT NULL DEFAULT ''"},
	{"environments", "host_work", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "herdr", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "step_minutes", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "guide_repos", "TEXT NOT NULL DEFAULT ''"},
	{"environments", "allow_web", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "native", "INTEGER NOT NULL DEFAULT 0"},
	{"environments", "home_branches", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "notes", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "merge_into", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "merge_from", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "merge_to", "TEXT NOT NULL DEFAULT ''"},
	{"steps", "resumes", "INTEGER NOT NULL DEFAULT 0"},
	{"steps", "checked_head", "TEXT NOT NULL DEFAULT ''"},
	{"projects", "kind", "TEXT NOT NULL DEFAULT 'other'"},
	{"tasks", "action_kind", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "action_buttons", "TEXT NOT NULL DEFAULT ''"},
	// The repository of the project a thing belongs to (project_repos.id); empty = the project as a whole.
	{"events", "repo_id", "TEXT NOT NULL DEFAULT ''"},
	{"tasks", "repo_id", "TEXT NOT NULL DEFAULT ''"},
	{"candidates", "repo_id", "TEXT NOT NULL DEFAULT ''"},
	{"project_chat", "repo_id", "TEXT NOT NULL DEFAULT ''"},
	{"artifacts", "repo_id", "TEXT NOT NULL DEFAULT ''"},
	// Git settings of Kanbo's own for the repository, as JSON (see gitconfig.go).
	{"project_repos", "git_config", "TEXT NOT NULL DEFAULT '[]'"},
}

func migrate(db *sql.DB) error {
	for _, c := range addedColumns {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.ddl); err != nil {
				return err
			}
		}
	}
	// Work without a reply draft used to wait for a confirmation that no longer exists (see SaveWorkResult):
	// what was still waiting for it when that changed goes where it would go today. Once: a task that gets
	// into that state later (its draft emptied by hand, say) is the human's to deal with, not moved unseen.
	const moved = "moved_unconfirmed"
	var was string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key=?`, moved).Scan(&was); errors.Is(err, sql.ErrNoRows) {
		if _, err := db.Exec(`UPDATE tasks SET state=CASE WHEN user_action<>0 OR due<>'' THEN ? ELSE ? END, updated_at=? WHERE state=? AND draft=''`,
			TaskTodo, TaskDone, nowMS(), TaskAwaitingApproval); err != nil {
			return err
		}
		if _, err := db.Exec(`INSERT INTO settings(key,value) VALUES(?,'1')`, moved); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return moveProjectRepos(db)
}

type Event struct {
	ID         string `json:"id"`
	Channel    string `json:"channel"`
	Sender     string `json:"from"`
	Body       string `json:"text"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	TaskID     string `json:"task_id"`
	ReceivedAt int64  `json:"received_at"`
	// Agent is the human's choice of agent ("provider" or "provider:model") for the resulting task; empty = default.
	Agent string `json:"agent"`
	// Images are the ids of the pictures attached to the message (see images.go).
	Images []string `json:"images"`
	// RepoID is the repository of a project the request was given in (see repos.go); empty = none.
	RepoID string `json:"repo_id"`
}

// The channel and sender the server gives a message the user typed in as their own request.
const (
	ChannelManual = "手動"
	SenderSelf    = "自分"
)

// SelfEntered reports whether the user wrote this message themselves, as opposed to text that arrived
// from someone else (even if the user pasted it in). Only self-entered text may drive tools such as web search.
func (e Event) SelfEntered() bool { return e.Channel == ChannelManual && e.Sender == SenderSelf }

type Task struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	State      string `json:"state"`
	NeedsReply bool   `json:"needs_reply"`
	// Summary is the secretary's short answer, the one thing shown by default; Research is the detail behind it.
	Summary  string `json:"summary"`
	Research string `json:"research"`
	Draft    string `json:"draft"`
	Question string `json:"question"`
	// QuestionOptions are short answers the secretary offers for its question, for one-click replies.
	QuestionOptions []string `json:"question_options"`
	LastError       string   `json:"last_error"`
	// Agent overrides the default work agent for this task; empty = default.
	Agent string `json:"agent"`
	// Due is the date (YYYY-MM-DD) to get the task done by; empty = none. While DueTentative is set it is the
	// secretary's proposal, which a later run may revise; once the human sets or confirms it, only the human changes it.
	// Deadline is the hard date the secretary found (Due usually leaves a margin before it); DueReason explains both.
	Due          string `json:"due"`
	DueTentative bool   `json:"due_tentative"`
	DueReason    string `json:"due_reason"`
	Deadline     string `json:"deadline"`
	// Category is the kind of work (see the engine's category list); PlanRev counts the rounds of AI work so far.
	Category string `json:"category"`
	PlanRev  int    `json:"plan_rev"`
	// UserAction: the secretary judged that something is left for the human to do after confirming the result.
	UserAction bool `json:"user_action"`
	// ActionKind is what the human is asked to do (one of the Action* kinds; empty = not said, shown as before).
	// ActionButtons are the secretary's own buttons, for when the kind's buttons do not say it; pressing one
	// sends its text to the secretary as an instruction.
	ActionKind    string   `json:"action_kind"`
	ActionButtons []string `json:"action_buttons"`
	// RepoID is the repository of a project the task is about, from the request it came from; empty = the
	// project as a whole, or no project.
	RepoID    string `json:"repo_id"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// What the human is asked to do once the secretary's work is over (Task.ActionKind). The screen decides the
// buttons for each kind in one table, so that they do not depend on how the secretary words things.
const (
	// ActionRetry: the secretary's work did not get through (a failed commit, say); the human sets things
	// right and has it done again.
	ActionRetry = "retry"
	// ActionDo: work of the human's own remains (pay, send, book); they finish the task once it is done.
	ActionDo = "do"
	// ActionChoose: the human picks one of several ways. Always asked as a question with options.
	ActionChoose = "choose"
	// ActionAck: the human only needs to read the result; the task is done.
	ActionAck = "ack"
)

type Message struct {
	Who  string `json:"who"`
	Text string `json:"text"`
	At   int64  `json:"at"`
}

type Trace struct {
	ID         int64   `json:"id"`
	Kind       string  `json:"kind"`
	EventID    string  `json:"event_id"`
	TaskID     string  `json:"task_id"`
	Model      string  `json:"model"`
	Input      string  `json:"input"`
	Output     string  `json:"output"`
	Error      string  `json:"error"`
	CostUSD    float64 `json:"cost_usd"`
	DurationMS int64   `json:"duration_ms"`
	At         int64   `json:"at"`
}

type Activity struct {
	At   int64  `json:"at"`
	Type string `json:"type"`
	Ref  string `json:"ref"`
	Text string `json:"text"`
}

type Job struct {
	ID          int64
	Kind        string
	Ref         string
	Attempts    int
	MaxAttempts int
}

type TaskDetail struct {
	Task     Task      `json:"task"`
	Sources  []Event   `json:"sources"`
	Messages []Message `json:"messages"`
	Traces   []Trace   `json:"traces"`
	// Memories are what the secretary noted for later while working on this task.
	Memories []Memory `json:"memories"`
	// Artifacts are the pages registered for the human to look at while working on this task.
	Artifacts []Artifact `json:"artifacts"`
}

type Store struct{ db *sql.DB }

type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has a single writer, and this keeps transactions strictly serialized.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	s := &Store{db: db}
	if err := s.rebuildSearch(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("build search index: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func nowMS() int64 { return time.Now().UnixMilli() }

func newID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func enqueue(ctx context.Context, q querier, kind, ref string, now int64) error {
	_, err := q.ExecContext(ctx, `INSERT INTO jobs(kind,ref,state,max_attempts,run_after,created_at) VALUES(?,?,'queued',3,?,?)`, kind, ref, now, now)
	return err
}

func logActivity(ctx context.Context, q querier, typ, ref, text string, now int64) error {
	_, err := q.ExecContext(ctx, `INSERT INTO activity(at,type,ref,text) VALUES(?,?,?,?)`, now, typ, ref, text)
	return err
}

// ---- events ----

const eventCols = `id,channel,sender,body,state,reason,task_id,received_at,agent,repo_id`

func scanEvent(row interface{ Scan(...any) error }) (Event, error) {
	var e Event
	err := row.Scan(&e.ID, &e.Channel, &e.Sender, &e.Body, &e.State, &e.Reason, &e.TaskID, &e.ReceivedAt, &e.Agent, &e.RepoID)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

func getEvent(ctx context.Context, q querier, id string) (Event, error) {
	e, err := scanEvent(q.QueryRowContext(ctx, `SELECT `+eventCols+` FROM events WHERE id=?`, id))
	if err != nil {
		return e, err
	}
	evs := []Event{e}
	err = fillImages(ctx, q, evs)
	return evs[0], err
}

func (s *Store) GetEvent(ctx context.Context, id string) (Event, error) {
	return getEvent(ctx, s.db, id)
}

// AddEvent stores an incoming message and queues its triage in one transaction.
// A repeated id is not processed again; the existing event is returned with dup=true.
func (s *Store) AddEvent(ctx context.Context, id, channel, sender, body, agent string) (ev Event, dup bool, err error) {
	return s.addEvent(ctx, id, channel, sender, body, agent, "")
}

// AddRepoEvent is AddEvent for a request given in one repository of a project: the task it becomes is
// that repository's.
func (s *Store) AddRepoEvent(ctx context.Context, channel, sender, body, agent, repoID string) (Event, error) {
	ev, _, err := s.addEvent(ctx, "", channel, sender, body, agent, repoID)
	return ev, err
}

func (s *Store) addEvent(ctx context.Context, id, channel, sender, body, agent, repoID string) (ev Event, dup bool, err error) {
	if id == "" {
		id = newID("ev")
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		now := nowMS()
		res, err := tx.ExecContext(ctx, `INSERT INTO events(id,channel,sender,body,state,received_at,agent,repo_id) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO NOTHING`,
			id, channel, sender, body, EventReceived, now, agent, repoID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			dup = true
			ev, err = getEvent(ctx, tx, id)
			return err
		}
		if err := enqueue(ctx, tx, JobTriage, id, now); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, "event_received", id, channel+" から受信", now); err != nil {
			return err
		}
		if ev, err = getEvent(ctx, tx, id); err != nil {
			return err
		}
		return indexEvent(ctx, tx, ev)
	})
	return ev, dup, err
}

// ResolveEventNoTask records that triage decided not to create a task. No-op unless the event is still untriaged.
func (s *Store) ResolveEventNoTask(ctx context.Context, eventID, reason string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE events SET state=?, reason=? WHERE id=? AND state=?`, EventNoTask, reason, eventID, EventReceived)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return logActivity(ctx, tx, "event_no_task", eventID, "タスク化しないと判定", nowMS())
	})
}

// MarkEventError records that triage failed permanently, so a human can decide.
func (s *Store) MarkEventError(ctx context.Context, eventID, msg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE events SET state=?, reason=? WHERE id=? AND state=?`, EventError, msg, eventID, EventReceived)
	return err
}

func createTask(ctx context.Context, tx *sql.Tx, ev Event, title string, needsReply bool, reason, activityText string) (Task, error) {
	now := nowMS()
	t := Task{ID: newID("task"), Title: title, State: TaskTriaged, NeedsReply: needsReply, CreatedAt: now, UpdatedAt: now, Agent: ev.Agent, RepoID: ev.RepoID}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tasks(id,title,state,needs_reply,created_at,updated_at,agent,repo_id) VALUES(?,?,?,?,?,?,?,?)`,
		t.ID, t.Title, t.State, t.NeedsReply, now, now, t.Agent, t.RepoID); err != nil {
		return t, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_sources(task_id,event_id) VALUES(?,?)`, t.ID, ev.ID); err != nil {
		return t, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events SET state=?, reason=?, task_id=? WHERE id=?`, EventTask, reason, t.ID, ev.ID); err != nil {
		return t, err
	}
	if err := enqueue(ctx, tx, JobWork, t.ID, now); err != nil {
		return t, err
	}
	if err := indexTask(ctx, tx, t.ID); err != nil {
		return t, err
	}
	return t, logActivity(ctx, tx, "task_created", t.ID, activityText+"："+title, now)
}

// CreateTaskFromEvent turns an untriaged event into a task and queues the work job.
// If the event was already triaged it does nothing and returns created=false.
func (s *Store) CreateTaskFromEvent(ctx context.Context, eventID, title string, needsReply bool, reason string) (t Task, created bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		ev, err := getEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if ev.State != EventReceived {
			return nil
		}
		t, err = createTask(ctx, tx, ev, title, needsReply, reason, "タスク化")
		created = err == nil
		return err
	})
	return t, created, err
}

// PromoteEvent is the human override: an event the secretary did not turn into a task becomes one.
func (s *Store) PromoteEvent(ctx context.Context, eventID string) (t Task, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		ev, err := getEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if ev.State != EventNoTask && ev.State != EventError {
			return ErrBadState
		}
		t, err = createTask(ctx, tx, ev, TitleFrom(ev.Body), true, "人間がタスク化を指示（秘書の判定："+ev.Reason+"）", "人間の指示でタスク化")
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO traces(kind,event_id,task_id,output,at) VALUES('human_override',?,?,?,?)`,
			ev.ID, t.ID, "秘書の判定「タスク化しない」を人間が上書きした。元の理由："+ev.Reason, nowMS())
		return err
	})
	return t, err
}

// TitleFrom makes a task title out of a message body, for tasks created without the secretary naming them.
func TitleFrom(body string) string {
	title := []rune(strings.Join(strings.Fields(body), " "))
	if len(title) > 40 {
		title = append(title[:40], '…')
	}
	return string(title)
}

func (s *Store) ListEvents(ctx context.Context, limit int) ([]Event, error) {
	return listEvents(ctx, s.db, limit)
}

// listEvents returns the newest events first; a negative limit means all of them.
func listEvents(ctx context.Context, q querier, limit int) ([]Event, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+eventCols+` FROM events ORDER BY received_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, fillImages(ctx, q, out)
}

// ---- tasks ----

const taskCols = `id,title,state,needs_reply,research,draft,question,last_error,created_at,updated_at,agent,due,due_tentative,due_reason,deadline,user_action,question_options,summary,category,plan_rev,action_kind,action_buttons,repo_id`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var options, buttons string
	err := row.Scan(&t.ID, &t.Title, &t.State, &t.NeedsReply, &t.Research, &t.Draft, &t.Question, &t.LastError, &t.CreatedAt, &t.UpdatedAt, &t.Agent,
		&t.Due, &t.DueTentative, &t.DueReason, &t.Deadline, &t.UserAction, &options, &t.Summary, &t.Category, &t.PlanRev, &t.ActionKind, &buttons, &t.RepoID)
	t.QuestionOptions, t.ActionButtons = []string{}, []string{}
	if options != "" {
		json.Unmarshal([]byte(options), &t.QuestionOptions)
	}
	if buttons != "" {
		json.Unmarshal([]byte(buttons), &t.ActionButtons)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

func getTask(ctx context.Context, q querier, id string) (Task, error) {
	return scanTask(q.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, id))
}

func (s *Store) GetTask(ctx context.Context, id string) (Task, error) { return getTask(ctx, s.db, id) }

// transition moves a task to a new state if the transition table allows it.
func transition(ctx context.Context, tx *sql.Tx, id, to string) (Task, error) {
	t, err := getTask(ctx, tx, id)
	if err != nil {
		return t, err
	}
	ok := false
	for _, s := range allowedTransitions[t.State] {
		if s == to {
			ok = true
		}
	}
	if !ok {
		return t, fmt.Errorf("%w: %s -> %s", ErrBadState, t.State, to)
	}
	now := nowMS()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?, updated_at=? WHERE id=?`, to, now, id); err != nil {
		return t, err
	}
	t.State, t.UpdatedAt = to, now
	return t, nil
}

// StartTask marks a task as running. It is allowed from running too, so a retried job can continue.
func (s *Store) StartTask(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := transition(ctx, tx, id, TaskRunning)
		return err
	})
}

// WorkResult is what the secretary produced for a task.
type WorkResult struct {
	Category string
	Title    string
	Summary  string
	Research string
	Draft    string
	Question string
	// Options are short answers offered for Question.
	Options []string
	// Due, Deadline (YYYY-MM-DD or empty) and DueReason are the secretary's proposal for the task's dates.
	Due        string
	Deadline   string
	DueReason  string
	UserAction bool
	// ActionKind (one of the Action* kinds, or empty) and the secretary's own buttons: see Task.
	ActionKind    string
	ActionButtons []string
}

// SaveWorkResult stores the secretary's output and hands the task to the human:
// waiting_human when there is a question, awaiting_approval when there is a reply draft to accept.
// With neither there is nothing for the human to decide: the task is done (a later instruction reopens it),
// or a to-do when the secretary says work of the human's own remains or offers its own buttons. Work that
// has to be done again (ActionRetry) is a to-do even with a draft.
// basedOn lists the source events the work read. If the task's sources changed in the meantime
// (a message was added or split off), the result is kept as a previous result and the work is queued again.
// A non-empty Title replaces the task's title, so it follows the task as messages are added.
func (s *Store) SaveWorkResult(ctx context.Context, id string, r WorkResult, basedOn []string) error {
	research, draft, question := r.Research, r.Draft, r.Question
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if r.Title != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET title=? WHERE id=?`, r.Title, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET user_action=? WHERE id=?`, r.UserAction, id); err != nil {
			return err
		}
		if r.Category != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET category=? WHERE id=?`, r.Category, id); err != nil {
				return err
			}
			// The step that answered directly was created before the category was known.
			if _, err := tx.ExecContext(ctx, `UPDATE steps SET category=? WHERE task_id=? AND category=''`, r.Category, id); err != nil {
				return err
			}
		}
		// A date the human set or confirmed is the human's: the secretary's proposal only fills an empty or tentative one.
		if r.Due != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET due=?, deadline=?, due_reason=?, due_tentative=1 WHERE id=? AND (due='' OR due_tentative=1)`,
				r.Due, r.Deadline, r.DueReason, id); err != nil {
				return err
			}
		}
		current, err := queryStrings(ctx, tx, `SELECT event_id FROM task_sources WHERE task_id=? ORDER BY event_id`, id)
		if err != nil {
			return err
		}
		// A task with a date is not closed unseen: reminders stop at a finished task, and whether the date
		// is met is the human's to say.
		var due string
		if err := tx.QueryRowContext(ctx, `SELECT due FROM tasks WHERE id=?`, id).Scan(&due); err != nil {
			return err
		}
		stale := !slices.Equal(current, slices.Sorted(slices.Values(basedOn)))
		to := TaskAwaitingApproval
		if stale {
			to, question = TaskTriaged, ""
		} else if question != "" {
			to = TaskWaitingHuman
		} else if r.ActionKind == ActionRetry {
			// Work that did not get through waits to be done again, also when a reply was drafted: approving
			// that would close the task with the work undone, and the approval screen has no "やり直す".
			to = TaskTodo
		} else if draft == "" && (r.UserAction || r.ActionKind == ActionDo || len(r.ActionButtons) > 0 || due != "") {
			// The secretary's own buttons are something to press: a task offering them is not closed unseen.
			to = TaskTodo
		} else if draft == "" {
			to = TaskDone
		}
		if _, err := transition(ctx, tx, id, to); err != nil {
			return err
		}
		now := nowMS()
		options := ""
		if question != "" && len(r.Options) > 0 {
			b, _ := json.Marshal(r.Options)
			options = string(b)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET summary=?, research=?, draft=?, question=?, question_options=?, last_error='' WHERE id=?`, r.Summary, research, draft, question, options, id); err != nil {
			return err
		}
		// The secretary's own buttons stand beside a to-do's; a question has its options instead.
		buttons := ""
		if to == TaskTodo && len(r.ActionButtons) > 0 {
			b, _ := json.Marshal(r.ActionButtons)
			buttons = string(b)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET action_kind=?, action_buttons=? WHERE id=?`, r.ActionKind, buttons, id); err != nil {
			return err
		}
		if err := indexTask(ctx, tx, id); err != nil {
			return err
		}
		if stale {
			if err := enqueue(ctx, tx, JobWork, id, now); err != nil {
				return err
			}
			return logActivity(ctx, tx, "task_requeued", id, "作業中に元のメッセージが変わったため再実行", now)
		}
		text := "確認待ちになりました"
		switch to {
		case TaskDone:
			text = "完了しました"
		case TaskTodo:
			text = "秘書の作業が終わりました。あなたの作業が残っています"
		}
		if question != "" {
			text = "秘書から質問があります"
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_messages(task_id,who,text,at) VALUES(?,?,?,?)`, id, "secretary", question, now); err != nil {
				return err
			}
		}
		return logActivity(ctx, tx, "task_"+to, id, text, now)
	})
}

// MarkTaskFailed records a permanent work failure. The human can re-queue it with ReplyToTask.
func (s *Store) MarkTaskFailed(ctx context.Context, id, msg string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := transition(ctx, tx, id, TaskFailed); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET last_error=? WHERE id=?`, msg, id); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_failed", id, "実行に失敗しました", nowMS())
	})
}

// ReplyToTask records a human answer or revision request and queues the work again.
// A non-nil agent changes which agent handles the task from now on (empty string = back to the default).
func (s *Store) ReplyToTask(ctx context.Context, id, text string, agent *string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := transition(ctx, tx, id, TaskTriaged); err != nil {
			return err
		}
		now := nowMS()
		if text != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_messages(task_id,who,text,at) VALUES(?,?,?,?)`, id, "human", text, now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET question='', question_options='' WHERE id=?`, id); err != nil {
			return err
		}
		if agent != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET agent=? WHERE id=?`, *agent, id); err != nil {
				return err
			}
		}
		if err := enqueue(ctx, tx, JobWork, id, now); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_requeued", id, "人間の指示で再実行", now)
	})
}

// ApproveTask records that the human accepted the secretary's reply draft, as finally edited, and finishes
// the task. Nothing is sent anywhere.
func (s *Store) ApproveTask(ctx context.Context, id, draft string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.State != TaskAwaitingApproval {
			return fmt.Errorf("%w: only a reply draft waiting for approval can be approved (state %s)", ErrBadState, t.State)
		}
		if _, err := transition(ctx, tx, id, TaskDone); err != nil {
			return err
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET draft=? WHERE id=?`, draft, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO approvals(task_id,draft,at) VALUES(?,?,?)`, id, draft, now); err != nil {
			return err
		}
		if err := indexTask(ctx, tx, id); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_approved", id, "人間が承認しました", now)
	})
}

// CompleteTask marks a to-do the human has finished as done.
func (s *Store) CompleteTask(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.State != TaskTodo {
			return fmt.Errorf("%w: only a to-do can be completed this way (state %s)", ErrBadState, t.State)
		}
		if _, err := transition(ctx, tx, id, TaskDone); err != nil {
			return err
		}
		return logActivity(ctx, tx, "task_done", id, "人間が完了にしました", nowMS())
	})
}

// SetDue is the human setting, confirming (same date) or clearing (empty) the task's date.
// From then on the secretary no longer revises it, unless it was cleared.
func (s *Store) SetDue(ctx context.Context, id, due string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, id)
		if err != nil {
			return err
		}
		if due != "" {
			if _, err := time.Parse(time.DateOnly, due); err != nil {
				return fmt.Errorf("%w: due must be YYYY-MM-DD", ErrBadInput)
			}
		}
		now := nowMS()
		reason := t.DueReason
		if due != t.Due {
			reason = "" // the secretary's explanation was for its own date
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET due=?, due_tentative=0, due_reason=?, updated_at=? WHERE id=?`, due, reason, now, id); err != nil {
			return err
		}
		text := "人間が期限を " + due + " にしました"
		if due == "" {
			text = "人間が期限を外しました"
		}
		return logActivity(ctx, tx, "task_due", id, text, now)
	})
}

func (s *Store) ListTasks(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetTaskDetail(ctx context.Context, id string) (TaskDetail, error) {
	d := TaskDetail{Sources: []Event{}, Messages: []Message{}, Traces: []Trace{}}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if d.Task, err = getTask(ctx, tx, id); err != nil {
			return err
		}
		if d.Sources, err = taskSources(ctx, tx, id); err != nil {
			return err
		}
		if d.Memories, err = taskMemories(ctx, tx, id); err != nil {
			return err
		}
		if d.Artifacts, err = taskArtifacts(ctx, tx, id); err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `SELECT who,text,at FROM task_messages WHERE task_id=? ORDER BY id`, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var m Message
			if err := rows.Scan(&m.Who, &m.Text, &m.At); err != nil {
				rows.Close()
				return err
			}
			d.Messages = append(d.Messages, m)
		}
		rows.Close()

		rows, err = tx.QueryContext(ctx, `SELECT id,kind,event_id,task_id,model,input,output,error,cost_usd,duration_ms,at FROM traces
			WHERE task_id=?1 OR event_id IN (SELECT event_id FROM task_sources WHERE task_id=?1) ORDER BY id`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t Trace
			if err := rows.Scan(&t.ID, &t.Kind, &t.EventID, &t.TaskID, &t.Model, &t.Input, &t.Output, &t.Error, &t.CostUSD, &t.DurationMS, &t.At); err != nil {
				return err
			}
			d.Traces = append(d.Traces, t)
		}
		return rows.Err()
	})
	return d, err
}

// ---- settings ----

// Setting keys for the default agents ("provider" or "provider:model").
const (
	SettingTriageAgent = "triage_agent"
	SettingWorkAgent   = "work_agent"
)

// GetSetting returns the stored value, or "" when the key has never been set.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---- traces and activity ----

func (s *Store) AddTrace(ctx context.Context, t Trace) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO traces(kind,event_id,task_id,model,input,output,error,cost_usd,duration_ms,at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		t.Kind, t.EventID, t.TaskID, t.Model, t.Input, t.Output, t.Error, t.CostUSD, t.DurationMS, nowMS())
	return err
}

func (s *Store) ListActivity(ctx context.Context, limit int) ([]Activity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at,type,ref,text FROM activity ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.At, &a.Type, &a.Ref, &a.Text); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- jobs ----

// ClaimJob leases the oldest runnable job: a queued one that is due, or a running one whose lease expired
// (its worker died). Returns nil when there is nothing to do.
//
// A step that names a resource is not claimed while another step holding the same resource is running: the
// resource works as a mutex, taken here by marking the step as running, and given back when the step finishes.
// In the same way a step routed to an execution environment waits while that environment already has as many
// running steps as it allows.
func (s *Store) ClaimJob(ctx context.Context, now time.Time, lease time.Duration) (*Job, error) {
	n := now.UnixMilli()
	var j *Job
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var c Job
		err := tx.QueryRowContext(ctx, `UPDATE jobs SET state='running', attempts=attempts+1, lease_until=?1
			WHERE id=(SELECT j.id FROM jobs j WHERE ((j.state='queued' AND j.run_after<=?2) OR (j.state='running' AND j.lease_until<?2))
				AND NOT (j.kind='step' AND EXISTS (SELECT 1 FROM steps mine JOIN steps other
					ON other.resource=mine.resource AND other.id<>mine.id AND other.state='running'
					WHERE mine.id=j.ref AND mine.resource<>''))
				AND NOT (j.kind='step' AND EXISTS (SELECT 1 FROM steps mine JOIN environments e ON e.id=mine.env_id
					WHERE mine.id=j.ref AND (SELECT COUNT(*) FROM steps other WHERE other.env_id=mine.env_id
						AND other.id<>mine.id AND other.state='running') >= e.max_parallel))
				ORDER BY j.id LIMIT 1)
			RETURNING id,kind,ref,attempts,max_attempts`, n+lease.Milliseconds(), n).Scan(&c.ID, &c.Kind, &c.Ref, &c.Attempts, &c.MaxAttempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		j = &c
		if c.Kind != JobStep {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE steps SET state=?, started_at=? WHERE id=? AND state=?`, StepRunning, n, c.Ref, StepQueued)
		return err
	})
	return j, err
}

func (s *Store) CompleteJob(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state='done', last_error='' WHERE id=?`, id)
	return err
}

// FailJob re-queues the job with backoff, or marks it failed once attempts are used up (final=true).
func (s *Store) FailJob(ctx context.Context, id int64, msg string, now time.Time) (final bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var attempts, max int
		if err := tx.QueryRowContext(ctx, `SELECT attempts,max_attempts FROM jobs WHERE id=?`, id).Scan(&attempts, &max); err != nil {
			return err
		}
		if attempts >= max {
			final = true
			_, err := tx.ExecContext(ctx, `UPDATE jobs SET state='failed', last_error=? WHERE id=?`, msg, id)
			return err
		}
		backoff := time.Duration(1<<attempts) * 2 * time.Second
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET state='queued', last_error=?, run_after=? WHERE id=?`, msg, now.Add(backoff).UnixMilli(), id)
		return err
	})
	return final, err
}

// ReleaseJob returns a claimed job to the queue without counting the attempt (used on shutdown).
func (s *Store) ReleaseJob(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state='queued', attempts=MAX(attempts-1,0), lease_until=0 WHERE id=?`, id)
	return err
}
