// Command kanbo runs Kanbo, the personal AI secretary: HTTP server, job worker and embedded UI in one process.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"kanbo/internal/engine"
	"kanbo/internal/llm"
	"kanbo/internal/notify"
	"kanbo/internal/server"
	"kanbo/internal/store"
	"kanbo/web"
)

func main() {
	port := flag.String("port", "8787", "port to listen on (loopback only)")
	dbPath := flag.String("db", filepath.Join("data", "kanbo.db"), "SQLite database file")
	triageAgent := flag.String("triage-agent", "claude:haiku", `default agent for triage, as "provider" or "provider:model"`)
	workAgent := flag.String("work-agent", "claude:sonnet", `default agent for research and drafting, as "provider" or "provider:model"`)
	flag.Parse()

	if err := run(*port, *dbPath, *triageAgent, *workAgent); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// newRegistry registers every supported agent CLI. A CLI that is not installed is still listed,
// so the settings screen can say so. Credentials stay with each CLI; Kanbo holds none.
func newRegistry() *llm.Registry {
	reg := &llm.Registry{}
	var claude, codex llm.Backend
	if c, err := llm.NewClaudeCLI(); err == nil {
		claude = c
		slog.Info("agent found", "agent", "claude", "bin", c.Bin)
	}
	if c, err := llm.NewCodexCLI(); err == nil {
		codex = c
		slog.Info("agent found", "agent", "codex", "bin", c.Bin)
	}
	reg.Add("claude", "Claude", "claude auth login", claude)
	reg.Add("codex", "Codex", "codex login", codex)
	return reg
}

func run(port, dbPath, triageAgent, workAgent string) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	reg := newRegistry()
	if reg.Installed() == 0 {
		return errors.New("no agent CLI found: install the Claude CLI or the Codex CLI and make sure it is on PATH")
	}
	for _, spec := range []string{triageAgent, workAgent} {
		if err := reg.Validate(spec); err != nil {
			slog.Warn("default agent is not usable; choose another one in the settings", "agent", spec, "err", err)
		}
	}
	// The first time, register this machine as the default place for coding steps, so there is always
	// somewhere to route them until the user sets up more. Removing it later is respected.
	envAgent := "codex"
	if reg.Validate("claude") == nil {
		envAgent = "claude:sonnet"
	}
	if created, err := st.EnsureDefaultEnvironment(context.Background(), "このPC（ローカル）", envAgent); err != nil {
		return err
	} else if created {
		slog.Info("registered this machine as the default execution environment", "agent", envAgent)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	hub := server.NewHub()
	eng := engine.New(st, reg, triageAgent, workAgent)
	eng.OnChange = hub.Notify
	// Coding steps run in git worktrees kept next to the database.
	dataDir, err := filepath.Abs(filepath.Dir(dbPath))
	if err != nil {
		return err
	}
	eng.Coder, eng.WorkRoot = reg, filepath.Join(dataDir, "worktrees")
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		eng.Run(ctx)
	}()

	// Reminders for questions and dates go to the desktop, so they arrive with the browser closed.
	var notifier notify.Notifier
	reminderDone := make(chan struct{})
	if toast, err := notify.NewWindowsToast(); err != nil {
		slog.Warn("desktop notifications are off", "err", err)
		close(reminderDone)
	} else {
		notifier = toast
		rem := &notify.Reminder{Store: st, Notifier: toast, BaseURL: "http://127.0.0.1:" + port, Now: time.Now}
		// A change may be a new question: look at once instead of waiting for the next minute.
		eng.OnChange = func() { hub.Notify(); rem.Wake() }
		go func() {
			defer close(reminderDone)
			rem.Run(ctx)
		}()
	}

	// Loopback only: there is no authentication yet, so the server must not be reachable from the network.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return err
	}
	var categories []server.Category
	for _, c := range engine.Categories {
		categories = append(categories, server.Category{Key: c.Key, Label: c.Label})
	}
	srv := &http.Server{
		Handler: (&server.Server{Store: st, Hub: hub, Wake: eng.Wake, UI: web.FS(), Port: port, Branches: eng,
			Agents: reg, DefaultTriage: triageAgent, DefaultWork: workAgent, Categories: categories, Notifier: notifier}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("kanbo started", "url", "http://127.0.0.1:"+port, "db", dbPath)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		slog.Warn("shutdown", "err", err)
	}
	srv.Close() // SSE connections never go idle; close them
	<-workerDone
	<-reminderDone
	return nil
}
