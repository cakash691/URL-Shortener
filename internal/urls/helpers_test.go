package urls_test

// Shared setup for the integration tests, which run against a real Postgres
// and Redis. They use their own database (shortener_test, created if missing)
// and Redis database 15, and skip themselves when either isn't running, or
// when run with `go test -short`.

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/cakash691/url-shortener/internal/db"
	"github.com/cakash691/url-shortener/internal/urls"
	"github.com/cakash691/url-shortener/migrations"
)

const (
	defaultTestDatabaseURL = "postgres://shortener:shortener@localhost:5432/shortener_test?sslmode=disable"
	defaultTestRedisURL    = "redis://localhost:6379/15"
)

var quietLog = slog.New(slog.DiscardHandler)

// newTestServer returns a server over a freshly emptied urls table, so every
// test starts from id 1. cache and limit may be nil, for no cache and no
// rate limiting.
func newTestServer(t *testing.T, cache urls.Cache, limit func(http.Handler) http.Handler) (*httptest.Server, *pgxpool.Pool) {
	t.Helper()
	pool := newTestPool(t)
	svc := urls.NewService(urls.NewPostgresRepository(pool), cache, "short.test", quietLog)
	mux := http.NewServeMux()
	urls.NewHandler(svc, "http://short.test", quietLog).Register(mux, limit)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, pool
}

// newTestPool connects to the test database, applies migrations and empties
// the urls table.
func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test; skipped with -short")
	}
	dsn := envOr("TEST_DATABASE_URL", defaultTestDatabaseURL)
	if err := ensureDatabase(t.Context(), dsn); err != nil {
		t.Skipf("Postgres not reachable, skipping integration test (start it with `make up`): %v", err)
	}

	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	if err := db.Migrate(t.Context(), pool, migrations.FS, quietLog); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "TRUNCATE urls RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}
	return pool
}

// newTestRedis connects to the test Redis database with the same settings as
// the server (timeouts, circuit breaker), and deletes cached links left from
// earlier tests: ids restart at 1 in every test, so old entries would be wrong.
func newTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test; skipped with -short")
	}
	rdb, err := db.NewRedis(t.Context(), envOr("TEST_REDIS_URL", defaultTestRedisURL), quietLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.Ping(t.Context()).Err(); err != nil {
		t.Skipf("Redis not reachable, skipping integration test (start it with `make up`): %v", err)
	}

	keys, err := rdb.Keys(t.Context(), "url:v1:*").Result() // fine on a test database; use SCAN on a big one
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) > 0 {
		if err := rdb.Del(t.Context(), keys...).Err(); err != nil {
			t.Fatal(err)
		}
	}
	return rdb
}

// ensureDatabase creates the test database if it doesn't exist yet.
func ensureDatabase(ctx context.Context, dsn string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	name := cfg.Database
	cfg.Database = "postgres" // the maintenance database every server has
	cfg.ConnectTimeout = 2 * time.Second
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	}
	return err
}

// uniqueName returns a name no other test run uses, for things that outlive
// a test, like rate-limit buckets in Redis.
func uniqueName(t *testing.T) string {
	return strings.ReplaceAll(t.Name(), "/", "-") + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
