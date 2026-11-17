package ratelimit_test

// Integration tests for the token bucket against a real Redis (database 15).
// They skip themselves when Redis isn't running, or with `go test -short`.

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/cakash691/url-shortener/internal/ratelimit"
)

// newTestLimiter returns a limiter with a name no other test run uses, so
// leftover buckets from earlier runs can't interfere, plus the bucket-key
// prefix and the raw client.
func newTestLimiter(t *testing.T, burst int, perMinute float64) (*ratelimit.RedisLimiter, string, *redis.Client) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test; skipped with -short")
	}
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		url = "redis://localhost:6379/15"
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	opts.DialerRetries = 1 // when Redis isn't running, skip at once instead of after retries
	opts.MaxRetries = -1
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.Ping(t.Context()).Err(); err != nil {
		t.Skipf("Redis not reachable, skipping integration test (start it with `make up`): %v", err)
	}
	name := strings.ReplaceAll(t.Name(), "/", "-") + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	return ratelimit.NewRedisLimiter(rdb, name, burst, perMinute), "ratelimit:" + name + ":", rdb
}

func TestBurstThenDeny(t *testing.T) {
	l, _, _ := newTestLimiter(t, 5, 1) // 5 at once, then 1 per minute

	for want := 4; want >= 0; want-- {
		res, err := l.Allow(t.Context(), "1.2.3.4")
		if err != nil {
			t.Fatal(err)
		}
		if !res.Allowed || res.Remaining != want || res.Limit != 5 {
			t.Fatalf("got %+v, want allowed with %d remaining of 5", res, want)
		}
	}
	res, err := l.Allow(t.Context(), "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	if res.Allowed || res.Remaining != 0 {
		t.Fatalf("6th request: %+v, want denied with 0 remaining", res)
	}
	// One token per minute, and the bucket is empty: the wait is just under a minute.
	if res.RetryAfter < 55*time.Second || res.RetryAfter > time.Minute {
		t.Errorf("RetryAfter = %v, want about a minute", res.RetryAfter)
	}
}

// TestConcurrentRequestsCannotExceedBurst fires 100 requests at once at a
// bucket of 10. Because the Lua script runs atomically, exactly 10 may pass.
// With a separate read and write instead, several requests could read the
// same token count and all be let through.
func TestConcurrentRequestsCannotExceedBurst(t *testing.T) {
	l, _, _ := newTestLimiter(t, 10, 1)

	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 100 {
		wg.Go(func() {
			<-start
			res, err := l.Allow(t.Context(), "5.6.7.8")
			if err != nil {
				t.Error(err)
				return
			}
			if res.Allowed {
				allowed.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != 10 {
		t.Errorf("%d of 100 simultaneous requests allowed, want exactly 10", got)
	}
}

func TestTokensRefill(t *testing.T) {
	l, _, _ := newTestLimiter(t, 2, 600) // 10 tokens per second: one every 100 ms

	for range 2 {
		if res, _ := l.Allow(t.Context(), "c"); !res.Allowed {
			t.Fatal("denied within the burst")
		}
	}
	res, err := l.Allow(t.Context(), "c")
	if err != nil {
		t.Fatal(err)
	}
	if res.Allowed || res.RetryAfter <= 0 || res.RetryAfter > 100*time.Millisecond {
		t.Fatalf("got %+v, want denied with RetryAfter in (0, 100ms]", res)
	}

	time.Sleep(res.RetryAfter + 50*time.Millisecond)
	if res, _ := l.Allow(t.Context(), "c"); !res.Allowed {
		t.Errorf("still denied after waiting RetryAfter: %+v", res)
	}
}

func TestClientsHaveSeparateBuckets(t *testing.T) {
	l, _, _ := newTestLimiter(t, 1, 1)

	if res, _ := l.Allow(t.Context(), "alice"); !res.Allowed {
		t.Fatal("alice's first request denied")
	}
	if res, _ := l.Allow(t.Context(), "alice"); res.Allowed {
		t.Fatal("alice's second request allowed beyond her burst of 1")
	}
	if res, _ := l.Allow(t.Context(), "bob"); !res.Allowed {
		t.Error("bob was denied because of alice's requests")
	}
}

// TestIdleBucketExpires checks that a bucket deletes itself once it would be
// full again, so idle clients take no memory in Redis.
func TestIdleBucketExpires(t *testing.T) {
	l, prefix, rdb := newTestLimiter(t, 3, 60) // full again after 3 tokens / (1 per second) = 3s

	if _, err := l.Allow(t.Context(), "idle"); err != nil {
		t.Fatal(err)
	}
	left, err := rdb.PTTL(t.Context(), prefix+"idle").Result()
	if err != nil {
		t.Fatal(err)
	}
	if left <= 2*time.Second || left > 3*time.Second {
		t.Errorf("bucket expires in %v, want just under 3s", left)
	}
}
