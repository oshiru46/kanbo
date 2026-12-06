package server

import (
	"context"
	"net/http"
	"strconv"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// The development screen of a project: its repositories with their sessions (tasks), the conversation of a
// session, and the timeline of their steps. The data comes from store.DevView; here the agent of each step
// is resolved the way the engine resolves it, and, when asked, the worktrees of the repositories are matched
// to the steps and sessions they were made for.

func (s *Server) devRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects/{id}/dev", s.projectDev)
}

// devStep is a step with what the screen needs to tell about its agent and its folder.
type devStep struct {
	store.DevStep
	// Agent is the agent the step ran (or will run) with, as the engine picks it: the step's own, else its
	// environment's, else the default (a step without an environment: the task's, else the default).
	// Provider is the agent CLI of it ("claude", "codex", ...).
	Agent    string `json:"agent"`
	Provider string `json:"provider"`
	// CanChangeFiles says that the step could change files: it committed to a branch, or it works in a
	// repository in an environment with an agent that can change files. False for a step of an agent that
	// only reads (Codex) and for steps that only answer.
	CanChangeFiles bool `json:"can_change_files"`
	// Worktree is the folder Kanbo made for the step (data/worktrees/<step id>), when worktrees were asked for
	// and it is still there; empty otherwise (a finished step's folder is removed).
	Worktree string `json:"worktree"`
}

type devSession struct {
	store.DevSession
	Steps []devStep `json:"steps"`
	// Worktrees are the folders still there on the task's work branch, when worktrees were asked for.
	Worktrees []devWorktree `json:"worktrees"`
}

type devWorktree struct {
	store.Worktree
	RepoID string `json:"repo_id"`
}

type devView struct {
	store.DevView
	Sessions []devSession `json:"sessions"`
	// Worktrees are those of each repository, in the project's order, when asked for (worktrees=1); null
	// otherwise. Listing them runs git in each repository's environment, so the screen asks for them on
	// opening and on demand, not on every refresh.
	Worktrees []store.Worktrees `json:"worktrees"`
}

// projectDev answers GET /api/projects/{id}/dev. Parameters: since (ms; leaves out sessions last active
// before it, except those running or waiting for the human), limit (most recent sessions kept), worktrees=1
// (also list and match the worktrees).
func (s *Server) projectDev(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var dq store.DevQuery
	dq.Since, _ = strconv.ParseInt(q.Get("since"), 10, 64)
	dq.Limit, _ = strconv.Atoi(q.Get("limit"))
	v, err := s.Store.DevView(r.Context(), r.PathValue("id"), dq)
	if err != nil {
		writeErr(w, err)
		return
	}
	settings, err := s.effectiveSettings(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	envs, _, err := s.Store.Routing(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	envAgent := map[string]string{}
	for _, e := range envs {
		envAgent[e.ID] = e.Agent
	}
	out := devView{DevView: v, Sessions: make([]devSession, len(v.Sessions))}
	for i, se := range v.Sessions {
		ds := devSession{DevSession: se, Steps: make([]devStep, len(se.Steps)), Worktrees: []devWorktree{}}
		for j, st := range se.Steps {
			ds.Steps[j] = s.devStep(st, se.Agent, envAgent, settings[store.SettingWorkAgent])
		}
		out.Sessions[i] = ds
	}
	if q.Get("worktrees") == "1" {
		out.Worktrees = s.reposWorktrees(r.Context(), v.Repos)
		matchWorktrees(out.Sessions, out.Worktrees)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) devStep(st store.DevStep, taskAgent string, envAgent map[string]string, defaultAgent string) devStep {
	d := devStep{DevStep: st}
	agent := st.Agent
	if st.EnvID != "" {
		if agent == "" {
			agent = envAgent[st.EnvID]
		}
	} else if agent == "" {
		agent = taskAgent
	}
	if agent == "" {
		agent = defaultAgent
	}
	d.Agent = agent
	d.Provider, _ = llm.ParseSpec(agent)
	d.CanChangeFiles = st.Branch != "" || st.Repo != "" && st.EnvID != "" && s.Agents != nil && s.Agents.CanCode(agent)
	return d
}

// reposWorktrees lists the worktrees of each repository at the same time, in the repositories' order.
func (s *Server) reposWorktrees(ctx context.Context, repos []store.Repo) []store.Worktrees {
	out := make([]store.Worktrees, len(repos))
	done := make(chan struct{})
	for i, repo := range repos {
		go func() {
			out[i] = s.worktreesOf(ctx, repo) // each bounded in time by the engine
			done <- struct{}{}
		}()
	}
	for range repos {
		<-done
	}
	return out
}

// matchWorktrees gives each step the folder made for it, and each session the folders on its work branch.
func matchWorktrees(sessions []devSession, repos []store.Worktrees) {
	byStep := map[string]string{}
	byTask := map[string][]devWorktree{}
	for _, r := range repos {
		for _, w := range r.Worktrees {
			if w.StepID != "" {
				byStep[w.StepID] = w.Path
			}
			if w.TaskID != "" {
				byTask[w.TaskID] = append(byTask[w.TaskID], devWorktree{Worktree: w, RepoID: r.RepoID})
			}
		}
	}
	for i := range sessions {
		se := &sessions[i]
		for j := range se.Steps {
			se.Steps[j].Worktree = byStep[se.Steps[j].ID]
		}
		if ws := byTask[se.ID]; ws != nil {
			se.Worktrees = ws
		}
	}
}
