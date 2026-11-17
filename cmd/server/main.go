// Command server runs the URL shortener's HTTP API.
//
// Startup: load config → connect to Postgres → apply migrations → connect to
// Redis (optional) → serve.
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
	"github.com/redis/go-redis/v9"

	"github.com/cakash691/url-shortener/internal/config"
	"github.com/cakash691/url-shortener/internal/db"
	"github.com/cakash691/url-shortener/internal/httpx"
	"github.com/cakash691/url-shortener/internal/ratelimit"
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

	// Redis backs both the cache and the rate limiter, and is optional: if it
	// goes down, the server keeps working without them.
	var rdb *redis.Client
	if cfg.CacheEnabled || cfg.RateLimitEnabled {
		rdb, err = db.NewRedis(ctx, cfg.RedisURL, log)
		if err != nil {
			return err
		}
		defer rdb.Close()
	}

	var cache urls.Cache // stays nil, meaning no caching, unless enabled
	if cfg.CacheEnabled {
		cache = urls.NewRedisCache(rdb, cfg.CacheTTL)
	}
	var limit func(http.Handler) http.Handler // stays nil, meaning no rate limit, unless enabled
	if cfg.RateLimitEnabled {
		limiter := ratelimit.NewRedisLimiter(rdb, "shorten", cfg.RateLimitBurst, cfg.RateLimitPerMinute)
		limit = ratelimit.Middleware(limiter, log)
	}

	svc := urls.NewService(urls.NewPostgresRepository(pool), cache, cfg.BaseHost, log)
	mux := http.NewServeMux()
	urls.NewHandler(svc, cfg.BaseURL, log).Register(mux, limit)
	mux.HandleFunc("GET /healthz", health(pool, rdb))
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
		rateLimit := "off"
		if cfg.RateLimitEnabled {
			rateLimit = fmt.Sprintf("burst %d, then %g/min per client", cfg.RateLimitBurst, cfg.RateLimitPerMinute)
		}
		log.Info("listening", "addr", srv.Addr, "base_url", cfg.BaseURL,
			"cache", cfg.CacheEnabled, "rate_limit", rateLimit)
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

// health reports whether the server's data stores are reachable. Without
// Postgres it can't serve anything (503). Without Redis it still serves
// every request, only slower and unprotected, so that's "degraded", not down:
// a load balancer should keep sending it traffic.
func health(pool *pgxpool.Pool, rdb *redis.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		body := map[string]string{"status": "ok", "database": "up", "redis": "disabled"}
		code := http.StatusOK
		if rdb != nil {
			body["redis"] = "up"
			if err := rdb.Ping(ctx).Err(); err != nil {
				body["redis"] = "down"
				body["status"] = "degraded"
			}
		}
		if err := pool.Ping(ctx); err != nil {
			body["database"] = "down"
			body["status"] = "unavailable"
			code = http.StatusServiceUnavailable
		}
		httpx.WriteJSON(w, code, body)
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
