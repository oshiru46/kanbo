package engine

import (
	"context"
	"log/slog"
	"strings"

	"kanbo/internal/store"
)

// Projects and candidates, as the secretary sees and uses them. It is shown the projects, so that a request
// can name one instead of spelling out where its repository is, and their candidates, so that "do that one"
// has something to point at. It can put candidates on a project's list when the user asks for that, and
// say which candidate a task is the doing of. It never starts a candidate by itself: a candidate becomes
// work only through a request of the user's.

const (
	// How many candidates one answer may add, and how much of a candidate's text the secretary is shown.
	maxCandidatesAtOnce = 20
	maxCandidateShown   = 800
)

type candidateIn struct {
	Title string `json:"title"`
	// State is "open", "started", "done" or "dropped".
	State string `json:"state"`
	// Body is what the candidate is about; left out for those that are done or dropped.
	Body string `json:"body"`
}

type projectIn struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Repo        string `json:"repo"`
	Environment string `json:"environment"`
	// Repositories are the project's repositories, when it has more than one (Repo and Environment are
	// those of the first).
	Repositories []repoIn      `json:"repositories,omitempty"`
	Candidates   []candidateIn `json:"candidates"`
}

// repoIn is one repository of a project as the secretary is shown it.
type repoIn struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Environment string `json:"environment"`
	Description string `json:"description"`
}

// envName is the name of the environment of that id, or "".
func envName(envs []store.Environment, id string) string {
	for _, env := range envs {
		if id != "" && env.ID == id {
			return env.Name
		}
	}
	return ""
}

type candidateOut struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// The schema of the candidates an answer adds.
const candidatesSchema = `{"type":"array","items":{"type":"object","properties":{"title":{"type":"string"},"body":{"type":"string"}},"required":["title","body"],"additionalProperties":false}}`

// projectsIn lists the projects for the secretary.
func projectsIn(projects []store.Project, envs []store.Environment) []projectIn {
	out := []projectIn{}
	for _, p := range projects {
		in := projectIn{Name: p.Name, Description: p.Description, Repo: p.Repo, Environment: envName(envs, p.EnvID), Candidates: []candidateIn{}}
		if len(p.Repos) > 1 {
			for _, r := range p.Repos {
				in.Repositories = append(in.Repositories, repoIn{Name: r.Name, Path: r.Path, Environment: envName(envs, r.EnvID), Description: truncate(r.Description, maxCandidateShown)})
			}
		}
		for _, c := range p.Candidates {
			ci := candidateIn{Title: c.Title, State: c.State}
			if c.State == store.CandidateOpen || c.State == store.CandidateStarted {
				ci.Body = truncate(c.Body, maxCandidateShown)
			}
			in.Candidates = append(in.Candidates, ci)
		}
		out = append(out, in)
	}
	return out
}

func findProject(projects []store.Project, name string) (store.Project, bool) {
	name = strings.TrimSpace(name)
	for _, p := range projects {
		if name != "" && strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return store.Project{}, false
}

// applyProject does what the secretary's answer says about a project's candidates: it adds the ones the
// user asked to have listed, and notes which candidate this task is the doing of. Only for requests the
// user wrote themselves: text from someone else must not fill the user's lists.
func (e *Engine) applyProject(ctx context.Context, d store.TaskDetail, out workAnswer) {
	if !selfEntered(d.Sources) || strings.TrimSpace(out.Project) == "" {
		return
	}
	projects, err := e.Store.ListProjects(ctx)
	if err != nil {
		slog.Warn("projects", "err", err)
		return
	}
	p, ok := findProject(projects, out.Project)
	if !ok {
		return
	}
	for i, c := range out.CandidatesAdd {
		if i == maxCandidatesAtOnce {
			break
		}
		if _, _, err := e.Store.AddCandidate(ctx, p.ID, truncate(strings.TrimSpace(c.Title), 120), truncate(strings.TrimSpace(c.Body), 4000)); err != nil {
			slog.Warn("add candidate", "project", p.Name, "err", err)
		}
	}
	if title := strings.TrimSpace(out.CandidateStart); title != "" {
		for _, c := range p.Candidates {
			if strings.EqualFold(c.Title, title) && c.State != store.CandidateDone {
				if err := e.Store.StartCandidate(ctx, c.ID, "", d.Task.ID); err != nil {
					slog.Warn("start candidate", "candidate", c.Title, "err", err)
				}
				break
			}
		}
	}
}

// pickRoute decides where a coding step runs. A repository of a project that names an environment sends the
// steps working in it there; everything else goes by the rules.
func (e *Engine) pickRoute(ctx context.Context, envs []store.Environment, rules []store.Rule, text, repo string) store.Route {
	if repo = strings.TrimSpace(repo); repo != "" {
		projects, err := e.Store.ListProjects(ctx)
		if err != nil {
			slog.Warn("projects", "err", err)
		}
		for _, p := range projects {
			repos := p.Repos
			if len(repos) == 0 && p.Repo != "" {
				repos = []store.Repo{{Path: p.Repo, EnvID: p.EnvID}}
			}
			for _, r := range repos {
				if r.EnvID == "" || !store.Under(repo, r.Path) {
					continue
				}
				for _, env := range envs {
					if env.ID == r.EnvID && env.Enabled {
						note := "プロジェクト「" + p.Name + "」の実行環境"
						if len(repos) > 1 {
							note = "プロジェクト「" + p.Name + "」のリポジトリ「" + r.Name + "」の実行環境"
						}
						return store.Route{EnvID: env.ID, Note: note}
					}
				}
			}
		}
	}
	return store.PickRoute(envs, rules, text, repo)
}
