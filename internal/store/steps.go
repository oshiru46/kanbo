package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Steps are the units of AI work behind a task. One round of work on a task starts with a root step that
// either answers directly or splits the task into parts; the parts run as their dependencies and resources
// allow, and a final step turns their results into the task's result.
//
// A step belongs to one round (rev). When the task is worked on again a new round starts and whatever was
// left of the old one is cancelled, so a result arriving late from an old round changes nothing.

// Step kinds.
const (
	StepPlan   = "plan"   // root step that split the task into parts
	StepAnswer = "answer" // root step that answered directly
	StepPart   = "part"
	StepFinal  = "final"
)

// Step states. pending waits for dependencies; queued has a job and may be waiting for a worker or a resource.
const (
	StepPending   = "pending"
	StepQueued    = "queued"
	StepRunning   = "running"
	StepApproval  = "approval" // would change files; waits for the human to allow the run
	StepDone      = "done"
	StepFailed    = "failed"
	StepSkipped   = "skipped"   // a dependency it needed to succeed did not
	StepCancelled = "cancelled" // its round was replaced by a new one
)

// Dependency needs.
const (
	NeedSuccess  = "success"  // the dependency must have succeeded
	NeedFinished = "finished" // the dependency must be over, whatever the outcome
)

const JobStep = "step"

// What a step does in its environment when it is not about a repository.
const (
	ActionCheck  = "check"  // look whether the environment is fit to run steps
	ActionHost   = "host"   // run commands in the environment, outside any repository
	ActionConfig = "config" // change the settings of the environment, once the human allowed it
	// ActionResolve is a coding step that settles a conflict: the branch the work started from is merged
	// into the work branch first, and the agent makes the two fit.
	ActionResolve = "resolve"
)

type Dep struct {
	Step string `json:"step"`
	Need string `json:"need"`
}

type Step struct {
	ID           string `json:"id"`
	TaskID       string `json:"task_id"`
	Rev          int    `json:"rev"`
	Seq          int    `json:"seq"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Category     string `json:"category"`
	Instructions string `json:"instructions"`
	Depends      []Dep  `json:"depends"`
	// Resource names something only one step may use at a time (a repository, a mailbox). Steps naming the
	// same resource never run concurrently, across all tasks. Empty = none.
	Resource string `json:"resource"`
	// Repo is the repository or folder a coding step works in; EnvID is the execution environment it is routed
	// to and EnvNote how that was decided. All three are empty for steps that are not coding.
	Repo    string `json:"repo"`
	EnvID   string `json:"environment_id"`
	EnvNote string `json:"environment_note"`
	// Agent is the agent the routing chose for the step; empty = the environment's own.
	Agent string `json:"agent"`
	// Approved is set once the human allowed the step to run in its environment.
	Approved bool `json:"approved"`
	// Action marks a step that works in its environment rather than in a repository: ActionCheck looks
	// whether the environment is fit to run steps, ActionHost runs commands there. Empty for all others.
	Action string `json:"action"`
	// Change is what an ActionConfig step would change in its environment, as the engine wrote it down.
	Change string `json:"change"`
	// Branch is the work branch the step committed to and Diff what it changed there. Both are empty for
	// a step that changed nothing.
	Branch string `json:"branch"`
	Diff   string `json:"diff"`
	// Landed says what became of the work branch: "" while it is still there, else LandMerged, LandDiscarded
	// or LandGone. LandNote says it in words, or why the branch was not taken in by itself.
	Landed     string `json:"landed"`
	LandNote   string `json:"land_note"`
	State      string `json:"state"`
	Result     string `json:"result"`
	Error      string `json:"error"`
	CreatedAt  int64  `json:"created_at"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
}

func (s Step) terminal() bool {
	return s.State == StepDone || s.State == StepFailed || s.State == StepSkipped || s.State == StepCancelled
}

const stepCols = `id,task_id,rev,seq,kind,title,category,instructions,depends,resource,state,result,error,created_at,started_at,finished_at,repo,env_id,env_note,agent,approved,branch,diff,landed,land_note,action,change`

func scanStep(row interface{ Scan(...any) error }) (Step, error) {
	var s Step
	var deps string
	err := row.Scan(&s.ID, &s.TaskID, &s.Rev, &s.Seq, &s.Kind, &s.Title, &s.Category, &s.Instructions, &deps, &s.Resource,
		&s.State, &s.Result, &s.Error, &s.CreatedAt, &s.StartedAt, &s.FinishedAt, &s.Repo, &s.EnvID, &s.EnvNote, &s.Agent, &s.Approved, &s.Branch, &s.Diff, &s.Landed, &s.LandNote, &s.Action, &s.Change)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	s.Depends = []Dep{}
	if err == nil && deps != "" {
		json.Unmarshal([]byte(deps), &s.Depends)
	}
	return s, err
}

func getStep(ctx context.Context, q querier, id string) (Step, error) {
	return scanStep(q.QueryRowContext(ctx, `SELECT `+stepCols+` FROM steps WHERE id=?`, id))
}

func (s *Store) GetStep(ctx context.Context, id string) (Step, error) { return getStep(ctx, s.db, id) }

func listSteps(ctx context.Context, q querier, taskID string, rev int) ([]Step, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+stepCols+` FROM steps WHERE task_id=? AND rev=? ORDER BY seq`, taskID, rev)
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

// ListSteps returns the steps of the task's current round, in plan order.
func (s *Store) ListSteps(ctx context.Context, taskID string) ([]Step, error) {
	var out []Step
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out, err = listSteps(ctx, tx, taskID, t.PlanRev)
		return err
	})
	return out, err
}

func insertStep(ctx context.Context, tx *sql.Tx, st Step) error {
	deps, _ := json.Marshal(st.Depends)
	_, err := tx.ExecContext(ctx, `INSERT INTO steps(`+stepCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		st.ID, st.TaskID, st.Rev, st.Seq, st.Kind, st.Title, st.Category, st.Instructions, string(deps), st.Resource,
		st.State, st.Result, st.Error, st.CreatedAt, st.StartedAt, st.FinishedAt, st.Repo, st.EnvID, st.EnvNote, st.Agent, st.Approved, st.Branch, st.Diff, st.Landed, st.LandNote, st.Action, st.Change)
	return err
}

// BeginRound starts a round of work on a task and returns its root step, already running.
// sourceIDs are the messages the round is based on; SaveWorkResult compares against them later.
// Called again for the same round (a retried job), it returns the same root.
func (s *Store) BeginRound(ctx context.Context, taskID string, sourceIDs []string) (root Step, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		sources, _ := json.Marshal(slices.Sorted(slices.Values(sourceIDs)))
		now := nowMS()
		current, err := listSteps(ctx, tx, taskID, t.PlanRev)
		if err != nil {
			return err
		}
		for _, st := range current {
			if st.Seq == 0 && st.State == StepRunning {
				root = st
				_, err := tx.ExecContext(ctx, `UPDATE tasks SET round_sources=? WHERE id=?`, string(sources), taskID)
				return err
			}
		}
		rev := t.PlanRev + 1
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, finished_at=? WHERE task_id=? AND state IN (?,?,?,?)`,
			StepCancelled, now, taskID, StepPending, StepQueued, StepRunning, StepApproval); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET plan_rev=?, round_sources=? WHERE id=?`, rev, string(sources), taskID); err != nil {
			return err
		}
		root = Step{ID: newID("step"), TaskID: taskID, Rev: rev, Kind: StepAnswer, Title: "調査と回答", Category: t.Category,
			Depends: []Dep{}, State: StepRunning, CreatedAt: now, StartedAt: now}
		return insertStep(ctx, tx, root)
	})
	return root, err
}

// RoundSources returns the source messages the task's current round is based on.
func (s *Store) RoundSources(ctx context.Context, taskID string) ([]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT round_sources FROM tasks WHERE id=?`, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	out := []string{}
	if err == nil && raw != "" {
		json.Unmarshal([]byte(raw), &out)
	}
	return out, err
}

// PlanPart is one part of a plan, as proposed by the secretary. Key is the plan's own name for the part,
// used by other parts to depend on it.
type PlanPart struct {
	Key          string
	Title        string
	Category     string
	Instructions string
	Resource     string
	Repo         string
	// Action is ActionCheck or ActionHost for a part that works in an environment; Route then names it.
	Action string
	// Change is what an ActionConfig part changes in the environment.
	Change string
	// Route is where the rules send the part; set for coding parts only.
	Route Route
	Deps  []PlanDep
}

type PlanDep struct {
	Key  string
	Need string
}

// CreatePlan records that the root step split the task: the parts are created, followed by a final step that
// waits for all of them (whatever their outcome) and produces the task's result. Parts whose dependencies are
// already met are queued at once. It does nothing if the root's round has been replaced.
func (s *Store) CreatePlan(ctx context.Context, rootID, category string, parts []PlanPart) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		root, err := getStep(ctx, tx, rootID)
		if err != nil {
			return err
		}
		t, err := getTask(ctx, tx, root.TaskID)
		if err != nil {
			return err
		}
		if root.State != StepRunning || root.Rev != t.PlanRev {
			return nil
		}
		now := nowMS()
		ids := map[string]string{}
		for _, p := range parts {
			ids[p.Key] = newID("step")
		}
		final := Step{ID: newID("step"), TaskID: t.ID, Rev: root.Rev, Seq: len(parts) + 1, Kind: StepFinal, Title: "まとめと回答",
			Category: category, Depends: []Dep{}, State: StepPending, CreatedAt: now}
		for i, p := range parts {
			st := Step{ID: ids[p.Key], TaskID: t.ID, Rev: root.Rev, Seq: i + 1, Kind: StepPart, Title: p.Title, Category: p.Category,
				Instructions: p.Instructions, Resource: p.Resource, Repo: p.Repo, EnvID: p.Route.EnvID, EnvNote: p.Route.Note, Agent: p.Route.Agent, Action: p.Action, Change: p.Change,
				Depends: []Dep{}, State: StepPending, CreatedAt: now}
			for _, d := range p.Deps {
				if id, ok := ids[d.Key]; ok && d.Key != p.Key {
					st.Depends = append(st.Depends, Dep{Step: id, Need: d.Need})
				}
			}
			if err := insertStep(ctx, tx, st); err != nil {
				return err
			}
			final.Depends = append(final.Depends, Dep{Step: st.ID, Need: NeedFinished})
		}
		if err := insertStep(ctx, tx, final); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET kind=?, title=?, category=?, state=?, result=?, finished_at=? WHERE id=?`,
			StepPlan, "計画", category, StepDone, fmt.Sprintf("%d個のステップに分けました。", len(parts)), now, root.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET category=?, updated_at=? WHERE id=?`, category, now, t.ID); err != nil {
			return err
		}
		if err := logActivity(ctx, tx, "task_planned", t.ID, fmt.Sprintf("%d個のステップに分けました", len(parts)), now); err != nil {
			return err
		}
		return advance(ctx, tx, t.ID, root.Rev, now)
	})
}

// FinishStep records the outcome of a running step (state is StepDone or StepFailed) and moves its round on:
// steps that were waiting for it are queued, or skipped if they needed it to succeed.
// A step that is no longer running (its round was replaced) is left alone; finished reports whether it counted.
func (s *Store) FinishStep(ctx context.Context, id, state, result, errMsg string) (finished bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, id)
		if err != nil {
			return err
		}
		if st.State != StepRunning {
			return nil
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, result=?, error=?, finished_at=? WHERE id=?`, state, result, errMsg, now, id); err != nil {
			return err
		}
		finished = true
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		return advance(ctx, tx, st.TaskID, st.Rev, now)
	})
	return finished, err
}

// FailRoot marks the running root step of the task's current round as failed (the round could not even start).
func (s *Store) FailRoot(ctx context.Context, taskID, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET state=?, error=?, finished_at=? WHERE task_id=? AND seq=0 AND state=?
		AND rev=(SELECT plan_rev FROM tasks WHERE id=?)`, StepFailed, errMsg, nowMS(), taskID, StepRunning, taskID)
	return err
}

// advance queues every pending step whose dependencies are met and skips those whose dependencies can no
// longer be met. Skipping can unblock or doom further steps, so it repeats until nothing changes.
func advance(ctx context.Context, tx *sql.Tx, taskID string, rev int, now int64) error {
	for {
		steps, err := listSteps(ctx, tx, taskID, rev)
		if err != nil {
			return err
		}
		byID := map[string]Step{}
		for _, st := range steps {
			byID[st.ID] = st
		}
		changed := false
		for _, st := range steps {
			if st.State != StepPending {
				continue
			}
			ready, doomed := true, false
			for _, d := range st.Depends {
				dep, ok := byID[d.Step]
				if !ok {
					continue
				}
				if !dep.terminal() {
					ready = false
				} else if d.Need == NeedSuccess && dep.State != StepDone {
					doomed = true
				}
			}
			switch {
			case doomed:
				if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=?, error=?, finished_at=? WHERE id=?`,
					StepSkipped, "前のステップが成功しなかったため実行しませんでした", now, st.ID); err != nil {
					return err
				}
				changed = true
			case ready:
				if _, err := tx.ExecContext(ctx, `UPDATE steps SET state=? WHERE id=?`, StepQueued, st.ID); err != nil {
					return err
				}
				if err := enqueue(ctx, tx, JobStep, st.ID, now); err != nil {
					return err
				}
			}
		}
		if !changed {
			return nil
		}
	}
}

// GraphTask is a task with the steps of its current round, for the step graph.
type GraphTask struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	State    string `json:"state"`
	Category string `json:"category"`
	Steps    []Step `json:"steps"`
}

// ListGraph returns the tasks that have steps, newest first. Finished tasks are left out unless includeDone.
// With a projectID, only that project's tasks are returned (see projectTasks); the limit applies to those.
func (s *Store) ListGraph(ctx context.Context, includeDone bool, projectID string, limit int) ([]GraphTask, error) {
	out := []GraphTask{}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id,title,state,category,plan_rev FROM tasks
			WHERE plan_rev>0 AND (?1 OR state<>?2) AND (?4='' OR id IN (`+projectTasks+`4))
			ORDER BY created_at DESC, id DESC LIMIT ?3`, includeDone, TaskDone, limit, projectID)
		if err != nil {
			return err
		}
		var revs []int
		for rows.Next() {
			var g GraphTask
			var rev int
			if err := rows.Scan(&g.ID, &g.Title, &g.State, &g.Category, &rev); err != nil {
				rows.Close()
				return err
			}
			out, revs = append(out, g), append(revs, rev)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range out {
			if out[i].Steps, err = listSteps(ctx, tx, out[i].ID, revs[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
