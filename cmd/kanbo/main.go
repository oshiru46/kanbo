// Command kanbo runs Kanbo, the personal AI secretary: HTTP server, job worker and embedded UI in one process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"time"

	"kanbo/internal/browse"
	"kanbo/internal/engine"
	"kanbo/internal/llm"
	"kanbo/internal/notify"
	"kanbo/internal/server"
	"kanbo/internal/store"
	"kanbo/internal/vault"
	"kanbo/web"
)

func main() {
	// `kanbo browse` drives a headless browser for the coding agent; it is not the server.
	if len(os.Args) > 1 && os.Args[1] == "browse" {
		os.Exit(browse.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// `kanbo artifact` hands a page to the Kanbo that is running; it is a client, not the server.
	if len(os.Args) > 1 && os.Args[1] == "artifact" {
		os.Exit(artifactMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// git starts this program to have a commit of Kanbo's signed by the Kanbo that is running.
	if args, ok := signArgs(os.Args[1:]); ok {
		os.Exit(signMain(args, os.Stdin, os.Stdout, os.Stderr))
	}

	port := flag.String("port", "8787", "port to listen on (loopback only)")
	dbPath := flag.String("db", filepath.Join("data", "kanbo.db"), "SQLite database file")
	triageAgent := flag.String("triage-agent", "claude:haiku", `default agent for triage, as "provider" or "provider:model"`)
	workAgent := flag.String("work-agent", "claude", `default agent for research and drafting, as "provider" or "provider:model" (no model: the CLI's own default)`)
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildVersion())
		return
	}

	notice := ""
	for {
		restart, err := run(*port, *dbPath, *triageAgent, *workAgent, notice)
		if err != nil {
			slog.Error("fatal", "err", err)
			os.Exit(1)
		}
		if !restart || handOver(*port) {
			return
		}
		// The new build did not come up. This process still holds the code that worked: serve again.
		slog.Error("the new build did not start; going on with the running one")
		notice = "新しいビルドが起動しなかったため、これまでのビルドで動き続けています。"
	}
}

// handOver starts Kanbo again from its executable, which by now is a new build, and reports whether that
// one is serving. It is called with this process no longer listening; on failure nothing of the new one is
// left running.
func handOver(port string) bool {
	exe, err := os.Executable()
	if err != nil {
		slog.Error("restart", "err", err)
		return false
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		slog.Error("restart", "err", err)
		return false
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	client := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-exited:
			slog.Error("restart: the new build exited", "err", err)
			return false
		case <-time.After(300 * time.Millisecond):
		}
		if resp, err := client.Get("http://127.0.0.1:" + port + "/api/state"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				slog.Info("handed over to the new build", "pid", cmd.Process.Pid)
				return true
			}
		}
	}
	slog.Error("restart: the new build did not answer in time")
	cmd.Process.Kill()
	<-exited
	return false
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

// run serves until Kanbo is stopped (restart false) or asked to start again from its executable (restart
// true, with everything shut down and the port free). notice, when set, is shown to the user once.
func run(port, dbPath, triageAgent, workAgent, notice string) (restart bool, err error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return false, err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return false, err
	}
	defer st.Close()

	reg := newRegistry()
	if reg.Installed() == 0 {
		return false, errors.New("no agent CLI found: install the Claude CLI or the Codex CLI and make sure it is on PATH")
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
		envAgent = "claude" // no model named: the CLI's own default, which moves on to newer models by itself
	}
	if created, err := st.EnsureDefaultEnvironment(context.Background(), "このPC（ローカル）", envAgent); err != nil {
		return false, err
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
		return false, err
	}
	eng.Coder, eng.WorkRoot, eng.BaseURL = reg, filepath.Join(dataDir, "worktrees"), "http://127.0.0.1:"+port
	eng.ShotsDir = filepath.Join(dataDir, "shots")
	eng.Agents = reg.Status
	// The vault signs the commits Kanbo makes, with a key of Kanbo's own once the user has made and chosen
	// one. git reaches it through this same executable, started as `kanbo sign`.
	var keys *vault.Vault
	if exe, err := os.Executable(); err != nil {
		slog.Warn("the vault is off: this executable's path is unknown", "err", err)
	} else {
		keys = vault.New(st, exe, eng.BaseURL)
		eng.Signer = keys
	}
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
		// A step waiting for the human in herdr is worth a notification of its own.
		eng.Notify = func(title, body string) {
			if on, err := st.GetSetting(ctx, store.SettingNotifications); err != nil || on == "off" {
				return
			}
			if err := toast.Notify(ctx, title, body, "http://127.0.0.1:"+port); err != nil {
				slog.Warn("notify", "err", err)
			}
		}
		rem := &notify.Reminder{Store: st, Notifier: toast, BaseURL: "http://127.0.0.1:" + port, Now: time.Now}
		// A change may be a new question: look at once instead of waiting for the next minute.
		eng.OnChange = func() { hub.Notify(); rem.Wake() }
		if notice != "" {
			if err := toast.Notify(ctx, "Kanbo：再起動できませんでした", notice, "http://127.0.0.1:"+port); err != nil {
				slog.Warn("notify", "err", err)
			}
		}
		go func() {
			defer close(reminderDone)
			rem.Run(ctx)
		}()
	}

	// Loopback only: there is no authentication yet, so the server must not be reachable from the network.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return false, err
	}
	// A restart is asked for by the command that just built a new Kanbo; it is carried out below.
	restartAsked := make(chan struct{}, 1)
	askRestart := func() {
		select {
		case restartAsked <- struct{}{}:
		default:
		}
	}
	var categories []server.Category
	for _, c := range engine.Categories {
		categories = append(categories, server.Category{Key: c.Key, Label: c.Label})
	}
	srv := &http.Server{
		Handler: (&server.Server{Store: st, Hub: hub, Wake: eng.Wake, UI: web.FS(), Port: port, Version: buildVersion(), Branches: eng, EnvTester: eng, Chat: eng.ChatRepo, Worktrees: eng, GitConfigs: eng, Restart: askRestart,
			Agents: reg, DefaultTriage: triageAgent, DefaultWork: workAgent, Categories: categories, Notifier: notifier, ShotsDir: eng.ShotsDir, Vault: keys}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("kanbo started", "version", buildVersion(), "url", "http://127.0.0.1:"+port, "db", dbPath)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	for waiting := true; waiting; {
		select {
		case err := <-serveErr:
			return false, err
		case <-ctx.Done():
			waiting = false
		case <-restartAsked:
			// Work that is running is not cut off: the request usually comes from inside a step.
			slog.Info("restart requested; waiting until no job is running")
			// No new job is started meanwhile: with jobs coming one after the other there would be no moment
			// without one, and the new build would never be put into service. The swap gives up after 60
			// minutes; so does this, and Kanbo then goes on as it was, ready for the next request.
			eng.Drain(true)
			deadline := time.Now().Add(55 * time.Minute)
			idle := false
			for !idle && ctx.Err() == nil && time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
					n, err := st.RunningJobs(ctx)
					idle = err == nil && n == 0
				}
			}
			if !idle && ctx.Err() == nil {
				slog.Warn("restart given up: jobs kept running")
				eng.Drain(false)
				continue
			}
			restart = ctx.Err() == nil
			stop()
			waiting = false
		}
	}
	slog.Info("shutting down", "restart", restart)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		slog.Warn("shutdown", "err", err)
	}
	srv.Close() // SSE connections never go idle; close them
	<-workerDone
	<-reminderDone
	return restart, nil
}
