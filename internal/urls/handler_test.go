package urls_test

// Integration tests: the real HTTP handlers, service and SQL against a real
// Postgres. They use a separate database (shortener_test, created if missing)
// and are skipped when Postgres isn't running or with `go test -short`.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cakash691/url-shortener/internal/db"
	"github.com/cakash691/url-shortener/internal/urls"
	"github.com/cakash691/url-shortener/migrations"
)

const defaultTestDatabaseURL = "postgres://shortener:shortener@localhost:5432/shortener_test?sslmode=disable"

// newTestServer returns a server over a freshly emptied urls table, so
// every test starts from id 1.
func newTestServer(t *testing.T) (*httptest.Server, *pgxpool.Pool) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test; skipped with -short")
	}
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = defaultTestDatabaseURL
	}
	if err := ensureDatabase(t.Context(), dsn); err != nil {
		t.Skipf("Postgres not reachable, skipping integration test (start it with `make up`): %v", err)
	}

	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	quiet := slog.New(slog.DiscardHandler)
	if err := db.Migrate(t.Context(), pool, migrations.FS, quiet); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), "TRUNCATE urls RESTART IDENTITY"); err != nil {
		t.Fatal(err)
	}

	svc := urls.NewService(urls.NewPostgresRepository(pool), "short.test")
	mux := http.NewServeMux()
	urls.NewHandler(svc, "http://short.test", quiet).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, pool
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

// result decodes both success and error responses.
type result struct {
	Key       string    `json:"key"`
	ShortURL  string    `json:"short_url"`
	LongURL   string    `json:"long_url"`
	CreatedAt time.Time `json:"created_at"`
	Error     struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// shorten POSTs body and decodes the reply. It returns an error instead of
// failing the test so it can run in other goroutines.
func shorten(base, body string) (int, result, error) {
	resp, err := http.Post(base+"/api/v1/urls", "application/json", strings.NewReader(body))
	if err != nil {
		return 0, result{}, err
	}
	defer resp.Body.Close()
	var r result
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return resp.StatusCode, result{}, fmt.Errorf("decoding response: %w", err)
	}
	return resp.StatusCode, r, nil
}

func mustShorten(t *testing.T, base, body string) (int, result) {
	t.Helper()
	status, r, err := shorten(base, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, r
}

// noFollow is a client that returns redirects instead of following them.
var noFollow = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func TestShortenThenRedirect(t *testing.T) {
	srv, _ := newTestServer(t)
	long := "https://example.com/some/very/long/path?utm_source=newsletter&id=42"

	status, r := mustShorten(t, srv.URL, `{"long_url": "`+long+`"}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %+v)", status, r)
	}
	if r.Key != "1" || r.ShortURL != "http://short.test/1" || r.LongURL != long {
		t.Errorf("unexpected body: %+v", r)
	}
	if r.CreatedAt.IsZero() {
		t.Error("created_at is missing")
	}

	resp, err := noFollow.Get(srv.URL + "/" + r.Key)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("redirect status = %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != long {
		t.Errorf("Location = %q, want %q", got, long)
	}
}

func TestShortenSameURLTwice(t *testing.T) {
	srv, _ := newTestServer(t)
	body := `{"long_url": "https://example.com/same"}`

	status1, first := mustShorten(t, srv.URL, body)
	status2, second := mustShorten(t, srv.URL, body)
	if status1 != http.StatusCreated || status2 != http.StatusOK {
		t.Errorf("statuses = %d then %d, want 201 then 200", status1, status2)
	}
	if first.Key != second.Key {
		t.Errorf("keys differ: %q then %q", first.Key, second.Key)
	}
}

// TestConcurrentShortenSameURL fires many simultaneous requests for one new
// URL. The unique md5 index must leave exactly one row, and every request
// must get that row's key.
func TestConcurrentShortenSameURL(t *testing.T) {
	srv, pool := newTestServer(t)
	const n = 25
	body := `{"long_url": "https://example.com/everyone-at-once"}`

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses = map[int]int{}
		keys     = map[string]int{}
		start    = make(chan struct{})
	)
	for range n {
		wg.Go(func() {
			<-start // release all goroutines together
			status, r, err := shorten(srv.URL, body)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			statuses[status]++
			keys[r.Key]++
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()

	if len(keys) != 1 {
		t.Errorf("got %d different keys %v, want 1", len(keys), keys)
	}
	if statuses[http.StatusCreated] != 1 || statuses[http.StatusOK] != n-1 {
		t.Errorf("statuses = %v, want exactly one 201 and %d 200s", statuses, n-1)
	}
	var rows int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM urls").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("urls has %d rows, want 1", rows)
	}
}

func TestShortenRejectsBadRequests(t *testing.T) {
	srv, _ := newTestServer(t)
	tests := []struct {
		name, body string
		wantStatus int
		wantCode   string
	}{
		{"not JSON", `long_url=https://example.com`, 400, "invalid_json"},
		{"misspelled field", `{"longUrl": "https://example.com"}`, 400, "invalid_json"},
		{"two objects", `{"long_url": "https://a.com"} {"long_url": "https://b.com"}`, 400, "invalid_json"},
		{"missing URL", `{}`, 400, "invalid_url"},
		{"no scheme", `{"long_url": "example.com"}`, 400, "invalid_url"},
		{"own short link", `{"long_url": "http://short.test/1"}`, 400, "invalid_url"},
		{"oversized body", `{"long_url": "https://example.com/` + strings.Repeat("a", 9000) + `"}`, 413, "body_too_large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, r := mustShorten(t, srv.URL, tt.body)
			if status != tt.wantStatus || r.Error.Code != tt.wantCode {
				t.Errorf("got %d %q (%s), want %d %q", status, r.Error.Code, r.Error.Message, tt.wantStatus, tt.wantCode)
			}
			if r.Error.Message == "" {
				t.Error("error response has no message")
			}
		})
	}
}

func TestLookupAndNotFound(t *testing.T) {
	srv, _ := newTestServer(t)
	_, created := mustShorten(t, srv.URL, `{"long_url": "https://example.com/details"}`)

	resp, err := http.Get(srv.URL + "/api/v1/urls/" + created.Key)
	if err != nil {
		t.Fatal(err)
	}
	var r result
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || r.LongURL != "https://example.com/details" {
		t.Errorf("lookup = %d %+v", resp.StatusCode, r)
	}

	for _, path := range []string{"/zzzzzz", "/bad.key", "/api/v1/urls/zzzzzz"} {
		resp, err := noFollow.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
}
