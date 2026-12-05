package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Execution environments are the places where coding steps are meant to run, and routing rules decide which
// environment a step goes to. Registering and routing is all there is so far: nothing is executed in them yet.

// Environment kinds.
const (
	EnvLocal  = "local"  // this machine, the CLI started directly
	EnvWSL    = "wsl"    // a WSL distribution on this machine
	EnvRemote = "remote" // another host, over SSH
)

// CategoryCoding is the step category that execution environments are for.
const CategoryCoding = "coding"

type Environment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Target is the WSL distribution or the SSH host; unused for a local environment.
	Target string `json:"target"`
	// Agent is the agent that works there ("provider" or "provider:model").
	Agent string `json:"agent"`
	// Workdirs are the folders the agent may work in. A step whose repository lies outside them does not fit.
	Workdirs    []string `json:"workdirs"`
	MaxParallel int      `json:"max_parallel"`
	Enabled     bool     `json:"enabled"`
	// Default marks the environment used when no rule matches. At most one environment is the default.
	Default bool `json:"default"`
	// Auto marks an environment Kanbo registered by itself at startup.
	Auto bool `json:"auto"`
	// AutoRun lets steps change files there without asking first. Off (the default), every run waits for
	// the human to allow it.
	AutoRun bool `json:"auto_run"`
	// AllowShell lets the agent run commands (tests, builds). Commands are not confined to the work folder.
	AllowShell bool `json:"allow_shell"`
	// PushRepos are the repositories (or folders of repositories) whose work branch may be pushed.
	PushRepos []string `json:"push_repos"`
	// ReleasePushRepos are the repositories whose branch the work was taken into is pushed after taking in.
	// Empty (the default): releasing stays with the human. Only repositories also in PushRepos count.
	ReleasePushRepos []string `json:"release_push_repos"`
	// ManualMerge keeps finished work on its branch until the human takes it in. Off (the default), Kanbo
	// merges it into the branch it started from as soon as the task's steps are done.
	ManualMerge bool `json:"manual_merge"`
	// AutoOps lets the commands a step asks Kanbo to run (see ops.go) through without asking. Off (the
	// default), each batch waits for the human.
	AutoOps bool `json:"auto_ops"`
	// AfterMerge are commands run in a repository once finished work was taken into its checked-out
	// branch: building and restarting what runs from there, say.
	AfterMerge []MergeCommand `json:"after_merge"`
	// BeforeMerge are commands run in a repository, on a checkout of the work branch, before finished work
	// is taken in (tests, say). One that fails keeps the work on its branch for the human to decide.
	BeforeMerge []MergeCommand `json:"before_merge"`
	// HostWork lets steps run commands in the environment that are not about a repository: installing a
	// tool, looking at how the machine is set up. Off (the default), such requests are answered in writing.
	HostWork bool `json:"host_work"`
	// Herdr runs coding steps as interactive agent sessions in herdr (https://herdr.dev) where the steps
	// run, so the human can watch them and step in. Off (the default), they run headless.
	Herdr bool `json:"herdr"`
	// StepMinutes is how long the agent may work on one coding step before it is stopped and started
	// again from where it was. 0 means the default.
	StepMinutes int `json:"step_minutes"`
	// GuideRepos are the repositories (or folders of repositories) whose own instructions for agents
	// (AGENTS.md or CLAUDE.md at the top) are handed to coding steps as the user's rules for working there.
	GuideRepos []string `json:"guide_repos"`
	// AllowWeb lets the agent search the web and read pages while it works on a coding step.
	AllowWeb bool `json:"allow_web"`
	// HomeBranches name, per repository, the branch finished work goes into, kept checked out in a worktree
	// of Kanbo's own instead of in the user's folder. Work on such a repository starts from that branch, is
	// merged there, and the commands before and after a merge run there: the user's folder, with whatever is
	// uncommitted in it, is never touched. The user brings the work over with git when they want it.
	HomeBranches []HomeBranch `json:"home_branches"`
	// Native runs coding steps the way Claude Code itself is set up for this user: its own tools, skills,
	// CLAUDE.md, MCP servers and permissions, instead of the fixed, narrow set Kanbo otherwise allows. What
	// Claude Code gains later then reaches the steps without a change to Kanbo. Off is the confined way.
	Native    bool  `json:"native"`
	CreatedAt int64 `json:"created_at"`
}

// HomeBranch is a repository and the branch of it that Kanbo keeps checked out in a worktree of its own.
type HomeBranch struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
}

// EnvCheck is one thing looked at when an environment is tested: what was checked, how it went ("ok",
// "warn", "fail", or "skip" when it was not tried) and what to tell the human.
type EnvCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// MergeCommand is run in the repositories at or under Repo after work was taken in there.
type MergeCommand struct {
	Repo    string `json:"repo"`
	Command string `json:"command"`
}

// Rule sends matching coding steps to an environment. Every condition that is set must hold; an empty
// condition matches anything. Rules are tried in Position order and the first match wins.
type Rule struct {
	ID       string `json:"id"`
	Position int    `json:"position"`
	Name     string `json:"name"`
	// PathPrefix matches the step's repository location, e.g. D:\workspace or /home/me/src.
	PathPrefix string `json:"path_prefix"`
	// Keywords are comma-separated; one of them appearing in the step's title or instructions is enough.
	Keywords string `json:"keywords"`
	EnvID    string `json:"environment_id"`
	// Agent overrides the environment's agent for steps matched by this rule; empty = the environment's own.
	Agent   string `json:"agent"`
	Enabled bool   `json:"enabled"`
}

const envCols = `id,name,kind,target,agent,workdirs,max_parallel,enabled,is_default,auto,created_at,auto_run,allow_shell,push_repos,manual_merge,auto_ops,after_merge,host_work,herdr,step_minutes,guide_repos,allow_web,before_merge,release_push_repos,native,home_branches`

func scanEnv(row interface{ Scan(...any) error }) (Environment, error) {
	var e Environment
	var dirs, push, after, guide, before, release, homes string
	err := row.Scan(&e.ID, &e.Name, &e.Kind, &e.Target, &e.Agent, &dirs, &e.MaxParallel, &e.Enabled, &e.Default, &e.Auto, &e.CreatedAt,
		&e.AutoRun, &e.AllowShell, &push, &e.ManualMerge, &e.AutoOps, &after, &e.HostWork, &e.Herdr, &e.StepMinutes, &guide, &e.AllowWeb, &before, &release, &e.Native, &homes)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	e.Workdirs, e.PushRepos, e.AfterMerge, e.GuideRepos = []string{}, []string{}, []MergeCommand{}, []string{}
	if err == nil && guide != "" {
		json.Unmarshal([]byte(guide), &e.GuideRepos)
	}
	e.ReleasePushRepos = []string{}
	if err == nil && release != "" {
		json.Unmarshal([]byte(release), &e.ReleasePushRepos)
	}
	e.HomeBranches = []HomeBranch{}
	if err == nil && homes != "" {
		json.Unmarshal([]byte(homes), &e.HomeBranches)
	}
	e.BeforeMerge = []MergeCommand{}
	if err == nil && before != "" {
		json.Unmarshal([]byte(before), &e.BeforeMerge)
	}
	if err == nil && after != "" {
		json.Unmarshal([]byte(after), &e.AfterMerge)
	}
	if err == nil && dirs != "" {
		json.Unmarshal([]byte(dirs), &e.Workdirs)
	}
	if err == nil && push != "" {
		json.Unmarshal([]byte(push), &e.PushRepos)
	}
	return e, err
}

func listEnvironments(ctx context.Context, q querier) ([]Environment, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+envCols+` FROM environments ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Environment{}
	for rows.Next() {
		e, err := scanEnv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func listRules(ctx context.Context, q querier) ([]Rule, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,position,name,path_prefix,keywords,environment_id,agent,enabled FROM routing_rules ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Rule{}
	for rows.Next() {
		var r Rule
		if err := rows.Scan(&r.ID, &r.Position, &r.Name, &r.PathPrefix, &r.Keywords, &r.EnvID, &r.Agent, &r.Enabled); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Routing returns everything needed to route a step: the environments and the rules in order.
func (s *Store) Routing(ctx context.Context) (envs []Environment, rules []Rule, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if envs, err = listEnvironments(ctx, tx); err != nil {
			return err
		}
		rules, err = listRules(ctx, tx)
		return err
	})
	return envs, rules, err
}

// The bounds of Environment.StepMinutes.
const (
	MinStepMinutes = 5
	MaxStepMinutes = 180
)

func validKind(kind string) bool { return kind == EnvLocal || kind == EnvWSL || kind == EnvRemote }

func cleanList(items []string) []string {
	out := []string{}
	for _, it := range items {
		if it = strings.TrimSpace(it); it != "" {
			out = append(out, it)
		}
	}
	return out
}

// SaveEnvironment creates the environment (empty ID) or updates it, and returns it as stored.
// Making it the default takes the mark away from any other.
func (s *Store) SaveEnvironment(ctx context.Context, e Environment) (Environment, error) {
	e.Name, e.Target, e.Agent, e.Workdirs = strings.TrimSpace(e.Name), strings.TrimSpace(e.Target), strings.TrimSpace(e.Agent), cleanList(e.Workdirs)
	e.PushRepos, e.GuideRepos, e.ReleasePushRepos = cleanList(e.PushRepos), cleanList(e.GuideRepos), cleanList(e.ReleasePushRepos)
	clean := func(list []MergeCommand, when string) ([]MergeCommand, error) {
		kept := []MergeCommand{}
		for _, c := range list {
			c.Repo, c.Command = strings.TrimSpace(c.Repo), strings.TrimSpace(c.Command)
			if c.Repo == "" && c.Command == "" {
				continue
			}
			if c.Repo == "" || c.Command == "" || len([]rune(c.Command)) > MaxOpCommand {
				return nil, fmt.Errorf("%w: a command %s merging needs a repository and a command of at most %d characters", ErrBadInput, when, MaxOpCommand)
			}
			kept = append(kept, c)
		}
		return kept, nil
	}
	var cerr error
	if e.AfterMerge, cerr = clean(e.AfterMerge, "after"); cerr != nil {
		return e, cerr
	}
	if e.BeforeMerge, cerr = clean(e.BeforeMerge, "before"); cerr != nil {
		return e, cerr
	}
	homes := []HomeBranch{}
	for _, b := range e.HomeBranches {
		b.Repo, b.Branch = strings.TrimSpace(b.Repo), strings.TrimSpace(b.Branch)
		if b.Repo == "" && b.Branch == "" {
			continue
		}
		if b.Repo == "" || b.Branch == "" || strings.HasPrefix(b.Branch, "-") || strings.ContainsAny(b.Branch, " \t~^:?*[\\") || strings.Contains(b.Branch, "..") {
			return e, fmt.Errorf("%w: a home branch needs a repository and the name of a branch", ErrBadInput)
		}
		homes = append(homes, b)
	}
	e.HomeBranches = homes
	switch {
	case e.Name == "":
		return e, fmt.Errorf("%w: name is required", ErrBadInput)
	case !validKind(e.Kind):
		return e, fmt.Errorf("%w: unknown kind %q", ErrBadInput, e.Kind)
	case e.Kind != EnvLocal && e.Target == "":
		return e, fmt.Errorf("%w: a WSL distribution or SSH host is required", ErrBadInput)
	case e.StepMinutes != 0 && (e.StepMinutes < MinStepMinutes || e.StepMinutes > MaxStepMinutes):
		return e, fmt.Errorf("%w: step_minutes must be between %d and %d, or 0 for the default", ErrBadInput, MinStepMinutes, MaxStepMinutes)
	case e.MaxParallel < 1 || e.MaxParallel > 16:
		return e, fmt.Errorf("%w: max_parallel must be between 1 and 16", ErrBadInput)
	}
	if e.Kind == EnvLocal {
		e.Target = ""
	}
	dirs, _ := json.Marshal(e.Workdirs)
	push, _ := json.Marshal(e.PushRepos)
	after, _ := json.Marshal(e.AfterMerge)
	before, _ := json.Marshal(e.BeforeMerge)
	guide, _ := json.Marshal(e.GuideRepos)
	release, _ := json.Marshal(e.ReleasePushRepos)
	homeJSON, _ := json.Marshal(e.HomeBranches)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if e.ID == "" {
			e.ID, e.CreatedAt = newID("env"), nowMS()
			if _, err := tx.ExecContext(ctx, `INSERT INTO environments(`+envCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				e.ID, e.Name, e.Kind, e.Target, e.Agent, string(dirs), e.MaxParallel, e.Enabled, e.Default, e.Auto, e.CreatedAt,
				e.AutoRun, e.AllowShell, string(push), e.ManualMerge, e.AutoOps, string(after), e.HostWork, e.Herdr, e.StepMinutes, string(guide), e.AllowWeb, string(before), string(release), e.Native, string(homeJSON)); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE environments SET name=?, kind=?, target=?, agent=?, workdirs=?, max_parallel=?, enabled=?, is_default=?, auto_run=?, allow_shell=?, push_repos=?, manual_merge=?, auto_ops=?, after_merge=?, host_work=?, herdr=?, step_minutes=?, guide_repos=?, allow_web=?, before_merge=?, release_push_repos=?, native=?, home_branches=? WHERE id=?`,
				e.Name, e.Kind, e.Target, e.Agent, string(dirs), e.MaxParallel, e.Enabled, e.Default, e.AutoRun, e.AllowShell, string(push), e.ManualMerge, e.AutoOps, string(after), e.HostWork, e.Herdr, e.StepMinutes, string(guide), e.AllowWeb, string(before), string(release), e.Native, string(homeJSON), e.ID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return ErrNotFound
			}
		}
		if e.Default {
			if _, err := tx.ExecContext(ctx, `UPDATE environments SET is_default=0 WHERE id<>?`, e.ID); err != nil {
				return err
			}
		}
		var err error
		e, err = scanEnv(tx.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE id=?`, e.ID))
		return err
	})
	return e, err
}

// DeleteEnvironment removes an environment. One that rules still point to cannot be removed.
func (s *Store) DeleteEnvironment(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM routing_rules WHERE environment_id=?`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: %d routing rule(s) still use this environment", ErrBadState, n)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM environments WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

const settingEnvAuto = "environment_auto_registered"

// EnsureDefaultEnvironment registers this machine as the default environment the first time Kanbo starts with
// an agent CLI installed. It happens once: if the user removes it, it does not come back.
func (s *Store) EnsureDefaultEnvironment(ctx context.Context, name, agent string) (created bool, err error) {
	done, err := s.GetSetting(ctx, settingEnvAuto)
	if err != nil || done != "" {
		return false, err
	}
	if _, err := s.SaveEnvironment(ctx, Environment{Name: name, Kind: EnvLocal, Agent: agent, MaxParallel: 1, Enabled: true, Default: true, Auto: true}); err != nil {
		return false, err
	}
	return true, s.SetSetting(ctx, settingEnvAuto, "1")
}

// SaveRule creates the rule (empty ID, added last) or updates it, and returns it as stored.
func (s *Store) SaveRule(ctx context.Context, r Rule) (Rule, error) {
	r.Name, r.PathPrefix, r.Keywords, r.Agent = strings.TrimSpace(r.Name), strings.TrimSpace(r.PathPrefix), strings.TrimSpace(r.Keywords), strings.TrimSpace(r.Agent)
	if r.Name == "" {
		return r, fmt.Errorf("%w: name is required", ErrBadInput)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM environments WHERE id=?`, r.EnvID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: unknown environment", ErrBadInput)
		}
		if r.ID == "" {
			r.ID = newID("rule")
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position),0)+1 FROM routing_rules`).Scan(&r.Position); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO routing_rules(id,position,name,path_prefix,keywords,environment_id,agent,enabled) VALUES(?,?,?,?,?,?,?,?)`,
				r.ID, r.Position, r.Name, r.PathPrefix, r.Keywords, r.EnvID, r.Agent, r.Enabled)
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE routing_rules SET name=?, path_prefix=?, keywords=?, environment_id=?, agent=?, enabled=? WHERE id=?`,
			r.Name, r.PathPrefix, r.Keywords, r.EnvID, r.Agent, r.Enabled, r.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return tx.QueryRowContext(ctx, `SELECT position FROM routing_rules WHERE id=?`, r.ID).Scan(&r.Position)
	})
	return r, err
}

func (s *Store) DeleteRule(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM routing_rules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MoveRule swaps the rule with its neighbour: up (earlier, tried first) or down.
func (s *Store) MoveRule(ctx context.Context, id string, up bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		rules, err := listRules(ctx, tx)
		if err != nil {
			return err
		}
		at := -1
		for i, r := range rules {
			if r.ID == id {
				at = i
			}
		}
		if at < 0 {
			return ErrNotFound
		}
		other := at + 1
		if up {
			other = at - 1
		}
		if other < 0 || other >= len(rules) {
			return nil
		}
		for _, p := range [][2]any{{rules[other].Position, rules[at].ID}, {rules[at].Position, rules[other].ID}} {
			if _, err := tx.ExecContext(ctx, `UPDATE routing_rules SET position=? WHERE id=?`, p[0], p[1]); err != nil {
				return err
			}
		}
		return nil
	})
}

// Route is the outcome of routing one step.
type Route struct {
	EnvID string `json:"environment_id"`
	// Agent is the agent that would work on the step there.
	Agent string `json:"agent"`
	// Note says how the environment was chosen, for the human and the decision trace.
	Note string `json:"note"`
}

func normPath(p string) string {
	return strings.TrimRight(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")), "/")
}

// Under reports whether path is dir or lies inside it.
func Under(path, dir string) bool {
	path, dir = normPath(path), normPath(dir)
	return dir != "" && (path == dir || strings.HasPrefix(path, dir+"/"))
}

// PickRoute decides where a coding step would run: the first enabled rule whose conditions all hold, else the
// default environment, else nowhere. A disabled environment is never chosen. text is the step's title and
// instructions; repo is its repository location and may be empty.
func PickRoute(envs []Environment, rules []Rule, text, repo string) Route {
	byID := map[string]Environment{}
	for _, e := range envs {
		byID[e.ID] = e
	}
	low := strings.ToLower(text)
	for _, r := range rules {
		env, ok := byID[r.EnvID]
		if !r.Enabled || !ok || !env.Enabled {
			continue
		}
		if r.PathPrefix != "" && !Under(repo, r.PathPrefix) {
			continue
		}
		if r.Keywords != "" {
			hit := false
			for _, k := range strings.Split(r.Keywords, ",") {
				if k = strings.ToLower(strings.TrimSpace(k)); k != "" && strings.Contains(low, k) {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		agent := r.Agent
		if agent == "" {
			agent = env.Agent
		}
		return Route{EnvID: env.ID, Agent: agent, Note: "ルール「" + r.Name + "」に一致"}
	}
	for _, e := range envs {
		if e.Default && e.Enabled {
			return Route{EnvID: e.ID, Agent: e.Agent, Note: "一致するルールがないため既定の環境"}
		}
	}
	return Route{Note: "一致するルールも既定の環境もありません"}
}

// SetStepEnvironment is the human choosing where a step runs, overriding the rules. Empty envID clears it.
func (s *Store) SetStepEnvironment(ctx context.Context, stepID, envID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := getStep(ctx, tx, stepID)
		if err != nil {
			return err
		}
		note := "人間が指定"
		if envID == "" {
			note = "人間が実行先を外しました"
		} else {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM environments WHERE id=?`, envID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: unknown environment", ErrBadInput)
			}
		}
		now := nowMS()
		if _, err := tx.ExecContext(ctx, `UPDATE steps SET env_id=?, env_note=?, agent='' WHERE id=?`, envID, note, stepID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, st.TaskID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO traces(kind,task_id,output,at) VALUES('human_override',?,?,?)`,
			st.TaskID, "ステップ「"+st.Title+"」の実行環境を人間が変更した（変更前の決め方："+st.EnvNote+"）。", now)
		return err
	})
}

// RouteStep records the repository a step works in and where the rules send it. It is how the secretary's
// routing is stored: a proposal the human can override with SetStepEnvironment.
func (s *Store) RouteStep(ctx context.Context, stepID, repo string, r Route) error {
	_, err := s.db.ExecContext(ctx, `UPDATE steps SET repo=?, env_id=?, env_note=?, agent=? WHERE id=?`, repo, r.EnvID, r.Note, r.Agent, stepID)
	return err
}

// GetEnvironment returns one environment.
func (s *Store) GetEnvironment(ctx context.Context, id string) (Environment, error) {
	return scanEnv(s.db.QueryRowContext(ctx, `SELECT `+envCols+` FROM environments WHERE id=?`, id))
}

// RepoResource is the exclusive resource that stands for a repository: steps working in the same repository
// must not run at the same time.
func RepoResource(repo string) string { return "repo:" + normPath(repo) }
