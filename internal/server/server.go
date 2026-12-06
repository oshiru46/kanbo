// Package server exposes the HTTP API, the change stream (SSE) and the embedded UI.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"kanbo/internal/llm"
	"kanbo/internal/notify"
	"kanbo/internal/store"
	"kanbo/internal/vault"
)

// Hub fans out "something changed" pings to connected browsers. Clients refetch state on each ping.
type Hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[chan struct{}]struct{}{}} }

func (h *Hub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (h *Hub) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// Category is one kind of work: the key stored on tasks and steps, and its label for the UI.
type Category struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

type Server struct {
	Store *store.Store
	// Agents routes to the installed agent CLIs; DefaultTriage/DefaultWork apply until the user saves a setting.
	Agents        *llm.Registry
	DefaultTriage string
	DefaultWork   string
	Hub           *Hub
	Wake          func()
	UI            fs.FS
	// Notifier shows desktop notifications; nil where they are not available.
	Notifier notify.Notifier
	// Branches takes in or throws away the work a task left on its branch; nil where steps are not run.
	Branches Branches
	// EnvTester tries out an execution environment; nil where steps are not run.
	EnvTester EnvTester
	// Chat answers a message in a project's chat and keeps the conversation; nil where the secretary is not running.
	// repoID is the repository of the project the conversation is about ("" = the project as a whole).
	Chat func(ctx context.Context, projectID, repoID, text string) (store.ChatMessage, error)
	// Worktrees lists a repository's worktrees; nil where steps are not run.
	Worktrees Worktrees
	// GitConfigs says what git takes a repository's settings to be, with Kanbo's own on top; nil where steps
	// are not run.
	GitConfigs GitConfigs
	// Restart asks Kanbo to start again from its executable once no work is running; nil where it cannot.
	Restart func()
	// Categories are the kinds of work a step can have, for the graph's filter.
	Categories []Category
	// ShotsDir is where the pictures of pages that coding steps took are kept; empty where there are none.
	ShotsDir string
	// Port the server listens on; used to reject requests addressed to any other host.
	Port string
	// Version is what this build calls itself; shown in the UI so the user can tell which one is running.
	Version string
	// Vault keeps the credentials Kanbo uses (the key its commits are signed with); nil where there is none.
	Vault *vault.Vault
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", s.state)
	mux.HandleFunc("POST /api/events", s.addEvent)
	mux.HandleFunc("GET /api/images/{id}", s.image)
	mux.HandleFunc("POST /api/events/{id}/promote", s.promote)
	mux.HandleFunc("GET /api/tasks/{id}", s.task)
	mux.HandleFunc("POST /api/tasks/{id}/reply", s.reply)
	mux.HandleFunc("POST /api/tasks/{id}/approve", s.approve)
	mux.HandleFunc("POST /api/tasks/{id}/complete", s.complete)
	mux.HandleFunc("PUT /api/tasks/{id}/due", s.setDue)
	mux.HandleFunc("POST /api/tasks/{id}/split", s.split)
	mux.HandleFunc("POST /api/tasks/{id}/merge", s.merge)
	mux.HandleFunc("GET /api/search", s.search)
	mux.HandleFunc("GET /api/graph", s.graph)
	s.environmentRoutes(mux)
	s.memoryRoutes(mux)
	s.projectRoutes(mux)
	s.artifactRoutes(mux)
	s.vaultRoutes(mux)
	s.repoRoutes(mux)
	s.devRoutes(mux)
	mux.HandleFunc("POST /api/restart", s.restart)
	mux.HandleFunc("GET /api/agents", s.agents)
	mux.HandleFunc("PUT /api/settings", s.saveSettings)
	mux.HandleFunc("POST /api/notifications/test", s.testNotification)
	mux.HandleFunc("GET /api/stream", s.stream)
	mux.Handle("GET /", noCache(http.FileServerFS(s.UI)))
	return s.guard(mux)
}

// noCache makes the browser ask again for the page each time it is opened, so that after a redeploy a reload
// gets the new screen, not one it kept. (The embedded files carry no date for the browser to check against.)
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// guard is the stage-1 stand-in for authentication. The server binds to loopback only; this additionally
// blocks other websites from driving it through the browser (DNS rebinding and cross-site POSTs).
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil || port != s.Port || (host != "127.0.0.1" && host != "localhost") {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
			limit := int64(1 << 20)
			if r.URL.Path == "/api/events" {
				// Room for the pictures, which arrive base64-encoded.
				limit += store.MaxImages * store.MaxImageBytes * 4 / 3
			}
			if r.URL.Path == "/api/artifacts" {
				limit = maxArtifactBody
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrBadState):
		status = http.StatusConflict
	case errors.Is(err, store.ErrBadInput), errors.Is(err, store.ErrBadImage):
		status = http.StatusBadRequest
	}
	if status == http.StatusInternalServerError {
		slog.Error("request failed", "err", err)
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable or too large body"})
		return false
	}
	// encoding/json silently replaces invalid bytes, which would store garbled text (e.g. Shift_JIS input).
	if !utf8.Valid(body) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be UTF-8"})
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return false
	}
	return true
}

// restart is how a new build is put into service: the command run after merging Kanbo's own repository
// calls it. The answer comes at once; the restart waits until no job is running.
func (s *Server) restart(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !readJSON(w, r, &in) {
		return
	}
	if s.Restart == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "restart is not available"})
		return
	}
	s.Restart()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) changed() {
	s.Hub.Notify()
	s.Wake()
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	events, err := s.Store.ListEvents(r.Context(), 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	tasks, err := s.Store.ListTasks(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	activity, err := s.Store.ListActivity(r.Context(), 30)
	if err != nil {
		writeErr(w, err)
		return
	}
	waiting, err := s.Store.ListWaitingSteps(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	branches, err := s.Store.ListOpenBranches(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "tasks": tasks, "activity": activity, "waiting_steps": waiting, "open_branches": branches})
}

func (s *Server) addEvent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"id"`
		Channel string `json:"channel"`
		From    string `json:"from"`
		Text    string `json:"text"`
		Agent   string `json:"agent"`
		// Images are the pictures to attach, base64 (a data: URL is accepted too).
		Images []string `json:"images"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Text = strings.TrimSpace(in.Text)
	if in.Text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text is required"})
		return
	}
	if in.Channel == "" {
		in.Channel = "手動"
	}
	if in.From == "" {
		in.From = "自分"
	}
	if in.Agent != "" {
		if err := s.Agents.Validate(in.Agent); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	pics, ok := decodePics(w, in.Images)
	if !ok {
		return
	}
	ev, dup, err := s.Store.AddEvent(r.Context(), in.ID, in.Channel, in.From, in.Text, in.Agent)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !dup && len(pics) > 0 {
		if err := s.Store.AddEventImages(r.Context(), ev.ID, pics); err != nil {
			writeErr(w, err)
			return
		}
		ev, _ = s.Store.GetEvent(r.Context(), ev.ID)
	}
	s.changed()
	status := http.StatusCreated
	if dup {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"event": ev, "duplicate": dup})
}

func (s *Server) promote(w http.ResponseWriter, r *http.Request) {
	t, err := s.Store.PromoteEvent(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusCreated, map[string]any{"task": t})
}

func (s *Server) task(w http.ResponseWriter, r *http.Request) {
	d, err := s.Store.GetTaskDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) reply(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Text string `json:"text"`
		// Agent, when present, changes who handles the task from now on ("" = back to the default).
		Agent *string `json:"agent"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Agent != nil && *in.Agent != "" {
		if err := s.Agents.Validate(*in.Agent); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if err := s.Store.ReplyToTask(r.Context(), r.PathValue("id"), strings.TrimSpace(in.Text), in.Agent); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Draft string `json:"draft"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.ApproveTask(r.Context(), r.PathValue("id"), in.Draft); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// complete finishes a to-do the human has done.
func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.CompleteTask(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// setDue sets, confirms or clears (empty) the task's date on the human's behalf.
func (s *Server) setDue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Due string `json:"due"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.SetDue(r.Context(), r.PathValue("id"), strings.TrimSpace(in.Due)); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// split undoes a merge: one source message of the task becomes a task of its own.
func (s *Server) split(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EventID string `json:"event_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	t, err := s.Store.SplitSource(r.Context(), r.PathValue("id"), in.EventID)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusCreated, map[string]any{"task": t})
}

// merge moves everything from the task in the path into another unfinished task.
func (s *Server) merge(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Into string `json:"into"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := s.Store.MergeTasks(r.Context(), r.PathValue("id"), in.Into); err != nil {
		writeErr(w, err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, map[string]string{"task_id": in.Into})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	hits, err := s.Store.Search(r.Context(), r.URL.Query().Get("q"), 30)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
}

// graph returns the tasks that have AI steps, each with the steps of its current round.
// Finished tasks are included only with ?all=1. With ?project=<id>, only that project's tasks are returned:
// the newest 100 of them, not those among the newest 100 of all.
func (s *Server) graph(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.Store.ListGraph(r.Context(), r.URL.Query().Get("all") == "1", r.URL.Query().Get("project"), 100)
	if err != nil {
		writeErr(w, err)
		return
	}
	categories := s.Categories
	if categories == nil {
		categories = []Category{}
	}
	envs, _, err := s.Store.Routing(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "categories": categories, "environments": envs})
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch, cancel := s.Hub.subscribe()
	defer cancel()
	fmt.Fprint(w, "event: changed\ndata: {}\n\n")
	fl.Flush()
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			fmt.Fprint(w, "event: changed\ndata: {}\n\n")
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
		}
		fl.Flush()
	}
}

// testNotification shows a notification right away, so the user can see that they arrive.
func (s *Server) testNotification(w http.ResponseWriter, r *http.Request) {
	if s.Notifier == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "この環境ではデスクトップ通知を使えません"})
		return
	}
	if err := s.Notifier.Notify(r.Context(), "Kanbo：テスト通知", "この通知が見えていれば、期限と質問のリマインドが届きます。", "http://"+r.Host+"/"); err != nil {
		slog.Warn("test notification", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "通知を出せませんでした：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Choice is one selectable agent spec offered by the UI. Other "provider:model" specs are accepted by the API too.
type Choice struct {
	Spec  string `json:"spec"`
	Label string `json:"label"`
}

var choices = []Choice{
	{"claude", "Claude（既定モデル）"},
	{"claude:haiku", "Claude Haiku"},
	{"claude:sonnet", "Claude Sonnet"},
	{"claude:opus", "Claude Opus"},
	{"codex", "Codex（既定モデル）"},
}

func (s *Server) effectiveSettings(r *http.Request) (map[string]string, error) {
	out := map[string]string{store.SettingTriageAgent: s.DefaultTriage, store.SettingWorkAgent: s.DefaultWork, store.SettingNotifications: "on"}
	for key := range out {
		v, err := s.Store.GetSetting(r.Context(), key)
		if err != nil {
			return nil, err
		}
		if v != "" {
			out[key] = v
		}
	}
	return out, nil
}

// agents reports which agent CLIs are installed and logged in, plus the current default agents.
// It runs each CLI's status command, so the UI calls it on load and on demand, not on every refresh.
func (s *Server) agents(w http.ResponseWriter, r *http.Request) {
	settings, err := s.effectiveSettings(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": s.Agents.Status(r.Context()), "choices": choices, "settings": settings,
		"can_notify": s.Notifier != nil, "version": s.Version})
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	var in map[string]string
	if !readJSON(w, r, &in) {
		return
	}
	for key, value := range in {
		switch key {
		case store.SettingTriageAgent, store.SettingWorkAgent:
			if err := s.Agents.Validate(value); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		case store.SettingNotifications:
			if value != "on" && value != "off" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "notifications must be on or off"})
				return
			}
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown setting " + key})
			return
		}
	}
	for key, spec := range in {
		if err := s.Store.SetSetting(r.Context(), key, strings.TrimSpace(spec)); err != nil {
			writeErr(w, err)
			return
		}
	}
	settings, err := s.effectiveSettings(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.Hub.Notify()
	writeJSON(w, http.StatusOK, map[string]any{"settings": settings})
}

// image serves a picture attached to a message.
func (s *Server) image(w http.ResponseWriter, r *http.Request) {
	img, err := s.Store.GetImage(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", img.Mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(img.Data)
}

// decodePics reads attached pictures (base64 or data: URLs) and checks them; it answers the request itself
// when they are not acceptable.
func decodePics(w http.ResponseWriter, images []string) ([][]byte, bool) {
	var pics [][]byte
	for _, enc := range images {
		if i := strings.Index(enc, ","); strings.HasPrefix(enc, "data:") && i >= 0 {
			enc = enc[i+1:]
		}
		b, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "画像を読み取れません"})
			return nil, false
		}
		if _, err := store.CheckImage(b); err != nil {
			writeErr(w, err)
			return nil, false
		}
		pics = append(pics, b)
	}
	if len(pics) > store.MaxImages {
		writeErr(w, fmt.Errorf("%w: 画像は%d枚までです", store.ErrBadImage, store.MaxImages))
		return nil, false
	}
	return pics, true
}
