package server

import (
	"net/http"
)

// Memories: what the secretary remembers about the user across tasks. The user can read, add, correct and
// remove every one of them here.

func (s *Server) memoryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/memories", s.listMemories)
	mux.HandleFunc("POST /api/memories", s.saveMemory)
	mux.HandleFunc("PUT /api/memories/{id}", s.saveMemory)
	mux.HandleFunc("DELETE /api/memories/{id}", s.deleteMemory)
}

func (s *Server) listMemories(w http.ResponseWriter, r *http.Request) {
	memories, err := s.Store.ListMemories(r.Context(), 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"memories": memories})
}

func (s *Server) saveMemory(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	m, err := s.Store.SaveMemory(r.Context(), r.PathValue("id"), in.Text) // empty id on POST: create
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"memory": m})
}

func (s *Server) deleteMemory(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteMemory(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
