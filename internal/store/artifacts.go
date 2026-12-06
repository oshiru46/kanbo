package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// Artifacts are HTML pages an agent made for the human to look at: a report, a mock-up, a chart. The agent
// hands them to Kanbo (see the server's POST /api/artifacts and `kanbo artifact add`), and Kanbo keeps them
// here, not in the repository: what is shown is what was registered, whatever happens to the files later.
// An artifact belongs to a project and has a title; registering the same title again replaces it.

// Limits on one artifact.
const (
	MaxArtifactHTML  = 2 << 20 // the page itself
	MaxArtifactFile  = 2 << 20 // one file that goes with it
	MaxArtifactFiles = 30
	MaxArtifactTotal = 8 << 20 // the page and its files together
	MaxArtifactTitle = 120
	// MaxArtifacts is how many a project keeps; older ones are removed by the human.
	MaxArtifacts = 200
	// ArtifactIndex is the name the page itself is kept and served under.
	ArtifactIndex = "index.html"
)

var artifactTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8",
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".json": "application/json; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg",
	".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".ico": "image/x-icon", ".woff2": "font/woff2",
	".woff": "font/woff", ".txt": "text/plain; charset=utf-8", ".csv": "text/csv; charset=utf-8",
}

// ArtifactType is the content type a file of an artifact is served with; ok is false for a kind of file
// that is not kept.
func ArtifactType(name string) (mime string, ok bool) {
	mime, ok = artifactTypes[strings.ToLower(path.Ext(name))]
	return mime, ok
}

// CheckArtifactPath accepts the name of a file that goes with an artifact: a relative, slash-separated
// path of an allowed type. Absolute paths, "..", backslashes and colons are refused.
func CheckArtifactPath(p string) error {
	bad := fmt.Errorf("%w: 付随ファイルのパス %q は使えません（相対パスで、.. \\ : を含まず、css・js・画像などの拡張子のもの）", ErrBadInput, p)
	if p == "" || len(p) > 200 || !utf8.ValidString(p) || strings.ContainsAny(p, "\\:\x00") || strings.HasPrefix(p, "/") {
		return bad
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return bad
		}
	}
	if _, ok := ArtifactType(p); !ok || strings.EqualFold(p, ArtifactIndex) {
		return bad
	}
	return nil
}

type Artifact struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	// TaskID is the task the artifact was made in; empty when it was registered without one.
	TaskID    string `json:"task_id"`
	TaskTitle string `json:"task_title"`
	// RepoID is the repository of the project the artifact is about: the one named when it was registered,
	// or else that of its task. Empty = the project as a whole.
	RepoID string `json:"repo_id"`
	// Size is that of the page and its files together; Files are the names of the files that go with the page.
	Size      int      `json:"size"`
	Files     []string `json:"files"`
	CreatedAt int64    `json:"created_at"`
	UpdatedAt int64    `json:"updated_at"`
}

// ArtifactFile is a file that goes with an artifact's page (a stylesheet, a script, a picture).
type ArtifactFile struct {
	Path string
	Data []byte
}

const artifactQuery = `SELECT a.id, a.project_id, a.title, a.task_id, COALESCE((SELECT t.title FROM tasks t WHERE t.id=a.task_id), ''), a.repo_id, a.size, a.created_at, a.updated_at FROM artifacts a`

func listArtifacts(ctx context.Context, q querier, where string, args ...any) ([]Artifact, error) {
	rows, err := q.QueryContext(ctx, artifactQuery+` WHERE `+where+` ORDER BY a.updated_at DESC, a.rowid DESC`, args...)
	if err != nil {
		return nil, err
	}
	out := []Artifact{}
	for rows.Next() {
		a := Artifact{Files: []string{}}
		if err := rows.Scan(&a.ID, &a.ProjectID, &a.Title, &a.TaskID, &a.TaskTitle, &a.RepoID, &a.Size, &a.CreatedAt, &a.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Files, err = queryStrings(ctx, q, `SELECT path FROM artifact_files WHERE artifact_id=? AND path<>? ORDER BY path`, out[i].ID, ArtifactIndex); err != nil {
			return nil, err
		}
		if out[i].Files == nil {
			out[i].Files = []string{}
		}
	}
	return out, nil
}

// ListArtifacts returns a project's artifacts, the most recently registered first.
func (s *Store) ListArtifacts(ctx context.Context, projectID string) ([]Artifact, error) {
	return listArtifacts(ctx, s.db, `a.project_id=?`, projectID)
}

// ListRepoArtifacts is ListArtifacts narrowed to one repository by f.
func (s *Store) ListRepoArtifacts(ctx context.Context, projectID string, f RepoFilter) ([]Artifact, error) {
	cond, args := f.where("a.repo_id")
	return listArtifacts(ctx, s.db, `a.project_id=?`+cond, append([]any{projectID}, args...)...)
}

// taskArtifacts returns the artifacts made in a task.
func taskArtifacts(ctx context.Context, q querier, taskID string) ([]Artifact, error) {
	return listArtifacts(ctx, q, `a.task_id=?`, taskID)
}

// GetArtifact returns one artifact, without its content.
func (s *Store) GetArtifact(ctx context.Context, id string) (Artifact, error) {
	as, err := listArtifacts(ctx, s.db, `a.id=?`, id)
	if err != nil {
		return Artifact{}, err
	}
	if len(as) == 0 {
		return Artifact{}, ErrNotFound
	}
	return as[0], nil
}

// ArtifactContent returns one file of an artifact (ArtifactIndex is the page itself) and when the artifact
// was last registered.
func (s *Store) ArtifactContent(ctx context.Context, id, name string) (data []byte, updatedAt int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT f.data, a.updated_at FROM artifact_files f JOIN artifacts a ON a.id=f.artifact_id WHERE f.artifact_id=? AND f.path=?`, id, name).Scan(&data, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	return data, updatedAt, err
}

// SaveArtifact registers a page in a project, named by its id or its name. A page of the same title that
// the project already has is replaced, files and all (created false). taskID, when set, is the task it was
// made in.
func (s *Store) SaveArtifact(ctx context.Context, project, title, taskID string, html []byte, files []ArtifactFile) (a Artifact, created bool, err error) {
	return s.SaveRepoArtifact(ctx, project, "", title, taskID, html, files)
}

// SaveRepoArtifact is SaveArtifact for one repository of the project, named by its id or its name. Without
// one the artifact is of its task's repository (when that is of the project), or else of the project as a
// whole; registered again without one, it keeps the repository it had.
func (s *Store) SaveRepoArtifact(ctx context.Context, project, repo, title, taskID string, html []byte, files []ArtifactFile) (a Artifact, created bool, err error) {
	project, title, taskID, repo = strings.TrimSpace(project), strings.TrimSpace(title), strings.TrimSpace(taskID), strings.TrimSpace(repo)
	total := len(html)
	switch {
	case project == "":
		return a, false, fmt.Errorf("%w: project（プロジェクトの名前か ID）が要ります", ErrBadInput)
	case title == "" || len([]rune(title)) > MaxArtifactTitle || strings.ContainsAny(title, "\r\n\x00"):
		return a, false, fmt.Errorf("%w: title は1〜%d文字の1行で付けてください", ErrBadInput, MaxArtifactTitle)
	case len(strings.TrimSpace(string(html))) == 0:
		return a, false, fmt.Errorf("%w: html（本文）が空です", ErrBadInput)
	case len(html) > MaxArtifactHTML:
		return a, false, fmt.Errorf("%w: HTML は %dMB までです", ErrBadInput, MaxArtifactHTML>>20)
	case !utf8.Valid(html):
		return a, false, fmt.Errorf("%w: HTML は UTF-8 で書いてください", ErrBadInput)
	case len(files) > MaxArtifactFiles:
		return a, false, fmt.Errorf("%w: 付随ファイルは%d個までです", ErrBadInput, MaxArtifactFiles)
	}
	seen := map[string]bool{}
	for _, f := range files {
		if err := CheckArtifactPath(f.Path); err != nil {
			return a, false, err
		}
		if seen[strings.ToLower(f.Path)] {
			return a, false, fmt.Errorf("%w: 付随ファイル %q が重なっています", ErrBadInput, f.Path)
		}
		seen[strings.ToLower(f.Path)] = true
		if len(f.Data) > MaxArtifactFile {
			return a, false, fmt.Errorf("%w: 付随ファイルは1つ %dMB までです（%s）", ErrBadInput, MaxArtifactFile>>20, f.Path)
		}
		total += len(f.Data)
	}
	if total > MaxArtifactTotal {
		return a, false, fmt.Errorf("%w: 本文と付随ファイルは合わせて %dMB までです", ErrBadInput, MaxArtifactTotal>>20)
	}
	var id string
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE id=?1 OR name=?1 COLLATE NOCASE ORDER BY id=?1 DESC LIMIT 1`, project).Scan(&projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: プロジェクト %q が見つかりません", ErrBadInput, project)
		} else if err != nil {
			return err
		}
		repoID := ""
		if repo != "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM project_repos WHERE project_id=?1 AND (id=?2 OR name=?2 COLLATE NOCASE) ORDER BY id=?2 DESC LIMIT 1`, projectID, repo).Scan(&repoID)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: プロジェクトにリポジトリ %q がありません", ErrBadInput, repo)
			} else if err != nil {
				return err
			}
		}
		if taskID != "" {
			var taskRepo string
			if err := tx.QueryRowContext(ctx, `SELECT repo_id FROM tasks WHERE id=?`, taskID).Scan(&taskRepo); errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: タスク %q が見つかりません", ErrBadInput, taskID)
			} else if err != nil {
				return err
			}
			if repoID == "" && checkRepo(ctx, tx, projectID, taskRepo) == nil {
				repoID = taskRepo
			}
		}
		now := nowMS()
		switch err := tx.QueryRowContext(ctx, `SELECT id FROM artifacts WHERE project_id=? AND title=? COLLATE NOCASE`, projectID, title).Scan(&id); {
		case errors.Is(err, sql.ErrNoRows):
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts WHERE project_id=?`, projectID).Scan(&n); err != nil {
				return err
			} else if n >= MaxArtifacts {
				return fmt.Errorf("%w: このプロジェクトの成果物は%d件までです。要らないものを画面で削除してください", ErrBadInput, MaxArtifacts)
			}
			id, created = newID("art"), true
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifacts(id,project_id,title,task_id,size,created_at,updated_at,repo_id) VALUES(?,?,?,?,?,?,?,?)`, id, projectID, title, taskID, total, now, now, repoID); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			// Registered again without a task: it stays the doing of the task it came from.
			if _, err := tx.ExecContext(ctx, `UPDATE artifacts SET title=?, task_id=COALESCE(NULLIF(?,''),task_id), repo_id=COALESCE(NULLIF(?,''),repo_id), size=?, updated_at=? WHERE id=?`, title, taskID, repoID, total, now, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_files WHERE artifact_id=?`, id); err != nil {
				return err
			}
		}
		for _, f := range append([]ArtifactFile{{ArtifactIndex, html}}, files...) {
			data := f.Data
			if data == nil {
				data = []byte{}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_files(artifact_id,path,data) VALUES(?,?,?)`, id, f.Path, data); err != nil {
				return err
			}
		}
		as, err := listArtifacts(ctx, tx, `a.id=?`, id)
		if err != nil {
			return err
		}
		a = as[0]
		return nil
	})
	return a, created, err
}

// DeleteArtifact removes an artifact and its files.
func (s *Store) DeleteArtifact(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM artifact_files WHERE artifact_id=?`, id)
		return err
	})
}
