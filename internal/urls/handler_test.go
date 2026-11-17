package urls_test

// Integration tests: the real HTTP handlers, service, SQL and Redis code
// against a real Postgres and Redis. Setup lives in helpers_test.go.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cakash691/url-shortener/internal/db"
	"github.com/cakash691/url-shortener/internal/ratelimit"
	"github.com/cakash691/url-shortener/internal/urls"
)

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
func shorten(base, body string) (*http.Response, result, error) {
	resp, err := http.Post(base+"/api/v1/urls", "application/json", strings.NewReader(body))
	if err != nil {
		return nil, result{}, err
	}
	defer resp.Body.Close()
	var r result
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return resp, result{}, fmt.Errorf("decoding response: %w", err)
	}
	return resp, r, nil
}

func mustShorten(t *testing.T, base, body string) (int, result) {
	t.Helper()
	resp, r, err := shorten(base, body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, r
}

// noFollow is a client that returns redirects instead of following them.
var noFollow = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// get fetches path without following redirects.
func get(t *testing.T, base, path string) *http.Response {
	t.Helper()
	resp, err := noFollow.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestShortenThenRedirect(t *testing.T) {
	srv, _ := newTestServer(t, nil, nil)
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

	resp := get(t, srv.URL, "/"+r.Key)
	if resp.StatusCode != http.StatusFound {
		t.Errorf("redirect status = %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != long {
		t.Errorf("Location = %q, want %q", got, long)
	}
	if got := resp.Header.Get("X-Cache"); got != "BYPASS" {
		t.Errorf("X-Cache = %q without a cache, want BYPASS", got)
	}
}

func TestShortenSameURLTwice(t *testing.T) {
	srv, _ := newTestServer(t, nil, nil)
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
	srv, pool := newTestServer(t, nil, nil)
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
			resp, r, err := shorten(srv.URL, body)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			statuses[resp.StatusCode]++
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
	srv, _ := newTestServer(t, nil, nil)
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
	srv, _ := newTestServer(t, nil, nil)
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
		if resp := get(t, srv.URL, path); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
		}
	}
}

// ---- Caching ----

func TestRedirectCaching(t *testing.T) {
	rdb := newTestRedis(t)
	srv, _ := newTestServer(t, urls.NewRedisCache(rdb, time.Hour), nil)
	_, created := mustShorten(t, srv.URL, `{"long_url": "https://example.com/popular"}`)

	steps := []struct {
		path       string
		wantStatus int
		wantCache  string
	}{
		{"/" + created.Key, 302, "MISS"},            // first click: read from Postgres, then cached
		{"/" + created.Key, 302, "HIT"},             // repeat click: served by Redis
		{"/api/v1/urls/" + created.Key, 200, "HIT"}, // the JSON lookup shares the cache
		{"/zzzz", 404, "MISS"},                      // unknown key: Postgres says no, which is cached too
		{"/zzzz", 404, "HIT"},                       // ...so repeats don't reach Postgres
	}
	for _, s := range steps {
		resp := get(t, srv.URL, s.path)
		if resp.StatusCode != s.wantStatus || resp.Header.Get("X-Cache") != s.wantCache {
			t.Errorf("GET %s = %d X-Cache %q, want %d %q",
				s.path, resp.StatusCode, resp.Header.Get("X-Cache"), s.wantStatus, s.wantCache)
		}
	}
}

// TestCreatingAKeyClearsCachedNotFound requests a key before it exists,
// which caches "not found", then creates it. The link must work at once.
func TestCreatingAKeyClearsCachedNotFound(t *testing.T) {
	rdb := newTestRedis(t)
	srv, _ := newTestServer(t, urls.NewRedisCache(rdb, time.Hour), nil)

	get(t, srv.URL, "/2") // caches "not found" for key 2
	if resp := get(t, srv.URL, "/2"); resp.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("not-found for /2 wasn't cached (X-Cache %q)", resp.Header.Get("X-Cache"))
	}

	mustShorten(t, srv.URL, `{"long_url": "https://example.com/one"}`)
	_, second := mustShorten(t, srv.URL, `{"long_url": "https://example.com/two"}`)
	if second.Key != "2" {
		t.Fatalf("second link got key %q, want 2", second.Key)
	}
	resp := get(t, srv.URL, "/2")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://example.com/two" {
		t.Errorf("GET /2 after creating it = %d → %q, want 302 to the new link",
			resp.StatusCode, resp.Header.Get("Location"))
	}
}

// ---- Rate limiting ----

func TestShortenIsRateLimited(t *testing.T) {
	rdb := newTestRedis(t)
	limiter := ratelimit.NewRedisLimiter(rdb, uniqueName(t), 3, 1) // burst 3, then 1 per minute
	srv, _ := newTestServer(t, nil, ratelimit.Middleware(limiter, quietLog))

	wantStatus := []int{201, 201, 201, 429, 429}
	wantRemaining := []string{"2", "1", "0", "0", "0"}
	for i := range wantStatus {
		body := fmt.Sprintf(`{"long_url": "https://example.com/%d"}`, i)
		resp, r, err := shorten(srv.URL, body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != wantStatus[i] {
			t.Errorf("request %d: status %d, want %d", i+1, resp.StatusCode, wantStatus[i])
		}
		if got := resp.Header.Get("X-RateLimit-Remaining"); got != wantRemaining[i] {
			t.Errorf("request %d: X-RateLimit-Remaining %q, want %q", i+1, got, wantRemaining[i])
		}
		if got := resp.Header.Get("X-RateLimit-Limit"); got != "3" {
			t.Errorf("request %d: X-RateLimit-Limit %q, want 3", i+1, got)
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			secs, err := strconv.Atoi(resp.Header.Get("Retry-After"))
			if err != nil || secs < 1 || secs > 60 {
				t.Errorf("request %d: Retry-After %q, want 1 to 60 seconds", i+1, resp.Header.Get("Retry-After"))
			}
			if r.Error.Code != "rate_limited" {
				t.Errorf("request %d: error code %q, want rate_limited", i+1, r.Error.Code)
			}
		}
	}

	// Redirects aren't rate limited: only creating links is.
	for range 5 {
		if resp := get(t, srv.URL, "/1"); resp.StatusCode != http.StatusFound {
			t.Fatalf("redirect = %d, want 302; the limit must apply only to POST", resp.StatusCode)
		}
	}
}

// ---- Redis outage ----

// TestServesWhileRedisIsDown wires the cache and the rate limiter to a Redis
// that isn't there. Creating and following links must still work.
func TestServesWhileRedisIsDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	ln.Close() // nothing listens there now

	rdb, err := db.NewRedis(t.Context(), "redis://"+deadAddr, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rdb.Close() })
	limiter := ratelimit.NewRedisLimiter(rdb, uniqueName(t), 1, 1)
	srv, _ := newTestServer(t, urls.NewRedisCache(rdb, time.Hour), ratelimit.Middleware(limiter, quietLog))

	for i := range 5 { // more than the burst of 1: the limiter must let them all through
		resp, r, err := shorten(srv.URL, fmt.Sprintf(`{"long_url": "https://example.com/%d"}`, i))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("shorten %d = %d %+v, want 201 while Redis is down", i+1, resp.StatusCode, r)
		}
		if h := resp.Header.Get("X-RateLimit-Remaining"); h != "" {
			t.Errorf("shorten %d: X-RateLimit-Remaining = %q; a limiter that can't check shouldn't report", i+1, h)
		}
	}
	for range 3 {
		resp := get(t, srv.URL, "/1")
		if resp.StatusCode != http.StatusFound || resp.Header.Get("X-Cache") != "BYPASS" {
			t.Errorf("redirect = %d X-Cache %q, want 302 BYPASS", resp.StatusCode, resp.Header.Get("X-Cache"))
		}
	}
}
