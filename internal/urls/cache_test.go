package urls_test

// Integration tests for RedisCache against a real Redis.

import (
	"errors"
	"testing"
	"time"

	"github.com/cakash691/url-shortener/internal/urls"
)

func TestRedisCacheRoundTrip(t *testing.T) {
	rdb := newTestRedis(t)
	ttl := time.Hour
	cache := urls.NewRedisCache(rdb, ttl)
	want := urls.URL{ID: 11157, Key: "2TX", LongURL: "https://example.com/x", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}

	if err := cache.Set(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	got, err := cache.Get(t.Context(), "2TX")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Key != want.Key || got.LongURL != want.LongURL || !got.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("Get = %+v, want %+v", got, want)
	}

	// Entries expire after the TTL ± 10%, spread out on purpose.
	left, err := rdb.PTTL(t.Context(), "url:v1:2TX").Result()
	if err != nil {
		t.Fatal(err)
	}
	if left < ttl*9/10-time.Second || left > ttl*11/10 {
		t.Errorf("entry expires in %v, want within 10%% of %v", left, ttl)
	}
}

func TestRedisCacheNotFoundMissAndDelete(t *testing.T) {
	rdb := newTestRedis(t)
	cache := urls.NewRedisCache(rdb, time.Hour)

	if _, err := cache.Get(t.Context(), "never"); !errors.Is(err, urls.ErrCacheMiss) {
		t.Errorf("Get of an uncached key: err = %v, want ErrCacheMiss", err)
	}

	if err := cache.SetNotFound(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(t.Context(), "gone"); !errors.Is(err, urls.ErrNotFound) {
		t.Errorf("Get after SetNotFound: err = %v, want ErrNotFound", err)
	}
	if left := rdb.PTTL(t.Context(), "url:v1:gone").Val(); left <= 0 || left > time.Minute {
		t.Errorf("cached not-found expires in %v, want at most a minute", left)
	}

	if err := cache.Delete(t.Context(), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(t.Context(), "gone"); !errors.Is(err, urls.ErrCacheMiss) {
		t.Errorf("Get after Delete: err = %v, want ErrCacheMiss", err)
	}
}

// TestRedisCacheBrokenEntryIsAMiss checks that an entry that can't be decoded
// counts as a miss, so the service reloads the link and overwrites it.
func TestRedisCacheBrokenEntryIsAMiss(t *testing.T) {
	rdb := newTestRedis(t)
	cache := urls.NewRedisCache(rdb, time.Hour)
	if err := rdb.Set(t.Context(), "url:v1:junk", "{not json", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(t.Context(), "junk"); !errors.Is(err, urls.ErrCacheMiss) {
		t.Errorf("err = %v, want ErrCacheMiss", err)
	}
}
