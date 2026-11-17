package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/cakash691/url-shortener/internal/breaker"
)

// ErrRedisUnavailable is returned instead of calling Redis while the circuit
// breaker is open.
var ErrRedisUnavailable = errors.New("redis unavailable (circuit breaker open)")

// Redis is optional for this service: when it's slow or down, redirects fall
// back to Postgres and the rate limiter lets requests through. So the client
// is tuned to give up on Redis quickly instead of waiting for it.
const (
	redisDialTimeout = 250 * time.Millisecond
	redisIOTimeout   = 100 * time.Millisecond // per read or write; Redis usually answers in well under 1 ms
	breakerThreshold = 3                      // consecutive failures that open the breaker
	breakerCooldown  = 5 * time.Second        // how long to skip Redis before trying it again
)

// NewRedis returns a Redis client for an optional dependency: short timeouts,
// no retries, and a circuit breaker that skips Redis while it's failing. It
// only fails on a malformed URL; if Redis is down, it logs and carries on.
func NewRedis(ctx context.Context, redisURL string, log *slog.Logger) (*redis.Client, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	opts.DialTimeout = redisDialTimeout
	opts.DialerRetries = 1 // one connection attempt; the default is 5, 100 ms apart
	opts.ReadTimeout = redisIOTimeout
	opts.WriteTimeout = redisIOTimeout
	opts.MaxRetries = -1 // no command retries: a failed cache read just goes to Postgres

	// go-redis prints its own diagnostics (like failed dials) straight to
	// stderr; route them through our logger at debug level instead.
	redis.SetLogger(slogAdapter{log})

	client := redis.NewClient(opts)
	b := breaker.New(breakerThreshold, breakerCooldown, func(open bool) {
		if open {
			log.Warn("redis unavailable: serving from Postgres without cache or rate limits", "retry_in", breakerCooldown)
		} else {
			log.Info("redis available again")
		}
	})
	client.AddHook(breakerHook{b})

	if err := client.Ping(ctx).Err(); err != nil {
		log.Warn("redis not reachable at startup; continuing without it", "addr", opts.Addr, "err", err)
	}
	return client, nil
}

// breakerHook puts the circuit breaker in front of every Redis command, the
// same way HTTP middleware wraps a handler: it can refuse a call up front,
// and it sees the result of every call that goes through.
type breakerHook struct {
	b *breaker.Breaker
}

func (h breakerHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h breakerHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if !h.b.Allow() {
			cmd.SetErr(ErrRedisUnavailable)
			return ErrRedisUnavailable
		}
		err := next(ctx, cmd)
		h.record(err)
		return err
	}
}

func (h breakerHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if !h.b.Allow() {
			for _, cmd := range cmds {
				cmd.SetErr(ErrRedisUnavailable)
			}
			return ErrRedisUnavailable
		}
		err := next(ctx, cmds)
		h.record(err)
		return err
	}
}

// record tells the breaker whether Redis itself worked.
func (h breakerHook) record(err error) {
	var reply redis.Error
	switch {
	case err == nil, errors.As(err, &reply):
		// Redis answered. Replies like redis.Nil (no such key) or NOSCRIPT are
		// normal results, not outages.
		h.b.Success()
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The caller gave up, which says nothing about Redis.
	default:
		// Connection refused, timeout, connection pool exhausted: Redis is in trouble.
		h.b.Failure()
	}
}

// slogAdapter implements go-redis's logger interface on top of slog.
type slogAdapter struct {
	log *slog.Logger
}

func (a slogAdapter) Printf(ctx context.Context, format string, v ...any) {
	if a.log.Enabled(ctx, slog.LevelDebug) {
		a.log.DebugContext(ctx, "go-redis: "+fmt.Sprintf(format, v...))
	}
}
