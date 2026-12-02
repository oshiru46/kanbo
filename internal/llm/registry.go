package llm

import (
	"context"
	"fmt"
	"strings"
)

// Backend is a Provider that can also report whether its CLI is logged in.
// Kanbo never stores credentials: every backend relies on the login its own CLI keeps for the current OS user.
type Backend interface {
	Provider
	// Status reports the CLI's own login state. detail is a short human-readable note without personal data.
	Status(ctx context.Context) (loggedIn bool, detail string)
}

// Status describes one agent for the settings screen.
type Status struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	Installed    bool   `json:"installed"`
	LoggedIn     bool   `json:"logged_in"`
	Detail       string `json:"detail"`
	LoginCommand string `json:"login_command"`
}

type entry struct {
	id, label, loginCommand string
	backend                 Backend // nil when the CLI is not installed
}

// Registry routes requests to a backend by agent spec: "provider" or "provider:model".
// It implements Provider; Request.Model carries the spec.
type Registry struct {
	entries []entry
}

// Add registers an agent. Pass a nil backend for a CLI that is not installed so it still shows up in Status.
func (r *Registry) Add(id, label, loginCommand string, b Backend) {
	r.entries = append(r.entries, entry{id, label, loginCommand, b})
}

// ParseSpec splits "provider:model" into its parts. The model may be empty (the CLI's own default).
func ParseSpec(spec string) (id, model string) {
	id, model, _ = strings.Cut(strings.TrimSpace(spec), ":")
	return id, model
}

func (r *Registry) find(id string) (entry, bool) {
	for _, e := range r.entries {
		if e.id == id {
			return e, true
		}
	}
	return entry{}, false
}

// Validate reports whether the spec names an installed agent.
func (r *Registry) Validate(spec string) error {
	id, _ := ParseSpec(spec)
	e, ok := r.find(id)
	if !ok {
		return fmt.Errorf("unknown agent %q", id)
	}
	if e.backend == nil {
		return fmt.Errorf("agent %q is not installed", id)
	}
	return nil
}

// Installed returns how many registered agents have a CLI available.
func (r *Registry) Installed() int {
	n := 0
	for _, e := range r.entries {
		if e.backend != nil {
			n++
		}
	}
	return n
}

func (r *Registry) Structured(ctx context.Context, req Request) (Response, error) {
	if err := r.Validate(req.Model); err != nil {
		return Response{}, err
	}
	id, model := ParseSpec(req.Model)
	e, _ := r.find(id)
	req.Model = model
	return e.backend.Structured(ctx, req)
}

// CanSearch reports whether the agent named by spec can search the web. Codex cannot: its CLI offers no
// switch for it in non-interactive mode.
func (r *Registry) CanSearch(spec string) bool {
	id, model := ParseSpec(spec)
	e, ok := r.find(id)
	if !ok || e.backend == nil {
		return false
	}
	s, ok := e.backend.(Searcher)
	return ok && s.CanSearch(model)
}

// Code routes a request to change files to the backend named by the spec in req.Model.
func (r *Registry) Code(ctx context.Context, req CodeRequest) (Response, error) {
	if !r.CanCode(req.Model) {
		return Response{}, fmt.Errorf("agent %q cannot change files", req.Model)
	}
	id, model := ParseSpec(req.Model)
	e, _ := r.find(id)
	req.Model = model
	return e.backend.(Coder).Code(ctx, req)
}

// CanCode reports whether the agent named by spec can change files in a folder. Only Claude can so far.
func (r *Registry) CanCode(spec string) bool {
	id, model := ParseSpec(spec)
	e, ok := r.find(id)
	if !ok || e.backend == nil {
		return false
	}
	c, ok := e.backend.(Coder)
	return ok && c.CanCode(model)
}

// Status asks every installed CLI for its login state. It spawns processes, so call it on demand only.
func (r *Registry) Status(ctx context.Context) []Status {
	out := make([]Status, 0, len(r.entries))
	for _, e := range r.entries {
		s := Status{ID: e.id, Label: e.label, LoginCommand: e.loginCommand, Installed: e.backend != nil}
		if e.backend != nil {
			s.LoggedIn, s.Detail = e.backend.Status(ctx)
		}
		out = append(out, s)
	}
	return out
}
