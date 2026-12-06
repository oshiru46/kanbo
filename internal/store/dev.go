package store

import (
	"context"
	"database/sql"
	"sort"
	"strings"
)

// What the development screen of a project shows: its repositories, each with the sessions (tasks) that
// worked in it, and the steps of each session on a timeline. A session is a task; a step is one run of an
// agent in it. A task's steps may each work in a different repository of the project: the session then
// belongs to the repository of the task (RepoID) and is also listed under the others it touched (RepoIDs).
//
// Only what is recorded is told: when a step started and ended, in which folder, with which agent, on which
// branch. Nothing here says that a session can be resumed or that a running agent can be told more.

// The statuses of a session, the first that holds in this order.
const (
	DevApproval = "approval" // a step waits for the human to allow it to run in its environment
	DevRunning  = "running"  // steps are queued or running, or the secretary has the task
	DevQuestion = "question" // the secretary asked the human something
	DevFailed   = "failed"   // the task failed
	DevMerge    = "merge"    // the work waits on its branch to be taken in or thrown away
	DevReview   = "review"   // the secretary is done; the human is to check the result or act on it
	DevDone     = "done"
)

// devNeeds are the statuses in which a session waits for the human.
var devNeeds = map[string]bool{DevApproval: true, DevQuestion: true, DevFailed: true, DevMerge: true, DevReview: true}

// DevStep is a step of a session as the timeline draws it.
type DevStep struct {
	ID    string `json:"id"`
	Rev   int    `json:"rev"`
	Seq   int    `json:"seq"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	State string `json:"state"`
	Error string `json:"error"`
	// RepoID is the project's repository the step worked in, found from Repo (its folder); empty when the
	// step had no folder or one outside the project's repositories.
	RepoID string `json:"repo_id"`
	Repo   string `json:"repo"`
	EnvID  string `json:"environment_id"`
	// Agent is what the routing chose for the step; empty = the environment's own (the server fills it in).
	Agent      string `json:"agent"`
	Branch     string `json:"branch"`
	Landed     string `json:"landed"`
	CreatedAt  int64  `json:"created_at"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
}

// DevSession is a task as the development screen shows it.
type DevSession struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	State      string `json:"state"`
	NeedsReply bool   `json:"needs_reply"`
	Question   string `json:"question"`
	// Status is one of the Dev* statuses; Needs says that it waits for the human.
	Status string `json:"status"`
	Needs  bool   `json:"needs"`
	// RepoID is the repository the session belongs to: the task's, else that of its first step that worked
	// in one of the project's repositories; empty = the project as a whole. RepoIDs are all the repositories
	// it touched, RepoID first.
	RepoID  string   `json:"repo_id"`
	RepoIDs []string `json:"repo_ids"`
	// Branch is the work branch of the task (the same name in every repository it worked in); empty when no
	// step committed anything. OpenBranch says that work is still on it, not yet taken in or thrown away.
	Branch     string `json:"branch"`
	OpenBranch bool   `json:"open_branch"`
	// Agent is the agent the human chose for the task; empty = the default.
	Agent     string `json:"agent"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	// StartedAt is when its first step started (0: none has); FinishedAt when its last one ended, 0 while a
	// step is queued or running. LastActiveAt is the latest of these and of the task's last change.
	StartedAt    int64 `json:"started_at"`
	FinishedAt   int64 `json:"finished_at"`
	LastActiveAt int64 `json:"last_active_at"`
	// WaitingSince is, for a session that waits for the human, when its last step ended (else the task's last
	// change): when the waiting is not recorded, that is the closest there is. 0 otherwise.
	WaitingSince int64     `json:"waiting_since"`
	Steps        []DevStep `json:"steps"`
}

// DevRepoCount counts the sessions of a repository ("" = the project as a whole). A session is counted
// under every repository it touched.
type DevRepoCount struct {
	RepoID   string `json:"repo_id"`
	Sessions int    `json:"sessions"`
	Running  int    `json:"running"`
	Needs    int    `json:"needs"`
	// Branches are the sessions with work waiting on their branch.
	Branches int `json:"branches"`
}

// DevView is what the development screen of a project shows.
type DevView struct {
	ProjectID string `json:"project_id"`
	Kind      string `json:"kind"`
	// Dev says that the project is a development project: of the kind "dev" and with a repository.
	Dev      bool           `json:"dev"`
	Repos    []Repo         `json:"repos"`
	Counts   []DevRepoCount `json:"counts"`
	Sessions []DevSession   `json:"sessions"`
	// More says that older sessions were left out (see DevQuery.Limit).
	More bool `json:"more"`
}

// DevQuery narrows the sessions: Since (ms) leaves out those last active before it, unless they wait for the
// human or are running; Limit (default and at most maxDevSessions) keeps the most recently active.
type DevQuery struct {
	Since int64
	Limit int
}

const maxDevSessions = 200

// IsDevProject says whether the project is a development project: of the kind "dev", with a repository.
func IsDevProject(p Project) bool { return p.Kind == KindDev && len(p.Repos) > 0 }

// DevView returns the development screen's data for a project.
func (s *Store) DevView(ctx context.Context, projectID string, q DevQuery) (DevView, error) {
	v := DevView{ProjectID: projectID, Counts: []DevRepoCount{}, Sessions: []DevSession{}}
	p, err := s.GetProject(ctx, projectID)
	if err != nil {
		return v, err
	}
	v.Kind, v.Repos, v.Dev = p.Kind, p.Repos, IsDevProject(p)
	if v.Repos == nil {
		v.Repos = []Repo{}
	}
	open, err := s.ListOpenBranches(ctx)
	if err != nil {
		return v, err
	}
	openTask := map[string]bool{}
	for _, b := range open {
		openTask[b.TaskID] = true
	}
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		ids, err := devTaskIDs(ctx, tx, projectID, v.Repos)
		if err != nil {
			return err
		}
		for _, id := range ids {
			t, err := getTask(ctx, tx, id)
			if err != nil {
				continue // gone, or merged into another
			}
			steps, err := allSteps(ctx, tx, id)
			if err != nil {
				return err
			}
			v.Sessions = append(v.Sessions, devSession(t, steps, v.Repos, openTask[id]))
		}
		return nil
	})
	if err != nil {
		return v, err
	}
	sort.SliceStable(v.Sessions, func(i, j int) bool {
		a, b := v.Sessions[i], v.Sessions[j]
		if a.LastActiveAt != b.LastActiveAt {
			return a.LastActiveAt > b.LastActiveAt
		}
		return a.ID > b.ID
	})
	limit := q.Limit
	if limit <= 0 || limit > maxDevSessions {
		limit = maxDevSessions
	}
	kept := []DevSession{}
	for _, se := range v.Sessions {
		live := se.Needs || se.Status == DevRunning
		if !live && (se.LastActiveAt < q.Since || len(kept) >= limit) {
			v.More = true
			continue
		}
		kept = append(kept, se)
	}
	v.Sessions = kept
	v.Counts = devCounts(v.Repos, v.Sessions)
	return v, nil
}

// devTaskIDs are the tasks of the project: those its candidates were started as, those of one of its
// repositories, and those with a step that worked in one of its repositories' folders.
func devTaskIDs(ctx context.Context, tx *sql.Tx, projectID string, repos []Repo) ([]string, error) {
	ids, err := queryStrings(ctx, tx, `SELECT t.id FROM tasks t WHERE t.id IN (`+projectTasks+`1)
		OR t.repo_id IN (SELECT id FROM project_repos WHERE project_id=?1)`, projectID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if len(repos) == 0 {
		return ids, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT task_id, repo FROM steps WHERE repo<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, folder string
		if err := rows.Scan(&id, &folder); err != nil {
			return nil, err
		}
		if !seen[id] && repoOf(folder, repos) != "" {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// allSteps returns every step of a task, of every round, in order.
func allSteps(ctx context.Context, q querier, taskID string) ([]Step, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+stepCols+` FROM steps WHERE task_id=? ORDER BY rev, seq`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Step{}
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// repoOf is the repository of the project whose folder holds folder; the deepest one when they nest.
func repoOf(folder string, repos []Repo) string {
	id, best := "", -1
	for _, r := range repos {
		if Under(folder, r.Path) && len(normPath(r.Path)) > best {
			id, best = r.ID, len(normPath(r.Path))
		}
	}
	return id
}

func devSession(t Task, steps []Step, repos []Repo, open bool) DevSession {
	se := DevSession{ID: t.ID, Title: t.Title, State: t.State, NeedsReply: t.NeedsReply, Agent: t.Agent, RepoID: t.RepoID,
		OpenBranch: open, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, LastActiveAt: t.UpdatedAt, RepoIDs: []string{}, Steps: []DevStep{}}
	if t.State == TaskWaitingHuman {
		se.Question = t.Question
	}
	if se.RepoID != "" && !containsRepo(repos, se.RepoID) {
		se.RepoID = ""
	}
	touched := []string{}
	active, approval := false, false
	var lastEnd int64
	for _, st := range steps {
		d := DevStep{ID: st.ID, Rev: st.Rev, Seq: st.Seq, Kind: st.Kind, Title: st.Title, State: st.State, Error: st.Error,
			Repo: st.Repo, EnvID: st.EnvID, Agent: st.Agent, Branch: st.Branch, Landed: st.Landed,
			CreatedAt: st.CreatedAt, StartedAt: st.StartedAt, FinishedAt: st.FinishedAt}
		if st.Repo != "" {
			d.RepoID = repoOf(st.Repo, repos)
		}
		if d.RepoID != "" {
			touched = append(touched, d.RepoID)
		}
		if st.Branch != "" && se.Branch == "" {
			se.Branch = st.Branch
		}
		switch st.State {
		case StepQueued, StepRunning:
			active = true
		case StepApproval:
			approval = true
		}
		if st.StartedAt > 0 && (se.StartedAt == 0 || st.StartedAt < se.StartedAt) {
			se.StartedAt = st.StartedAt
		}
		lastEnd = max(lastEnd, st.FinishedAt)
		se.LastActiveAt = max(se.LastActiveAt, st.StartedAt, st.FinishedAt)
		se.Steps = append(se.Steps, d)
	}
	if se.RepoID == "" && len(touched) > 0 {
		se.RepoID = touched[0]
	}
	if se.RepoID != "" {
		se.RepoIDs = append(se.RepoIDs, se.RepoID)
	}
	for _, id := range touched {
		if !containsString(se.RepoIDs, id) {
			se.RepoIDs = append(se.RepoIDs, id)
		}
	}
	switch {
	case approval:
		se.Status = DevApproval
	case active || t.State == TaskRunning || t.State == TaskTriaged:
		se.Status = DevRunning
	case t.State == TaskWaitingHuman:
		se.Status = DevQuestion
	case t.State == TaskFailed:
		se.Status = DevFailed
	case open:
		se.Status = DevMerge
	case t.State == TaskAwaitingApproval || t.State == TaskTodo:
		se.Status = DevReview
	default:
		se.Status = DevDone
	}
	se.Needs = devNeeds[se.Status]
	if !active && !approval && t.State != TaskRunning && t.State != TaskTriaged {
		se.FinishedAt = lastEnd
	}
	if se.Needs {
		se.WaitingSince = lastEnd
		if se.WaitingSince == 0 {
			se.WaitingSince = t.UpdatedAt
		}
	}
	return se
}

func containsRepo(repos []Repo, id string) bool {
	for _, r := range repos {
		if r.ID == id {
			return true
		}
	}
	return false
}

func containsString(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// devCounts counts the sessions of each repository, in the project's order, then those of the project as a
// whole ("" , listed only when there are some).
func devCounts(repos []Repo, sessions []DevSession) []DevRepoCount {
	idx := map[string]int{}
	out := []DevRepoCount{}
	for _, r := range repos {
		idx[r.ID] = len(out)
		out = append(out, DevRepoCount{RepoID: r.ID})
	}
	for _, se := range sessions {
		ids := se.RepoIDs
		if len(ids) == 0 {
			ids = []string{""}
		}
		for _, id := range ids {
			i, ok := idx[id]
			if !ok {
				idx[id] = len(out)
				out = append(out, DevRepoCount{RepoID: id})
				i = len(out) - 1
			}
			c := &out[i]
			c.Sessions++
			if se.Status == DevRunning {
				c.Running++
			}
			if se.Needs {
				c.Needs++
			}
			if se.OpenBranch {
				c.Branches++
			}
		}
	}
	return out
}

// DevStepID is the step a worktree Kanbo made for a step belongs to: its folder is named after the step
// (data/worktrees/step_<id>). Empty for any other folder.
func DevStepID(folder string) string {
	folder = strings.TrimRight(strings.ReplaceAll(folder, `\`, "/"), "/")
	if i := strings.LastIndex(folder, "/"); i >= 0 {
		folder = folder[i+1:]
	}
	if strings.HasPrefix(folder, "step_") {
		return folder
	}
	return ""
}
