package server

import (
	"context"
	"net/http"

	"kanbo/internal/store"
)

// The repositories of a project, each a sub-project of its own (see store/repos.go), and the worktrees of
// each, for the screen that shows them under the project.

// Worktrees is the part of the engine that lists a repository's worktrees in its environment.
type Worktrees interface {
	Worktrees(ctx context.Context, repo store.Repo) store.Worktrees
}

func (s *Server) repoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects/{id}/repos", s.listRepos)
	mux.HandleFunc("POST /api/projects/{id}/repos", s.saveRepo)
	mux.HandleFunc("GET /api/projects/{id}/candidates", s.listCandidates)
	mux.HandleFunc("GET /api/projects/{id}/branches", s.projectBranches)
	mux.HandleFunc("GET /api/projects/{id}/worktrees", s.projectWorktrees)
	mux.HandleFunc("PUT /api/repos/{id}", s.saveRepo)
	mux.HandleFunc("DELETE /api/repos/{id}", s.deleteRepo)
	mux.HandleFunc("POST /api/repos/{id}/move", s.moveRepo)
	mux.HandleFunc("GET /api/repos/{id}/worktrees", s.repoWorktrees)
}

// repoFilter reads which repository a list is narrowed to: no "repo" parameter lists everything, "repo="
// what belongs to the project as a whole, and "repo=<id>" what belongs to that repository.
func repoFilter(r *http.Request) store.RepoFilter {
	if q := r.URL.Query(); q.Has("repo") {
		return store.OnlyRepo(q.Get("repo"))
	}
	return store.AllRepos
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.Store.ListRepos(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

// saveRepo adds a repository to a project (POST on the project) or changes one (PUT on the repository).
func (s *Server) saveRepo(w http.ResponseWriter, r *http.Request) {
	var in store.Repo
	if !readJSON(w, r, &in) {
		return
	}
	if r.Method == http.MethodPost {
		in.ID, in.ProjectID = "", r.PathValue("id")
	} else {
		in.ID = r.PathValue("id")
	}
	repo, err := s.Store.SaveRepo(r.Context(), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo})
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteRepo(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) moveRepo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Up bool `json:"up"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.MoveRepo(r.Context(), r.PathValue("id"), in.Up); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) listCandidates(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Store.ListCandidates(r.Context(), r.PathValue("id"), repoFilter(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": cs})
}

// projectBranches lists the work of the project waiting on its branch to be taken in or thrown away.
func (s *Server) projectBranches(w http.ResponseWriter, r *http.Request) {
	bs, err := s.Store.ProjectBranches(r.Context(), r.PathValue("id"), repoFilter(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": bs})
}

// repoWorktrees lists one repository's worktrees. A repository whose worktrees cannot be listed (its
// environment is out of reach, say) is answered with available false and the reason, not with an error.
func (s *Server) repoWorktrees(w http.ResponseWriter, r *http.Request) {
	repo, err := s.Store.GetRepo(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worktrees": s.worktreesOf(r.Context(), repo)})
}

// projectWorktrees lists the worktrees of each of the project's repositories, in the project's order.
func (s *Server) projectWorktrees(w http.ResponseWriter, r *http.Request) {
	repos, err := s.Store.ListRepos(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]store.Worktrees, len(repos))
	done := make(chan struct{})
	for i, repo := range repos {
		go func() {
			out[i] = s.worktreesOf(r.Context(), repo) // each bounded in time by the engine
			done <- struct{}{}
		}()
	}
	for range repos {
		<-done
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": out})
}

func (s *Server) worktreesOf(ctx context.Context, repo store.Repo) store.Worktrees {
	if s.Worktrees == nil {
		return store.Worktrees{RepoID: repo.ID, Path: repo.Path, Worktrees: []store.Worktree{}, Note: "この Kanbo では worktree を一覧できません"}
	}
	return s.Worktrees.Worktrees(ctx, repo)
}
