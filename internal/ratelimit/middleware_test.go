package ratelimit_test

// Unit tests for the HTTP middleware and ClientKey, using a fake limiter.
// They need no Redis.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cakash691/url-shortener/internal/ratelimit"
)

// fakeLimiter returns a fixed result and records the client keys it saw.
type fakeLimiter struct {
	res     ratelimit.Result
	err     error
	clients []string
}

func (f *fakeLimiter) Allow(_ context.Context, client string) (ratelimit.Result, error) {
	f.clients = append(f.clients, client)
	return f.res, f.err
}

// serve runs one request through the middleware and reports whether the
// wrapped handler ran.
func serve(l ratelimit.Limiter) (*httptest.ResponseRecorder, bool) {
	reached := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusCreated)
	})
	h := ratelimit.Middleware(l, slog.New(slog.DiscardHandler))(next)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/urls", nil)
	req.RemoteAddr = "203.0.113.7:51234"
	h.ServeHTTP(rec, req)
	return rec, reached
}

func TestMiddlewareAllows(t *testing.T) {
	l := &fakeLimiter{res: ratelimit.Result{Allowed: true, Limit: 10, Remaining: 7}}
	rec, reached := serve(l)

	if !reached || rec.Code != http.StatusCreated {
		t.Fatalf("handler reached = %v, status %d; want the request passed through", reached, rec.Code)
	}
	if rec.Header().Get("X-RateLimit-Limit") != "10" || rec.Header().Get("X-RateLimit-Remaining") != "7" {
		t.Errorf("headers = %v, want limit 10 and remaining 7", rec.Header())
	}
	if len(l.clients) != 1 || l.clients[0] != "203.0.113.7" {
		t.Errorf("limited by %v, want the client IP", l.clients)
	}
}

func TestMiddlewareDenies(t *testing.T) {
	tests := []struct {
		retryAfter time.Duration
		wantHeader string
	}{
		{1200 * time.Millisecond, "2"}, // rounded up: retrying after 1 s would fail again
		{0, "1"},                       // never tell a client to retry immediately
		{59 * time.Second, "59"},
	}
	for _, tt := range tests {
		l := &fakeLimiter{res: ratelimit.Result{Allowed: false, Limit: 10, Remaining: 0, RetryAfter: tt.retryAfter}}
		rec, reached := serve(l)

		if reached {
			t.Error("denied request reached the handler")
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("status = %d, want 429", rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != tt.wantHeader {
			t.Errorf("RetryAfter %v: Retry-After = %q, want %q", tt.retryAfter, got, tt.wantHeader)
		}
		var body struct {
			Error struct{ Code, Message string }
		}
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body.Error.Code != "rate_limited" {
			t.Errorf("body error = %+v (%v), want code rate_limited", body.Error, err)
		}
	}
}

// TestMiddlewareFailsOpen checks that a broken limiter lets requests through.
func TestMiddlewareFailsOpen(t *testing.T) {
	rec, reached := serve(&fakeLimiter{err: errors.New("redis: connection refused")})
	if !reached || rec.Code != http.StatusCreated {
		t.Fatalf("handler reached = %v, status %d; want the request let through", reached, rec.Code)
	}
	if h := rec.Header().Get("X-RateLimit-Remaining"); h != "" {
		t.Errorf("X-RateLimit-Remaining = %q; a limiter that can't check shouldn't report", h)
	}
}

func TestClientKey(t *testing.T) {
	tests := []struct {
		remoteAddr, want string
	}{
		{"203.0.113.7:51234", "203.0.113.7"},
		{"[::ffff:203.0.113.7]:443", "203.0.113.7"}, // IPv4 on an IPv6 socket
		{"[2001:db8:abcd:12:1:2:3:4]:443", "2001:db8:abcd:12::/64"},
		{"[2001:db8:abcd:12:ffff::9]:80", "2001:db8:abcd:12::/64"}, // same /64, same bucket
		{"[2001:db8:abcd:13::1]:80", "2001:db8:abcd:13::/64"},      // next /64, its own bucket
		{"[fe80::1%en0]:80", "fe80::/64"},
		{"not-an-address", "not-an-address"},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = tt.remoteAddr
		if got := ratelimit.ClientKey(req); got != tt.want {
			t.Errorf("ClientKey(%q) = %q, want %q", tt.remoteAddr, got, tt.want)
		}
	}
}

func TestClientKeyIgnoresForwardedHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.7:51234"
	req.Header.Set("X-Forwarded-For", "198.51.100.1") // trivially forged by any client
	if got := ratelimit.ClientKey(req); got != "203.0.113.7" {
		t.Errorf("ClientKey = %q, want the connection's address", got)
	}
}
