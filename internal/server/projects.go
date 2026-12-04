package server

import (
	"net/http"

	"kanbo/internal/store"
)

// Projects and their candidates: what the user keeps working on, and what might be done there one day.
// A candidate is started by turning it into a request of the user's own, which the secretary then takes up
// like any other.

func (s *Server) projectRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/projects", s.listProjects)
	mux.HandleFunc("POST /api/projects", s.saveProject)
	mux.HandleFunc("PUT /api/projects/{id}", s.saveProject)
	mux.HandleFunc("DELETE /api/projects/{id}", s.deleteProject)
	mux.HandleFunc("POST /api/projects/{id}/candidates", s.addCandidate)
	mux.HandleFunc("GET /api/projects/{id}/chat", s.listChat)
	mux.HandleFunc("POST /api/projects/{id}/chat", s.sendChat)
	mux.HandleFunc("DELETE /api/projects/{id}/chat", s.clearChat)
	mux.HandleFunc("PUT /api/candidates/{id}", s.updateCandidate)
	mux.HandleFunc("DELETE /api/candidates/{id}", s.deleteCandidate)
	mux.HandleFunc("POST /api/candidates/{id}/move", s.moveCandidate)
	mux.HandleFunc("POST /api/candidates/{id}/start", s.startCandidate)
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.Store.ListProjects(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	envs, _, err := s.Store.Routing(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	type env struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	names := []env{}
	for _, e := range envs {
		names = append(names, env{e.ID, e.Name})
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects, "environments": names})
}

func (s *Server) saveProject(w http.ResponseWriter, r *http.Request) {
	var in store.Project
	if !readJSON(w, r, &in) {
		return
	}
	in.ID = r.PathValue("id") // empty on POST: create
	p, err := s.Store.SaveProject(r.Context(), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"project": p})
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteProject(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) addCandidate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	c, _, err := s.Store.AddCandidate(r.Context(), r.PathValue("id"), in.Title, in.Body)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"candidate": c})
}

func (s *Server) updateCandidate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		State string `json:"state"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.Store.UpdateCandidate(r.Context(), r.PathValue("id"), in.Title, in.Body, in.State)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"candidate": c})
}

func (s *Server) deleteCandidate(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteCandidate(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) moveCandidate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Up bool `json:"up"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.MoveCandidate(r.Context(), r.PathValue("id"), in.Up); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// startCandidate turns a candidate into a request of the user's own: the secretary takes it up like any
// other, and the candidate follows the task it becomes.
func (s *Server) startCandidate(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readJSON(w, r, &in) {
		return
	}
	c, err := s.Store.GetCandidate(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.Store.GetProject(r.Context(), c.ProjectID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if c.State == store.CandidateStarted || c.State == store.CandidateDone {
		writeErr(w, store.ErrBadState)
		return
	}
	text := "プロジェクト「" + p.Name + "」の候補「" + c.Title + "」を実装してください。"
	if c.Body != "" {
		text += "\n\n" + c.Body
	}
	ev, _, err := s.Store.AddEvent(r.Context(), "", store.ChannelManual, store.SenderSelf, text, "")
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.Store.StartCandidate(r.Context(), c.ID, ev.ID, ""); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]any{"event": ev})
}
