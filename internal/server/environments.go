package server

import (
	"context"
	"net/http"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// Execution environments and routing rules: where coding steps are meant to run, and how that is decided.

func (s *Server) environmentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/environments", s.listEnvironments)
	mux.HandleFunc("POST /api/environments", s.saveEnvironment)
	mux.HandleFunc("POST /api/environments/test", s.testEnvironment)
	mux.HandleFunc("PUT /api/environments/{id}", s.saveEnvironment)
	mux.HandleFunc("DELETE /api/environments/{id}", s.deleteEnvironment)
	mux.HandleFunc("POST /api/rules", s.saveRule)
	mux.HandleFunc("PUT /api/rules/{id}", s.saveRule)
	mux.HandleFunc("DELETE /api/rules/{id}", s.deleteRule)
	mux.HandleFunc("POST /api/rules/{id}/move", s.moveRule)
	mux.HandleFunc("PUT /api/steps/{id}/environment", s.setStepEnvironment)
	mux.HandleFunc("POST /api/steps/{id}/decision", s.decideStep)
	mux.HandleFunc("GET /api/steps/{id}/log", s.stepLog)
	mux.HandleFunc("POST /api/steps/{id}/answer", s.answerStep)
	mux.HandleFunc("GET /api/steps/{id}/questions", s.stepQuestions)
	mux.HandleFunc("GET /api/steps/{id}/shots", s.stepShots)
	mux.HandleFunc("GET /api/steps/{id}/shots/{name}", s.stepShot)
	mux.HandleFunc("POST /api/tasks/{id}/branch", s.settleBranch)
	mux.HandleFunc("POST /api/steps/{id}/stop", s.stopStep)
	mux.HandleFunc("GET /api/route", s.tryRoute)
}

func (s *Server) listEnvironments(w http.ResponseWriter, r *http.Request) {
	envs, rules, err := s.Store.Routing(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"environments": envs, "rules": rules})
}

// validAgent reports whether spec is empty or names an installed agent; it answers the request if not.
func (s *Server) validAgent(w http.ResponseWriter, spec string) bool {
	if spec == "" {
		return true
	}
	if err := s.Agents.Validate(spec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	return true
}

func (s *Server) saveEnvironment(w http.ResponseWriter, r *http.Request) {
	var in store.Environment
	if !readJSON(w, r, &in) || !s.validAgent(w, in.Agent) {
		return
	}
	in.ID = r.PathValue("id") // empty on POST: create
	env, err := s.Store.SaveEnvironment(r.Context(), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"environment": env})
}

// EnvTester is the part of the engine that tries out an environment.
type EnvTester interface {
	TestEnvironment(ctx context.Context, env store.Environment, agents []llm.Status) []store.EnvCheck
}

// testEnvironment tries out the environment in the request, saved or not, and says check by check whether
// coding steps can run there. It starts the agent once, so the answer can take a minute.
func (s *Server) testEnvironment(w http.ResponseWriter, r *http.Request) {
	var in store.Environment
	if !readJSON(w, r, &in) {
		return
	}
	if s.EnvTester == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "environments cannot be tested here"})
		return
	}
	checks := s.EnvTester.TestEnvironment(r.Context(), in, s.Agents.Status(r.Context()))
	ok := true
	for _, c := range checks {
		ok = ok && c.Status != "fail"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "checks": checks})
}

func (s *Server) deleteEnvironment(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteEnvironment(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) saveRule(w http.ResponseWriter, r *http.Request) {
	var in store.Rule
	if !readJSON(w, r, &in) || !s.validAgent(w, in.Agent) {
		return
	}
	in.ID = r.PathValue("id")
	rule, err := s.Store.SaveRule(r.Context(), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"rule": rule})
}

func (s *Server) deleteRule(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteRule(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) moveRule(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Up bool `json:"up"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.MoveRule(r.Context(), r.PathValue("id"), in.Up); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// setStepEnvironment is the human overriding where a step runs.
func (s *Server) setStepEnvironment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EnvID string `json:"environment_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.SetStepEnvironment(r.Context(), r.PathValue("id"), in.EnvID); err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// decideStep is the human allowing or refusing a step that waits to run in its environment.
func (s *Server) decideStep(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Allow bool `json:"allow"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.DecideStep(r.Context(), r.PathValue("id"), in.Allow); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Branches is the part of the engine that settles what a task left on its work branch.
type Branches interface {
	Land(ctx context.Context, taskID string) error
	Discard(ctx context.Context, taskID string) error
	Revert(ctx context.Context, taskID string) error
	// Resolve has an agent settle the conflict that keeps the work from being taken in, then takes it in.
	Resolve(ctx context.Context, taskID string) error
}

// settleBranch is the human deciding about work that was not taken in by itself: merge it, or delete it.
func (s *Server) settleBranch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Action string `json:"action"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if s.Branches == nil || (in.Action != "merge" && in.Action != "discard" && in.Action != "revert" && in.Action != "resolve") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be merge, discard, revert or resolve"})
		return
	}
	do := s.Branches.Land
	if in.Action == "revert" {
		do = s.Branches.Revert
	}
	if in.Action == "resolve" {
		do = s.Branches.Resolve
	}
	if in.Action == "discard" {
		do = s.Branches.Discard
	}
	// The reason (a conflict, overlapping changes) is for the human to read; nothing was changed.
	if err := do(r.Context(), r.PathValue("id")); err != nil {
		s.Hub.Notify()
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// stepLog returns what happened while a step ran in its environment.
func (s *Server) stepLog(w http.ResponseWriter, r *http.Request) {
	lines, err := s.Store.ListStepLog(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	ops, err := s.Store.ListStepOps(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	qs, err := s.Store.ListStepQuestions(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": lines, "operations": ops, "questions": qs, "shots": s.shotNames(r.PathValue("id"))})
}

// tryRoute answers "where would a coding step with this repository and text go?", for checking rules
// while writing them. Nothing is stored.
func (s *Server) tryRoute(w http.ResponseWriter, r *http.Request) {
	envs, rules, err := s.Store.Routing(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	q := r.URL.Query()
	writeJSON(w, http.StatusOK, store.PickRoute(envs, rules, q.Get("text"), q.Get("repo")))
}

// stopStep is the human stopping a step that is running. discard says what becomes of the changes it made so
// far: thrown away, or kept on the work branch to be taken in or thrown away later.
func (s *Server) stopStep(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Discard bool `json:"discard"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	stopper, ok := s.Branches.(interface {
		StopStep(ctx context.Context, stepID string, discard bool) error
	})
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "steps cannot be stopped here"})
		return
	}
	if err := stopper.StopStep(r.Context(), r.PathValue("id"), in.Discard); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
