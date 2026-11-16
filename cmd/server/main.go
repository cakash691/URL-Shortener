// Command server runs the URL shortener's HTTP API.
//
// Startup: load config → connect to Postgres → apply migrations → serve.
// Ctrl+C or SIGTERM starts a graceful shutdown that lets in-flight requests
// finish; a second Ctrl+C quits immediately.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cakash691/url-shortener/internal/config"
	"github.com/cakash691/url-shortener/internal/db"
	"github.com/cakash691/url-shortener/internal/httpx"
	"github.com/cakash691/url-shortener/internal/urls"
	"github.com/cakash691/url-shortener/migrations"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool, migrations.FS, log); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	svc := urls.NewService(urls.NewPostgresRepository(pool), cfg.BaseHost)
	mux := http.NewServeMux()
	urls.NewHandler(svc, cfg.BaseURL, log).Register(mux)
	mux.HandleFunc("GET /healthz", health(pool))
	mux.HandleFunc("GET /{$}", index) // exactly "/"

	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: httpx.Logger(log, httpx.Recover(log, mux)),
		// Timeouts stop slow or idle clients from holding connections forever.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr, "base_url", cfg.BaseURL)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr: // could not start, e.g. the port is taken
		return err
	case <-ctx.Done():
	}
	stop() // restore default signal handling: a second Ctrl+C now kills the process

	log.Info("shutting down; waiting for in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("stopped")
	return nil
}

// health reports whether the server can reach Postgres.
func health(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "database": "down"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "database": "up"})
	}
}

// index lists the endpoints, so opening the base URL in a browser explains itself.
func index(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"service": "url-shortener",
		"endpoints": []string{
			"POST /api/v1/urls  {\"long_url\": \"https://...\"}",
			"GET  /api/v1/urls/{key}",
			"GET  /{key}",
			"GET  /healthz",
		},
	})
}
