package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Projects and their candidates. A project is something the user keeps working on, named so that a request
// need not spell out where its repository is. Its candidates are things that might be done there one day:
// unlike tasks they have no date, nobody works on them and nothing reminds of them. A candidate becomes a
// task when the user decides to start it, and is done when that task is.

type Project struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Repo is where the project's repository is, as a path in the environment; empty when it has none.
	Repo string `json:"repo"`
	// EnvID is the environment the project's coding steps run in; empty leaves that to the rules.
	EnvID string `json:"environment_id"`
	// Kind is how the project's work is done (see ProjectKinds); it decides which tabs and panels the screen shows.
	Kind      string `json:"kind"`
	CreatedAt int64  `json:"created_at"`
	// Repos are the project's repositories, the first being the one Repo and EnvID tell (see repos.go).
	// Ignored when the project is saved: they are changed one by one.
	Repos      []Repo      `json:"repos"`
	Candidates []Candidate `json:"candidates"`
}

// The states of a candidate. Started and done are not stored: they follow from the task it was started as.
const (
	CandidateOpen    = "open"
	CandidateDropped = "dropped" // the user decided against it; kept so that it is not proposed again
	CandidateStarted = "started"
	CandidateDone    = "done"
)

type Candidate struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Position  int    `json:"position"`
	// TaskID is the task the candidate was started as; empty while it is only a candidate, or while the
	// request that starts it has not become a task yet.
	TaskID string `json:"task_id"`
	// TaskState is the current state of that task ("" when there is none, or it is gone); the screen shows it
	// the way the task screen does.
	TaskState string `json:"task_state"`
	// RepoID is the repository of the project the candidate is about; empty = the project as a whole.
	RepoID    string `json:"repo_id"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

const (
	maxCandidateTitle = 120
	MaxCandidateBody  = 4000
)

// The task of a candidate is the one it was linked to, or the one its starting request became. A candidate
// whose task was done is done; one with a task, or with a request on its way, is started.
const candidateQuery = `SELECT c.id, c.project_id, c.title, c.body, c.position, c.created_at, c.updated_at, c.state, c.event_id,
	COALESCE(NULLIF(c.task_id,''), (SELECT e.task_id FROM events e WHERE e.id=c.event_id), '') AS task,
	COALESCE((SELECT t.state FROM tasks t WHERE t.id=COALESCE(NULLIF(c.task_id,''), (SELECT e.task_id FROM events e WHERE e.id=c.event_id))), '') AS task_state,
	COALESCE((SELECT e.state FROM events e WHERE e.id=c.event_id), '') AS event_state, c.repo_id
	FROM candidates c`

func scanCandidates(rows *sql.Rows) ([]Candidate, error) {
	defer rows.Close()
	out := []Candidate{}
	for rows.Next() {
		var c Candidate
		var stored, eventID, taskState, eventState string
		if err := rows.Scan(&c.ID, &c.ProjectID, &c.Title, &c.Body, &c.Position, &c.CreatedAt, &c.UpdatedAt, &stored, &eventID, &c.TaskID, &taskState, &eventState, &c.RepoID); err != nil {
			return nil, err
		}
		c.TaskState = taskState
		switch {
		case stored == CandidateDropped:
			c.State = CandidateDropped
		case taskState == TaskDone:
			c.State = CandidateDone
		case taskState != "", eventState == EventReceived:
			c.State = CandidateStarted // a task, or a request that is about to become one
		default:
			c.State = CandidateOpen // never started, or its request came to nothing
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func listCandidates(ctx context.Context, q querier, projectID string) ([]Candidate, error) {
	rows, err := q.QueryContext(ctx, candidateQuery+` WHERE c.project_id=? ORDER BY c.position, c.created_at`, projectID)
	if err != nil {
		return nil, err
	}
	return scanCandidates(rows)
}

func getCandidate(ctx context.Context, q querier, id string) (Candidate, error) {
	rows, err := q.QueryContext(ctx, candidateQuery+` WHERE c.id=?`, id)
	if err != nil {
		return Candidate{}, err
	}
	cs, err := scanCandidates(rows)
	if err != nil {
		return Candidate{}, err
	}
	if len(cs) == 0 {
		return Candidate{}, ErrNotFound
	}
	return cs[0], nil
}

// ListProjects returns the projects by name, each with its candidates in the user's order.
func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	out := []Project{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,name,description,repo,env_id,kind,created_at FROM projects ORDER BY name COLLATE NOCASE, created_at`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p Project
			if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.Repo, &p.EnvID, &p.Kind, &p.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			out = append(out, p)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range out {
			if out[i].Candidates, err = listCandidates(ctx, tx, out[i].ID); err != nil {
				return err
			}
			if out[i].Repos, err = listRepos(ctx, tx, out[i].ID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// SaveProject creates the project (empty ID) or updates it. Names are unique, whatever their case, so that
// a request can name a project.
func (s *Store) SaveProject(ctx context.Context, p Project) (Project, error) {
	p.Name, p.Description, p.Repo, p.EnvID = strings.TrimSpace(p.Name), strings.TrimSpace(p.Description), strings.TrimSpace(p.Repo), strings.TrimSpace(p.EnvID)
	p.Kind = strings.TrimSpace(p.Kind)
	switch {
	case p.Kind != "" && !validProjectKind(p.Kind):
		return p, fmt.Errorf("%w: unknown kind of project", ErrBadInput)
	case p.Name == "" || len([]rune(p.Name)) > 60:
		return p, fmt.Errorf("%w: a project needs a name of at most 60 characters", ErrBadInput)
	case len([]rune(p.Description)) > 2000:
		return p, fmt.Errorf("%w: the description is too long", ErrBadInput)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var other string
		err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE name=? COLLATE NOCASE AND id<>?`, p.Name, p.ID).Scan(&other)
		if err == nil {
			return fmt.Errorf("%w: there is a project of that name already", ErrBadInput)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := checkEnv(ctx, tx, p.EnvID); err != nil {
			return err
		}
		if p.ID == "" {
			if p.Kind == "" {
				p.Kind = KindOther
			}
			p.ID, p.CreatedAt = newID("proj"), nowMS()
			if _, err := tx.ExecContext(ctx, `INSERT INTO projects(id,name,description,repo,env_id,kind,created_at) VALUES(?,?,?,?,?,?,?)`, p.ID, p.Name, p.Description, p.Repo, p.EnvID, p.Kind, p.CreatedAt); err != nil {
				return err
			}
			p.Candidates = []Candidate{}
			if err := setMainRepo(ctx, tx, p.ID, p.Repo, p.EnvID); err != nil {
				return err
			}
			p.Repos, err = listRepos(ctx, tx, p.ID)
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE projects SET name=?, description=?, repo=?, env_id=?, kind=COALESCE(NULLIF(?,''),kind) WHERE id=?`, p.Name, p.Description, p.Repo, p.EnvID, p.Kind, p.ID) // no kind in the update (an older client): keep it
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if err := setMainRepo(ctx, tx, p.ID, p.Repo, p.EnvID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT created_at, kind, repo, env_id FROM projects WHERE id=?`, p.ID).Scan(&p.CreatedAt, &p.Kind, &p.Repo, &p.EnvID); err != nil {
			return err
		}
		if p.Repos, err = listRepos(ctx, tx, p.ID); err != nil {
			return err
		}
		p.Candidates, err = listCandidates(ctx, tx, p.ID)
		return err
	})
	return p, err
}

// DeleteProject removes a project, its repositories, candidates and artifacts. Tasks started from them stay.
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM project_chat WHERE project_id=?`, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM artifact_files WHERE artifact_id IN (SELECT id FROM artifacts WHERE project_id=?)`, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM artifacts WHERE project_id=?`, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM nav_order WHERE item=?`, NavProject+id); err != nil {
			return err
		}
		// Tasks and requests stay, no longer of any repository.
		for _, table := range []string{"tasks", "events"} {
			if _, err = tx.ExecContext(ctx, `UPDATE `+table+` SET repo_id='' WHERE repo_id IN (SELECT id FROM project_repos WHERE project_id=?)`, id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM project_repos WHERE project_id=?`, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM candidates WHERE project_id=?`, id)
		return err
	})
}

func cleanCandidate(title, body string) (string, string, error) {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	switch {
	case title == "" || len([]rune(title)) > maxCandidateTitle:
		return "", "", fmt.Errorf("%w: a candidate needs a title of at most %d characters", ErrBadInput, maxCandidateTitle)
	case len([]rune(body)) > MaxCandidateBody:
		return "", "", fmt.Errorf("%w: the candidate's text is too long", ErrBadInput)
	}
	return title, body, nil
}

// AddCandidate puts a candidate at the end of the project's list. A candidate of the same title that is
// already there is returned as it is (added false): asking twice must not list it twice.
func (s *Store) AddCandidate(ctx context.Context, projectID, title, body string) (c Candidate, added bool, err error) {
	return s.AddRepoCandidate(ctx, projectID, "", title, body)
}

// AddRepoCandidate is AddCandidate for one repository of the project (repoID; "" = the project as a whole).
func (s *Store) AddRepoCandidate(ctx context.Context, projectID, repoID, title, body string) (c Candidate, added bool, err error) {
	if title, body, err = cleanCandidate(title, body); err != nil {
		return c, false, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if err := projectExists(ctx, tx, projectID); err != nil {
			return err
		}
		if err := checkRepo(ctx, tx, projectID, repoID); err != nil {
			return err
		}
		var id string
		switch err := tx.QueryRowContext(ctx, `SELECT id FROM candidates WHERE project_id=? AND title=? COLLATE NOCASE`, projectID, title).Scan(&id); {
		case err == nil:
			c, err = getCandidate(ctx, tx, id)
			return err
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		id, now := newID("cand"), nowMS()
		if _, err := tx.ExecContext(ctx, `INSERT INTO candidates(id,project_id,title,body,state,position,created_at,updated_at,repo_id)
			VALUES(?,?,?,?,?,(SELECT COALESCE(MAX(position),0)+1 FROM candidates WHERE project_id=?),?,?,?)`, id, projectID, title, body, CandidateOpen, projectID, now, now, repoID); err != nil {
			return err
		}
		added = true
		c, err = getCandidate(ctx, tx, id)
		return err
	})
	return c, added, err
}

// UpdateCandidate changes a candidate's text, and drops it or takes it back (state CandidateDropped or
// CandidateOpen; anything else leaves the state as it is).
func (s *Store) UpdateCandidate(ctx context.Context, id, title, body, state string) (c Candidate, err error) {
	if title, body, err = cleanCandidate(title, body); err != nil {
		return c, err
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		cur, err := getCandidate(ctx, tx, id)
		if err != nil {
			return err
		}
		stored := CandidateOpen
		if cur.State == CandidateDropped {
			stored = CandidateDropped
		}
		if state == CandidateOpen || state == CandidateDropped {
			stored = state
		}
		if _, err := tx.ExecContext(ctx, `UPDATE candidates SET title=?, body=?, state=?, updated_at=? WHERE id=?`, title, body, stored, nowMS(), id); err != nil {
			return err
		}
		c, err = getCandidate(ctx, tx, id)
		return err
	})
	return c, err
}

func (s *Store) DeleteCandidate(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM candidates WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MoveCandidate swaps a candidate with its neighbour in the project's order.
func (s *Store) MoveCandidate(ctx context.Context, id string, up bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		c, err := getCandidate(ctx, tx, id)
		if err != nil {
			return err
		}
		all, err := listCandidates(ctx, tx, c.ProjectID)
		if err != nil {
			return err
		}
		for i := range all {
			j := i + 1
			if up {
				j = i - 1
			}
			if all[i].ID != id || j < 0 || j >= len(all) {
				continue
			}
			all[i], all[j] = all[j], all[i]
			// Renumber all of them: positions may have gaps or ties from earlier deletions.
			for n, x := range all {
				if _, err := tx.ExecContext(ctx, `UPDATE candidates SET position=? WHERE id=?`, n+1, x.ID); err != nil {
					return err
				}
			}
			return nil
		}
		return nil
	})
}

// StartCandidate records what a candidate was started as: the request that asks for it (eventID), or the
// task that does it (taskID). Only a candidate that is not being worked on can be started.
func (s *Store) StartCandidate(ctx context.Context, id, eventID, taskID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		c, err := getCandidate(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.State == CandidateDone || c.State == CandidateStarted && (taskID == "" || c.TaskID != taskID) {
			return fmt.Errorf("%w: the candidate was started already", ErrBadState)
		}
		_, err = tx.ExecContext(ctx, `UPDATE candidates SET state=?, event_id=?, task_id=?, updated_at=? WHERE id=?`, CandidateOpen, eventID, taskID, nowMS(), id)
		return err
	})
}

// ListCandidates returns a project's candidates in the user's order, narrowed to one repository by f.
func (s *Store) ListCandidates(ctx context.Context, projectID string, f RepoFilter) ([]Candidate, error) {
	if err := projectExists(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	cond, args := f.where("c.repo_id")
	rows, err := s.db.QueryContext(ctx, candidateQuery+` WHERE c.project_id=?`+cond+` ORDER BY c.position, c.created_at`, append([]any{projectID}, args...)...)
	if err != nil {
		return nil, err
	}
	return scanCandidates(rows)
}

// SetCandidateRepo moves a candidate to one repository of its project ("" = the project as a whole).
func (s *Store) SetCandidateRepo(ctx context.Context, id, repoID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		c, err := getCandidate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := checkRepo(ctx, tx, c.ProjectID, repoID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE candidates SET repo_id=?, updated_at=? WHERE id=?`, repoID, nowMS(), id)
		return err
	})
}

// GetCandidate returns one candidate.
func (s *Store) GetCandidate(ctx context.Context, id string) (Candidate, error) {
	return getCandidate(ctx, s.db, id)
}

// GetProject returns one project with its candidates.
func (s *Store) GetProject(ctx context.Context, id string) (Project, error) {
	ps, err := s.ListProjects(ctx)
	if err != nil {
		return Project{}, err
	}
	for _, p := range ps {
		if p.ID == id {
			return p, nil
		}
	}
	return Project{}, ErrNotFound
}
