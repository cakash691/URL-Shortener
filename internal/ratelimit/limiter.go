// Package ratelimit limits how often each client can call an endpoint, with
// a token bucket per client stored in Redis.
//
// Each client's bucket holds up to Burst tokens. A request takes one, and
// tokens refill at a steady rate. So a client can send Burst requests at once,
// then one per refill interval: short bursts are fine, floods are not.
package ratelimit

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Result is the outcome of one rate-limit check.
type Result struct {
	Allowed    bool
	Limit      int           // bucket size: the most requests allowed at once
	Remaining  int           // whole tokens left after this request
	RetryAfter time.Duration // when denied: how long until a token is available
}

// Limiter decides whether a client may make another request.
type Limiter interface {
	Allow(ctx context.Context, client string) (Result, error)
}

//go:embed token_bucket.lua
var tokenBucketLua string

// tokenBucket runs the script by its SHA1 hash (EVALSHA), sending the full
// text only the first time, or after a Redis restart forgets it.
var tokenBucket = redis.NewScript(tokenBucketLua)

// RedisLimiter is a token-bucket Limiter whose buckets live in Redis, so all
// server instances share them, and a Lua script updates each one atomically.
type RedisLimiter struct {
	rdb       redis.Scripter
	prefix    string
	burst     int
	perSecond float64
}

var _ Limiter = (*RedisLimiter)(nil) // compile-time interface check

// NewRedisLimiter returns a limiter that lets each client send up to burst
// requests at once, refilling at perMinute requests per minute. name keeps
// the buckets of different endpoints apart, as keys "ratelimit:<name>:<client>".
func NewRedisLimiter(rdb redis.Scripter, name string, burst int, perMinute float64) *RedisLimiter {
	return &RedisLimiter{
		rdb:       rdb,
		prefix:    "ratelimit:" + name + ":",
		burst:     burst,
		perSecond: perMinute / 60,
	}
}

// Allow takes a token from client's bucket if one is left.
func (l *RedisLimiter) Allow(ctx context.Context, client string) (Result, error) {
	vals, err := tokenBucket.Run(ctx, l.rdb, []string{l.prefix + client}, l.burst, l.perSecond, 1).Int64Slice()
	if err != nil {
		return Result{}, err
	}
	if len(vals) != 3 {
		return Result{}, fmt.Errorf("token bucket script returned %d values, want 3", len(vals))
	}
	return Result{
		Allowed:    vals[0] == 1,
		Limit:      l.burst,
		Remaining:  int(vals[1]),
		RetryAfter: time.Duration(vals[2]) * time.Millisecond,
	}, nil
}
