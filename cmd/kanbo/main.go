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
	"kanbo/internal/server"
	"kanbo/internal/store"
	"kanbo/web"
)

func main() {
	port := flag.String("port", "8787", "port to listen on (loopback only)")
	dbPath := flag.String("db", filepath.Join("data", "kanbo.db"), "SQLite database file")
	triageModel := flag.String("triage-model", "haiku", "model for triage")
	workModel := flag.String("work-model", "sonnet", "model for research and drafting")
	flag.Parse()

	if err := run(*port, *dbPath, *triageModel, *workModel); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(port, dbPath, triageModel, workModel string) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	provider, err := llm.NewClaudeCLI()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	hub := server.NewHub()
	eng := engine.New(st, provider, triageModel, workModel)
	eng.OnChange = hub.Notify
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		eng.Run(ctx)
	}()

	// Loopback only: there is no authentication yet, so the server must not be reachable from the network.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           (&server.Server{Store: st, Hub: hub, Wake: eng.Wake, UI: web.FS(), Port: port}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	slog.Info("kanbo started", "url", "http://127.0.0.1:"+port, "db", dbPath, "provider", provider.Bin)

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
	return nil
}
