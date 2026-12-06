package store

import (
	"context"
	"database/sql"
	"sort"
)

// The AI's work on a project: the steps of the tasks that belong to it. A task belongs to a project when
// one of the project's candidates was started as it (or as the request that became it).

// ActivityStep is a step as the processing tab lists it.
type ActivityStep struct {
	ID         string `json:"id"`
	Seq        int    `json:"seq"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	State      string `json:"state"`
	Error      string `json:"error"`
	EnvID      string `json:"environment_id"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Landed     string `json:"landed"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
}

type ActivityTask struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	State     string `json:"state"`
	UpdatedAt int64  `json:"updated_at"`
	// RepoID is the repository of the project the task is about; empty = the project as a whole.
	RepoID string `json:"repo_id"`
	// Counts are the task's current steps by state.
	Counts map[string]int `json:"counts"`
	Steps  []ActivityStep `json:"steps"`
}

type ProjectActivity struct {
	ProjectID string `json:"project_id"`
	// Counts are the steps of all the project's tasks by state (queued, running, approval, failed, ...), and
	// "active" is the number of steps that are queued, running or waiting for approval.
	Counts map[string]int `json:"counts"`
	// Tasks are the project's tasks that have steps: those with work going on or waiting first, then the
	// others, newest first.
	Tasks []ActivityTask `json:"tasks"`
}

const maxActivityTasks = 100

// projectTasks selects the ids of a project's tasks: those its candidates were started as. An instruction
// given in the project's screen is listed as a started candidate too, so its task is among them. It ends
// in the parameter of the project's id, so that a query with numbered parameters can put the number after it.
const projectTasks = `SELECT COALESCE(NULLIF(c.task_id,''), (SELECT e.task_id FROM events e WHERE e.id=c.event_id)) FROM candidates c WHERE c.project_id=?`

// ProjectActivity returns the state of the AI's work on the project's tasks.
func (s *Store) ProjectActivity(ctx context.Context, projectID string) (ProjectActivity, error) {
	return s.ProjectActivityIn(ctx, projectID, AllRepos)
}

// ProjectActivityIn is ProjectActivity narrowed to the tasks of one repository by f.
func (s *Store) ProjectActivityIn(ctx context.Context, projectID string, f RepoFilter) (ProjectActivity, error) {
	a := ProjectActivity{ProjectID: projectID, Counts: map[string]int{}, Tasks: []ActivityTask{}}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id=?`, projectID).Scan(&n); err != nil {
			return err
		} else if n == 0 {
			return ErrNotFound
		}
		cond, args := f.where("t.repo_id")
		rows, err := tx.QueryContext(ctx, `SELECT t.id, t.title, t.state, t.updated_at, t.plan_rev, t.repo_id FROM tasks t WHERE t.plan_rev>0 AND t.id IN (`+projectTasks+`)`+cond+`
			ORDER BY t.updated_at DESC, t.id DESC`, append([]any{projectID}, args...)...)
		if err != nil {
			return err
		}
		var revs []int
		for rows.Next() {
			var t ActivityTask
			var rev int
			if err := rows.Scan(&t.ID, &t.Title, &t.State, &t.UpdatedAt, &rev, &t.RepoID); err != nil {
				rows.Close()
				return err
			}
			a.Tasks, revs = append(a.Tasks, t), append(revs, rev)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range a.Tasks {
			t := &a.Tasks[i]
			t.Counts, t.Steps = map[string]int{}, []ActivityStep{}
			steps, err := listSteps(ctx, tx, t.ID, revs[i])
			if err != nil {
				return err
			}
			for _, st := range steps {
				t.Counts[st.State]++
				a.Counts[st.State]++
				switch st.State {
				case StepQueued, StepRunning, StepApproval:
					a.Counts["active"]++
				}
				t.Steps = append(t.Steps, ActivityStep{ID: st.ID, Seq: st.Seq, Kind: st.Kind, Title: st.Title, State: st.State, Error: st.Error,
					EnvID: st.EnvID, Repo: st.Repo, Branch: st.Branch, Landed: st.Landed, StartedAt: st.StartedAt, FinishedAt: st.FinishedAt})
			}
		}
		return nil
	})
	if err != nil {
		return a, err
	}
	live := func(t ActivityTask) bool {
		return t.Counts[StepQueued]+t.Counts[StepRunning]+t.Counts[StepApproval]+t.Counts[StepFailed] > 0
	}
	sort.SliceStable(a.Tasks, func(i, j int) bool { return live(a.Tasks[i]) && !live(a.Tasks[j]) })
	if len(a.Tasks) > maxActivityTasks {
		a.Tasks = a.Tasks[:maxActivityTasks]
	}
	return a, nil
}
