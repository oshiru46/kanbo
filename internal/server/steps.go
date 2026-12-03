package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"kanbo/internal/store"
)

// answerStep is the human answering the question a step stopped with. An empty text tells the step to go
// on without an answer.
func (s *Server) answerStep(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len([]rune(in.Text)) > 4000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the answer is too long"})
		return
	}
	if err := s.Store.AnswerStep(r.Context(), r.PathValue("id"), in.Text); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// stepQuestions lists what a step asked the human, and what was answered.
func (s *Server) stepQuestions(w http.ResponseWriter, r *http.Request) {
	qs, err := s.Store.ListStepQuestions(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]store.StepQuestion{"questions": qs})
}

// shotName accepts only the names the engine gives the pictures it keeps.
func shotName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".png") {
		return false
	}
	for _, r := range name {
		if !(r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func (s *Server) shotsDir(stepID string) string {
	if s.ShotsDir == "" || !strings.HasPrefix(stepID, "step_") || strings.ContainsAny(stepID, `/\.`) {
		return ""
	}
	return filepath.Join(s.ShotsDir, stepID)
}

// stepShots lists the pictures of pages a step left.
func (s *Server) stepShots(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]string{"shots": s.shotNames(r.PathValue("id"))})
}

func (s *Server) shotNames(stepID string) []string {
	names := []string{}
	if dir := s.shotsDir(stepID); dir != "" {
		entries, _ := os.ReadDir(dir)
		for _, en := range entries {
			if !en.IsDir() && shotName(en.Name()) {
				names = append(names, en.Name())
			}
		}
	}
	return names
}

// stepShot serves one of them.
func (s *Server) stepShot(w http.ResponseWriter, r *http.Request) {
	dir, name := s.shotsDir(r.PathValue("id")), r.PathValue("name")
	if dir == "" || !shotName(name) {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(b)
}
