package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
)

// The repositories of a project. A project that spans several repositories (a product made of ten of them,
// say) lists each as a sub-project of its own: where it is, which environment its work runs in, and a word
// on what it is. Candidates, chat messages, tasks and artifacts can then say which repository they are
// about (repo_id); an empty repo_id means the project as a whole.
//
// The project's own repo and env_id columns are those of its first repository, kept so for what still reads
// a project as having one repository (the secretary's view, the routing of steps, older screens).

type Repo struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	// Name is how the repository is called in the project (by default the last part of its path); unique in
	// the project, whatever the case, so that a request can name it.
	Name string `json:"name"`
	// Path is where the repository is, as a path in its environment.
	Path string `json:"path"`
	// EnvID is the environment the repository's coding steps run in; empty leaves that to the rules.
	EnvID       string `json:"environment_id"`
	Description string `json:"description"`
	Position    int    `json:"position"`
	CreatedAt   int64  `json:"created_at"`
	// GitConfig are git settings of Kanbo's own for the repository, on top of its own (see gitconfig.go).
	// Ignored when the repository is saved: SetRepoGitConfig changes them.
	GitConfig []GitSetting `json:"git_config"`
}

const (
	maxRepoName = 60
	maxRepoPath = 500
	maxRepoDesc = 2000
)

// RepoFilter narrows a project's list to one repository. With All set nothing is left out; otherwise only
// what belongs to ID is listed, and an empty ID means what belongs to the project as a whole.
type RepoFilter struct {
	All bool
	ID  string
}

// AllRepos lists everything of a project, whatever repository it belongs to.
var AllRepos = RepoFilter{All: true}

// OnlyRepo lists what belongs to one repository ("" = to the project as a whole).
func OnlyRepo(id string) RepoFilter { return RepoFilter{ID: id} }

// where returns the condition (starting with " AND ") on the column holding the repository, or nothing.
func (f RepoFilter) where(col string) (string, []any) {
	if f.All {
		return "", nil
	}
	return " AND " + col + "=?", []any{f.ID}
}

func (f RepoFilter) keeps(repoID string) bool { return f.All || f.ID == repoID }

// repoCols are the columns a repository is written with; repoSelect those it is read with. Its git settings
// are changed on their own (see gitconfig.go), so that saving the rest never touches them.
const (
	repoCols   = `id,project_id,name,path,env_id,description,position,created_at`
	repoSelect = repoCols + `,git_config`
)

func scanRepos(rows *sql.Rows) ([]Repo, error) {
	defer rows.Close()
	out := []Repo{}
	for rows.Next() {
		var r Repo
		var git string
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Name, &r.Path, &r.EnvID, &r.Description, &r.Position, &r.CreatedAt, &git); err != nil {
			return nil, err
		}
		r.GitConfig = parseGitConfig(git)
		out = append(out, r)
	}
	return out, rows.Err()
}

func listRepos(ctx context.Context, q querier, projectID string) ([]Repo, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+repoSelect+` FROM project_repos WHERE project_id=? ORDER BY position, created_at`, projectID)
	if err != nil {
		return nil, err
	}
	return scanRepos(rows)
}

func getRepo(ctx context.Context, q querier, id string) (Repo, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+repoSelect+` FROM project_repos WHERE id=?`, id)
	if err != nil {
		return Repo{}, err
	}
	rs, err := scanRepos(rows)
	if err != nil {
		return Repo{}, err
	}
	if len(rs) == 0 {
		return Repo{}, ErrNotFound
	}
	return rs[0], nil
}

// ListRepos returns a project's repositories in the user's order.
func (s *Store) ListRepos(ctx context.Context, projectID string) ([]Repo, error) {
	if err := projectExists(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	return listRepos(ctx, s.db, projectID)
}

// GetRepo returns one repository.
func (s *Store) GetRepo(ctx context.Context, id string) (Repo, error) { return getRepo(ctx, s.db, id) }

func projectExists(ctx context.Context, q querier, projectID string) error {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id=?`, projectID).Scan(&n); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// checkRepo accepts an empty repository (the project as a whole) or one of the project's own.
func checkRepo(ctx context.Context, q querier, projectID, repoID string) error {
	if repoID == "" {
		return nil
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_repos WHERE id=? AND project_id=?`, repoID, projectID).Scan(&n); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: the project has no such repository", ErrBadInput)
	}
	return nil
}

// repoName is the name a repository gets when none is given: the last part of its path.
func repoName(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/")
	if b := path.Base(p); b != "." && b != "/" && b != "" && !strings.HasSuffix(b, ":") {
		return b
	}
	return p
}

// SaveRepo adds a repository at the end of the project's list (empty ID) or changes one. The project of a
// repository that exists is not changed.
func (s *Store) SaveRepo(ctx context.Context, r Repo) (Repo, error) {
	r.Name, r.Path, r.EnvID, r.Description = strings.TrimSpace(r.Name), strings.TrimSpace(r.Path), strings.TrimSpace(r.EnvID), strings.TrimSpace(r.Description)
	if r.Name == "" {
		r.Name = repoName(r.Path)
	}
	switch {
	case r.Path == "" || len([]rune(r.Path)) > maxRepoPath:
		return r, fmt.Errorf("%w: a repository needs a path of at most %d characters", ErrBadInput, maxRepoPath)
	case len([]rune(r.Name)) > maxRepoName:
		return r, fmt.Errorf("%w: a repository's name is at most %d characters", ErrBadInput, maxRepoName)
	case len([]rune(r.Description)) > maxRepoDesc:
		return r, fmt.Errorf("%w: the description is too long", ErrBadInput)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if r.ID != "" {
			cur, err := getRepo(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			r.ProjectID, r.Position, r.CreatedAt = cur.ProjectID, cur.Position, cur.CreatedAt
		}
		if err := projectExists(ctx, tx, r.ProjectID); err != nil {
			return err
		}
		if err := checkEnv(ctx, tx, r.EnvID); err != nil {
			return err
		}
		others, err := listRepos(ctx, tx, r.ProjectID)
		if err != nil {
			return err
		}
		for _, o := range others {
			switch {
			case o.ID == r.ID:
			case strings.EqualFold(o.Name, r.Name):
				return fmt.Errorf("%w: the project has a repository of that name already", ErrBadInput)
			case normPath(o.Path) == normPath(r.Path):
				return fmt.Errorf("%w: the project has that repository already", ErrBadInput)
			}
		}
		if r.ID == "" {
			r.ID, r.CreatedAt = newID("repo"), nowMS()
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),0)+1 FROM project_repos WHERE project_id=?`, r.ProjectID).Scan(&r.Position); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_repos(`+repoCols+`) VALUES(?,?,?,?,?,?,?,?)`,
				r.ID, r.ProjectID, r.Name, r.Path, r.EnvID, r.Description, r.Position, r.CreatedAt); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE project_repos SET name=?, path=?, env_id=?, description=? WHERE id=?`,
			r.Name, r.Path, r.EnvID, r.Description, r.ID); err != nil {
			return err
		}
		if err := syncProjectRepo(ctx, tx, r.ProjectID); err != nil {
			return err
		}
		r, err = getRepo(ctx, tx, r.ID) // as stored, with the git settings it has
		return err
	})
	return r, err
}

func checkEnv(ctx context.Context, q querier, envID string) error {
	if envID == "" {
		return nil
	}
	if _, err := scanEnv(q.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE id=?`, envID)); err != nil {
		return fmt.Errorf("%w: unknown environment", ErrBadInput)
	}
	return nil
}

// DeleteRepo removes a repository from its project. What belonged to it (candidates, chat messages, tasks,
// artifacts) stays, as the project's as a whole.
func (s *Store) DeleteRepo(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		r, err := getRepo(ctx, tx, id)
		if err != nil {
			return err
		}
		return deleteRepo(ctx, tx, r)
	})
}

func deleteRepo(ctx context.Context, tx *sql.Tx, r Repo) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM project_repos WHERE id=?`, r.ID); err != nil {
		return err
	}
	for _, table := range []string{"candidates", "project_chat", "tasks", "artifacts", "events"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET repo_id='' WHERE repo_id=?`, r.ID); err != nil {
			return err
		}
	}
	return syncProjectRepo(ctx, tx, r.ProjectID)
}

// MoveRepo swaps a repository with its neighbour in the project's order. The first one is the project's main
// repository (see the top of this file).
func (s *Store) MoveRepo(ctx context.Context, id string, up bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		r, err := getRepo(ctx, tx, id)
		if err != nil {
			return err
		}
		all, err := listRepos(ctx, tx, r.ProjectID)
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
			for n, x := range all {
				if _, err := tx.ExecContext(ctx, `UPDATE project_repos SET position=? WHERE id=?`, n+1, x.ID); err != nil {
					return err
				}
			}
			break
		}
		return syncProjectRepo(ctx, tx, r.ProjectID)
	})
}

// syncProjectRepo makes the project's own repo and environment those of its first repository (none: empty).
func syncProjectRepo(ctx context.Context, tx *sql.Tx, projectID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE projects SET
		repo=COALESCE((SELECT path FROM project_repos WHERE project_id=?1 ORDER BY position, created_at LIMIT 1), ''),
		env_id=COALESCE((SELECT env_id FROM project_repos WHERE project_id=?1 ORDER BY position, created_at LIMIT 1), '')
		WHERE id=?1`, projectID)
	return err
}

// setMainRepo is a project saved with one repository and environment, the way projects were before they had
// several: the first repository becomes that one (made when there is none). Saved without a repository, a
// project with only one loses it; one with several keeps them, as an older screen cannot show them.
func setMainRepo(ctx context.Context, tx *sql.Tx, projectID, repo, envID string) error {
	repos, err := listRepos(ctx, tx, projectID)
	if err != nil {
		return err
	}
	switch {
	case repo == "" && len(repos) == 1:
		return deleteRepo(ctx, tx, repos[0])
	case repo == "":
	case len(repos) == 0:
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_repos(`+repoCols+`) VALUES(?,?,?,?,?,'',1,?)`,
			newID("repo"), projectID, repoName(repo), repo, envID, nowMS()); err != nil {
			return err
		}
	default:
		first := repos[0]
		name := first.Name
		if first.Name == repoName(first.Path) {
			name = repoName(repo) // a name of its own the user gave stays; the one from the path follows it
		}
		if _, err := tx.ExecContext(ctx, `UPDATE project_repos SET path=?, env_id=?, name=? WHERE id=?`, repo, envID, name, first.ID); err != nil {
			return err
		}
	}
	return syncProjectRepo(ctx, tx, projectID)
}

// moveProjectRepos gives each project that had a repository before projects could have several that
// repository as its only one, with the project's environment. Done once: a repository the user removes
// later is not brought back.
func moveProjectRepos(db *sql.DB) error {
	const moved = "moved_project_repos"
	var was string
	switch err := db.QueryRow(`SELECT value FROM settings WHERE key=?`, moved).Scan(&was); {
	case err == nil:
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT p.id, p.repo, p.env_id, p.created_at FROM projects p
		WHERE p.repo<>'' AND NOT EXISTS (SELECT 1 FROM project_repos r WHERE r.project_id=p.id)`)
	if err != nil {
		return err
	}
	type old struct {
		id, repo, env string
		at            int64
	}
	var olds []old
	for rows.Next() {
		var o old
		if err := rows.Scan(&o.id, &o.repo, &o.env, &o.at); err != nil {
			rows.Close()
			return err
		}
		olds = append(olds, o)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, o := range olds {
		if _, err := tx.Exec(`INSERT INTO project_repos(`+repoCols+`) VALUES(?,?,?,?,?,'',1,?)`, newID("repo"), o.id, repoName(o.repo), o.repo, o.env, o.at); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,'1')`, moved); err != nil {
		return err
	}
	return tx.Commit()
}

// ProjectBranch is work of a project's task that waits on its branch for the human (see OpenBranch), with
// the repository of the project it is in.
type ProjectBranch struct {
	OpenBranch
	RepoID string `json:"repo_id"`
}

// ProjectBranches returns the work waiting to be taken in that belongs to the project: that of the tasks
// started from it, and that done in one of its repositories. Its repository is the task's, or else the one
// whose folder the work was done in.
func (s *Store) ProjectBranches(ctx context.Context, projectID string, f RepoFilter) ([]ProjectBranch, error) {
	if err := projectExists(ctx, s.db, projectID); err != nil {
		return nil, err
	}
	repos, err := listRepos(ctx, s.db, projectID)
	if err != nil {
		return nil, err
	}
	mine, err := queryStrings(ctx, s.db, `SELECT t.id FROM tasks t WHERE t.id IN (`+projectTasks+`)`, projectID)
	if err != nil {
		return nil, err
	}
	ofProject := map[string]bool{}
	for _, id := range mine {
		ofProject[id] = true
	}
	all, err := s.ListOpenBranches(ctx)
	if err != nil {
		return nil, err
	}
	out := []ProjectBranch{}
	for _, b := range all {
		t, err := s.GetTask(ctx, b.TaskID)
		if err != nil {
			continue
		}
		repoID := ""
		if t.RepoID != "" && checkRepo(ctx, s.db, projectID, t.RepoID) == nil {
			repoID = t.RepoID
		} else if b.Repo != "" {
			for _, r := range repos {
				if Under(b.Repo, r.Path) {
					repoID = r.ID
					break
				}
			}
		}
		if (!ofProject[b.TaskID] && repoID == "") || !f.keeps(repoID) {
			continue
		}
		out = append(out, ProjectBranch{OpenBranch: b, RepoID: repoID})
	}
	return out, nil
}

// Worktree is one working folder of a repository, as git worktree list tells it.
type Worktree struct {
	Path string `json:"path"`
	// Branch is the branch checked out there (short name); empty when the folder is on a commit (Detached).
	Branch   string `json:"branch"`
	Head     string `json:"head"`
	Detached bool   `json:"detached"`
	// Main is the repository's own folder, the one the others hang from.
	Main     bool `json:"main"`
	Bare     bool `json:"bare"`
	Locked   bool `json:"locked"`
	Prunable bool `json:"prunable"`
	// Kanbo says that Kanbo made the folder for its own work, not the user; KanboKind says for what: "step"
	// (a step working on a task's branch), "home" (the branch work goes into, see the environment's home
	// branches), "check" (checks before a merge), "herdr" (a step run in herdr). TaskID is the task whose
	// work branch (kanbo/<task>) is checked out there. StepID is the step a "step" folder was made for (its
	// folder is named after it); steps do not record their folder, so this is how the two are matched.
	Kanbo     bool   `json:"kanbo"`
	KanboKind string `json:"kanbo_kind"`
	TaskID    string `json:"task_id"`
	StepID    string `json:"step_id"`
}

// Worktrees is what was found of a repository's worktrees. Available is false when they could not be
// listed (the environment cannot be reached, the folder is not a repository...): Note says why, and the
// list is empty. That is not an error: one repository out of reach must not keep the others from showing.
type Worktrees struct {
	RepoID      string     `json:"repo_id"`
	Path        string     `json:"path"`
	Environment string     `json:"environment"`
	Available   bool       `json:"available"`
	Note        string     `json:"note"`
	Worktrees   []Worktree `json:"worktrees"`
}
