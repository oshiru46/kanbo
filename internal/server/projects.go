package server

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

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
	mux.HandleFunc("POST /api/projects/{id}/instruct", s.instruct)
	mux.HandleFunc("GET /api/projects/{id}/activity", s.projectActivity)
	mux.HandleFunc("GET /api/nav", s.getNav)
	mux.HandleFunc("PUT /api/nav/order", s.saveNavOrder)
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
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects, "environments": names, "kinds": store.ProjectKinds()})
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

// instruct takes an instruction given in a project's screen. It becomes a request of the user's own like
// any other, with the project's name, repository, environment and candidates written in front of it, so
// that it need not say where the work is. It is also listed as a started candidate of the project, which
// is how the project's screen shows the task it becomes.
func (s *Server) instruct(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text   string   `json:"text"`
		Images []string `json:"images"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Text = strings.TrimSpace(in.Text)
	if in.Text == "" || len([]rune(in.Text)) > 8000 {
		writeErr(w, fmt.Errorf("%w: 指示は1〜8000文字で書いてください", store.ErrBadInput))
		return
	}
	p, err := s.Store.GetProject(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	pics, ok := decodePics(w, in.Images)
	if !ok {
		return
	}
	envName := ""
	if p.EnvID != "" {
		envs, _, err := s.Store.Routing(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		for _, e := range envs {
			if e.ID == p.EnvID {
				envName = e.Name
			}
		}
	}
	ev, _, err := s.Store.AddEvent(r.Context(), "", store.ChannelManual, store.SenderSelf, projectInstruction(p, envName, in.Text), "")
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(pics) > 0 {
		if err := s.Store.AddEventImages(r.Context(), ev.ID, pics); err != nil {
			writeErr(w, err)
			return
		}
		ev, _ = s.Store.GetEvent(r.Context(), ev.ID)
	}
	// List it on the project, under a title of its own that no candidate has. A candidate holds less text
	// than an instruction may have: the listing is cut short, the secretary got all of it.
	title := []rune(strings.Join(strings.Fields(in.Text), " "))
	if len(title) > 100 {
		title = title[:100]
	}
	body := in.Text
	const more = "…（以下略）"
	if r := []rune(body); len(r) > store.MaxCandidateBody {
		body = string(r[:store.MaxCandidateBody-len([]rune(more))]) + more
	}
	linked := false
	for n := 1; n <= 50 && !linked; n++ {
		t := string(title)
		if n > 1 {
			t = fmt.Sprintf("%s (%d)", t, n)
		}
		c, added, err := s.Store.AddCandidate(r.Context(), p.ID, t, body)
		if err != nil {
			slog.Warn("list an instruction on its project", "project", p.ID, "event", ev.ID, "err", err)
			break
		}
		if !added {
			continue
		}
		if err := s.Store.StartCandidate(r.Context(), c.ID, ev.ID, ""); err != nil {
			slog.Warn("tie an instruction to its project", "project", p.ID, "event", ev.ID, "err", err)
			break
		}
		linked = true
	}
	s.changed()
	// The request is on its way either way; linked says whether the project's screen will show it.
	writeJSON(w, http.StatusCreated, map[string]any{"event": ev, "linked": linked})
}

// projectInstruction writes the request that an instruction in a project's screen becomes: the project's
// facts first, then what the user asked for.
func projectInstruction(p store.Project, envName, text string) string {
	var b strings.Builder
	b.WriteString("プロジェクト「" + p.Name + "」の画面からの指示です。")
	if p.Description != "" {
		b.WriteString("\n説明: " + p.Description)
	}
	if p.Repo != "" {
		b.WriteString("\nrepo: " + p.Repo)
	}
	if envName != "" {
		b.WriteString("\nenvironment: " + envName)
	}
	var cands []string
	for _, c := range p.Candidates {
		if c.State == store.CandidateOpen || c.State == store.CandidateStarted {
			line := "- " + c.Title + "（" + c.State + "）"
			if c.Body != "" {
				body := []rune(strings.Join(strings.Fields(c.Body), " "))
				if len(body) > 300 {
					body = body[:300]
				}
				line += ": " + string(body)
			}
			cands = append(cands, line)
		}
	}
	if len(cands) > 0 {
		b.WriteString("\n既存の候補:\n" + strings.Join(cands, "\n"))
	}
	b.WriteString("\n\n指示:\n" + text)
	return b.String()
}

// getNav returns the items of the left-hand column in the user's order (projects and the items outside any
// project alike), and the kinds a project can have.
func (s *Server) getNav(w http.ResponseWriter, r *http.Request) {
	items, err := s.Store.NavOrder(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "kinds": store.ProjectKinds()})
}

// saveNavOrder stores the order the user dragged the left-hand column into.
func (s *Server) saveNavOrder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Items []string `json:"items"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	items, err := s.Store.SaveNavOrder(r.Context(), in.Items)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// projectActivity lists the AI's work on the project's tasks: steps running, waiting, failed or waiting
// for approval.
func (s *Server) projectActivity(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.ProjectActivity(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activity": a})
}
