// Package config reads the server's settings from environment variables.
// Every setting has a default that matches docker-compose.yml, so the
// server runs locally with no .env file at all.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every setting the server needs.
type Config struct {
	Port        string     // PORT: TCP port to listen on
	BaseURL     string     // BASE_URL: scheme and host used in short links, no trailing slash
	BaseHost    string     // host part of BaseURL, e.g. "localhost:8080"
	DatabaseURL string     // DATABASE_URL: Postgres connection string
	LogLevel    slog.Level // LOG_LEVEL: debug, info, warn or error

	RedisURL           string        // REDIS_URL: Redis connection string
	CacheEnabled       bool          // CACHE_ENABLED: cache redirects in Redis
	CacheTTL           time.Duration // CACHE_TTL: how long a link stays cached (±10%)
	RateLimitEnabled   bool          // RATE_LIMIT_ENABLED: rate-limit link creation per client
	RateLimitBurst     int           // RATE_LIMIT_BURST: links a client can create at once
	RateLimitPerMinute float64       // RATE_LIMIT_PER_MINUTE: the steady rate after a burst
}

// Load reads the environment and validates it, so a typo fails at startup
// instead of producing broken links later. It reports every problem at once.
func Load() (Config, error) {
	var r reader
	cfg := Config{
		Port:        getenv("PORT", "8080"),
		BaseURL:     strings.TrimRight(getenv("BASE_URL", "http://localhost:8080"), "/"),
		DatabaseURL: getenv("DATABASE_URL", "postgres://shortener:shortener@localhost:5432/shortener?sslmode=disable"),
		RedisURL:    getenv("REDIS_URL", "redis://localhost:6379/0"),

		CacheEnabled:       r.boolean("CACHE_ENABLED", true),
		CacheTTL:           r.duration("CACHE_TTL", 24*time.Hour, time.Second),
		RateLimitEnabled:   r.boolean("RATE_LIMIT_ENABLED", true),
		RateLimitBurst:     r.integer("RATE_LIMIT_BURST", 10, 1),
		RateLimitPerMinute: r.positive("RATE_LIMIT_PER_MINUTE", 60),
	}

	if p, err := strconv.Atoi(cfg.Port); err != nil || p < 1 || p > 65535 {
		r.fail("PORT must be a number from 1 to 65535, got %q", cfg.Port)
	}

	if u, err := url.Parse(cfg.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		r.fail("BASE_URL must be an absolute http(s) URL like http://localhost:8080, got %q", cfg.BaseURL)
	} else if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		r.fail("BASE_URL must not have a path, query or fragment, got %q", cfg.BaseURL)
	} else {
		cfg.BaseHost = u.Host
	}

	if u, err := url.Parse(cfg.RedisURL); err != nil || (u.Scheme != "redis" && u.Scheme != "rediss" && u.Scheme != "unix") {
		r.fail("REDIS_URL must look like redis://localhost:6379/0, got %q", cfg.RedisURL)
	}

	if err := cfg.LogLevel.UnmarshalText([]byte(getenv("LOG_LEVEL", "info"))); err != nil {
		r.fail("LOG_LEVEL must be debug, info, warn or error, got %q", os.Getenv("LOG_LEVEL"))
	}

	if err := errors.Join(r.errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// reader parses typed settings, collecting every problem instead of stopping
// at the first, so a misconfigured server lists all its mistakes in one go.
type reader struct {
	errs []error
}

func (r *reader) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

func (r *reader) boolean(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail("%s must be true or false, got %q", key, v)
	}
	return b
}

func (r *reader) integer(key string, fallback, minimum int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minimum {
		r.fail("%s must be a whole number of at least %d, got %q", key, minimum, v)
	}
	return n
}

func (r *reader) positive(key string, fallback float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f > 0) || math.IsInf(f, 0) { // !(f > 0) also rejects NaN
		r.fail("%s must be a number greater than 0, got %q", key, v)
	}
	return f
}

func (r *reader) duration(key string, fallback, minimum time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < minimum {
		r.fail("%s must be a duration of at least %v, like 1h or 30m, got %q", key, minimum, v)
	}
	return d
}
