package db

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/cakash691/url-shortener/internal/breaker"
)

// syncBuffer is a bytes.Buffer that is safe to write from several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newCapturingLogger() (*slog.Logger, *syncBuffer) {
	var buf syncBuffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})), &buf
}

// redisReply is a stand-in for an error reply from the Redis server.
type redisReply string

func (e redisReply) Error() string { return string(e) }
func (redisReply) RedisError()     {}

func TestRecordClassifiesErrors(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantOpen bool
	}{
		{"success", nil, false},
		{"key not found", redis.Nil, false},
		{"error reply from Redis", redisReply("NOSCRIPT No matching script"), false},
		{"caller canceled", context.Canceled, false},
		{"caller deadline", context.DeadlineExceeded, false},
		{"connection refused", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"timeout", &net.OpError{Op: "read", Err: errors.New("i/o timeout")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := breakerHook{breaker.New(1, time.Minute, nil)}
			h.record(tt.err)
			if open := !h.b.Allow(); open != tt.wantOpen {
				t.Errorf("breaker open = %v, want %v", open, tt.wantOpen)
			}
		})
	}
}

// expectBreakerOpens calls Redis until the breaker opens. Each failed call
// must give up within maxCall, the breaker must open within
// breakerThreshold calls (counting the startup ping), and calls after that
// must be refused instantly.
func expectBreakerOpens(t *testing.T, client *redis.Client, maxCall time.Duration) {
	t.Helper()
	calls := 1 // NewRedis's startup ping already failed once
	for {
		start := time.Now()
		err := client.Get(t.Context(), "k").Err()
		d := time.Since(start)
		if errors.Is(err, ErrRedisUnavailable) {
			break
		}
		if err == nil {
			t.Fatal("Get succeeded against a broken Redis")
		}
		if d > maxCall {
			t.Errorf("failed call took %v, want at most %v", d, maxCall)
		}
		calls++
		if calls > breakerThreshold {
			t.Fatalf("breaker still closed after %d failed calls", calls)
		}
	}
	for range 3 {
		start := time.Now()
		if err := client.Get(t.Context(), "k").Err(); !errors.Is(err, ErrRedisUnavailable) {
			t.Fatalf("err = %v, want ErrRedisUnavailable while the breaker is open", err)
		}
		if d := time.Since(start); d > 5*time.Millisecond {
			t.Errorf("refused call took %v; an open breaker should answer instantly", d)
		}
	}
}

// TestBreakerSkipsStoppedRedis points the client at a port nothing listens
// on, like a stopped Redis container.
func TestBreakerSkipsStoppedRedis(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // now nothing is listening there

	log, logs := newCapturingLogger()
	client, err := NewRedis(t.Context(), "redis://"+addr, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })

	expectBreakerOpens(t, client, 100*time.Millisecond) // "connection refused" is immediate
	if n := strings.Count(logs.String(), "redis unavailable"); n != 1 {
		t.Errorf("logged the outage %d times, want once:\n%s", n, logs)
	}
}

// TestBreakerSkipsHungRedis points the client at a server that accepts
// connections but never answers, like a frozen Redis. Each call must give up
// after the short timeout, and the breaker must then stop calling at all.
// (Each call here counts twice: go-redis sends its connection handshake
// through the same hook as the command, and both time out.)
func TestBreakerSkipsHungRedis(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c) // hold the connection open, never reply
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})

	log, _ := newCapturingLogger()
	start := time.Now()
	client, err := NewRedis(t.Context(), "redis://"+ln.Addr().String(), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	if d := time.Since(start); d > time.Second {
		t.Errorf("startup ping took %v against a hung Redis; the timeouts should cap it", d)
	}
	expectBreakerOpens(t, client, time.Second)
}

func TestNewRedisRejectsBadURL(t *testing.T) {
	log, _ := newCapturingLogger()
	if _, err := NewRedis(t.Context(), "http://localhost:6379", log); err == nil {
		t.Error("accepted a non-redis URL")
	}
}
