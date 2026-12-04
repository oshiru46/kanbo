package server

import (
	"net/http"
)

// The chat in a project's screen: a conversation about the project with the secretary, kept per project.
// It is only talk: nothing said there adds a candidate or starts work.

func (s *Server) listChat(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.GetProject(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	msgs, err := s.Store.ListChat(r.Context(), id, 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// sendChat returns when the secretary has answered. If it cannot, the user's message stays in the
// conversation and the error is reported.
func (s *Server) sendChat(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if s.Chat == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "chat is not available"})
		return
	}
	if _, err := s.Chat(r.Context(), r.PathValue("id"), in.Text); err != nil {
		writeErr(w, err)
		return
	}
	msgs, err := s.Store.ListChat(r.Context(), r.PathValue("id"), 0)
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
	if err := s.Store.ClearChat(r.Context(), id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
