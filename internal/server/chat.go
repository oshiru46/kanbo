package server

import (
	"net/http"

	"kanbo/internal/store"
)

// The chat in a project's screen: a conversation about the project with the secretary, kept per project.
// It is only talk: nothing said there adds a candidate or starts work. Each repository of the project has a
// conversation of its own ("repo" in the query, "repo_id" in a message; see repoFilter), in which the
// secretary takes that repository as what is talked about.

func (s *Server) listChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetProject(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	msgs, err := s.Store.ListRepoChat(r.Context(), id, repoFilter(r), 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// sendChat returns when the secretary has answered, with the conversation the message went into. If it
// cannot, the user's message stays in the conversation and the error is reported.
func (s *Server) sendChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text   string `json:"text"`
		RepoID string `json:"repo_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if s.Chat == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "chat is not available"})
		return
	}
	if _, err := s.Chat(r.Context(), r.PathValue("id"), in.RepoID, in.Text); err != nil {
		writeErr(w, err)
		return
	}
	msgs, err := s.Store.ListRepoChat(r.Context(), r.PathValue("id"), store.OnlyRepo(in.RepoID), 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) clearChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetProject(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.Store.ClearRepoChat(r.Context(), id, repoFilter(r)); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
