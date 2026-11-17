package urls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/redis/go-redis/v9"
)

// cacheKeyPrefix namespaces the entries: link "2TX" is cached under
// "url:v1:2TX". Bump v1 if the stored format ever changes, so servers running
// old and new code never misread each other's entries.
const cacheKeyPrefix = "url:v1:"

// notFoundTTL is how long the cache remembers that a key doesn't exist. It
// is short because such an entry turns wrong the moment the key is created;
// Shorten deletes it then, and the short TTL caps the damage if that fails.
const notFoundTTL = time.Minute

// RedisCache implements Cache with one Redis string per key, holding the link
// as JSON, or JSON null for "this key doesn't exist".
type RedisCache struct {
	rdb redis.Cmdable
	ttl time.Duration
}

var _ Cache = (*RedisCache)(nil) // compile-time interface check

// NewRedisCache returns a cache whose entries expire after ttl, give or take
// 10%. rdb can be any go-redis client, including a cluster client.
func NewRedisCache(rdb redis.Cmdable, ttl time.Duration) *RedisCache {
	return &RedisCache{rdb: rdb, ttl: ttl}
}

// cacheEntry is the JSON stored per key. The key itself is in the Redis key.
type cacheEntry struct {
	ID        int64     `json:"id"`
	LongURL   string    `json:"long_url"`
	CreatedAt time.Time `json:"created_at"`
}

func (c *RedisCache) Get(ctx context.Context, key string) (URL, error) {
	data, err := c.rdb.Get(ctx, cacheKeyPrefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return URL{}, ErrCacheMiss
	}
	if err != nil {
		return URL{}, err
	}
	var e *cacheEntry
	if err := json.Unmarshal(data, &e); err != nil {
		// Report a miss, so the service reloads the link from Postgres and
		// overwrites the broken entry.
		return URL{}, fmt.Errorf("%w: undecodable entry for %q: %v", ErrCacheMiss, key, err)
	}
	if e == nil { // the stored value was null
		return URL{}, ErrNotFound
	}
	return URL{ID: e.ID, Key: key, LongURL: e.LongURL, CreatedAt: e.CreatedAt}, nil
}

func (c *RedisCache) Set(ctx context.Context, u URL) error {
	data, err := json.Marshal(cacheEntry{ID: u.ID, LongURL: u.LongURL, CreatedAt: u.CreatedAt.UTC()})
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, cacheKeyPrefix+u.Key, data, jitter(c.ttl)).Err()
}

func (c *RedisCache) SetNotFound(ctx context.Context, key string) error {
	return c.rdb.Set(ctx, cacheKeyPrefix+key, "null", notFoundTTL).Err()
}

func (c *RedisCache) Delete(ctx context.Context, key string) error {
	return c.rdb.Del(ctx, cacheKeyPrefix+key).Err()
}

// jitter returns a random duration within 10% of d. Entries cached at the
// same moment, for example when traffic returns after a restart, then expire
// spread out instead of all at once, which would send all of their traffic
// to Postgres together.
func jitter(d time.Duration) time.Duration {
	spread := int64(d / 5) // the width of the ±10% window
	if spread <= 0 {
		return d
	}
	return d - d/10 + time.Duration(rand.Int64N(spread))
}
