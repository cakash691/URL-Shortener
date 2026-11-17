package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

var allKeys = []string{
	"PORT", "BASE_URL", "DATABASE_URL", "LOG_LEVEL", "REDIS_URL",
	"CACHE_ENABLED", "CACHE_TTL", "RATE_LIMIT_ENABLED", "RATE_LIMIT_BURST", "RATE_LIMIT_PER_MINUTE",
}

// setEnv clears every setting, then applies env. t.Setenv restores the
// original values when the test ends.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range allKeys {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func TestDefaults(t *testing.T) {
	setEnv(t, nil)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Port:               "8080",
		BaseURL:            "http://localhost:8080",
		BaseHost:           "localhost:8080",
		DatabaseURL:        "postgres://shortener:shortener@localhost:5432/shortener?sslmode=disable",
		LogLevel:           slog.LevelInfo,
		RedisURL:           "redis://localhost:6379/0",
		CacheEnabled:       true,
		CacheTTL:           24 * time.Hour,
		RateLimitEnabled:   true,
		RateLimitBurst:     10,
		RateLimitPerMinute: 60,
	}
	if cfg != want {
		t.Errorf("defaults:\n got %+v\nwant %+v", cfg, want)
	}
}

func TestOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"BASE_URL":              "https://sho.rt/",
		"LOG_LEVEL":             "debug",
		"CACHE_ENABLED":         "false",
		"CACHE_TTL":             "90m",
		"RATE_LIMIT_ENABLED":    "0",
		"RATE_LIMIT_BURST":      "3",
		"RATE_LIMIT_PER_MINUTE": "0.5",
	})
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseURL != "https://sho.rt" || cfg.BaseHost != "sho.rt" {
		t.Errorf("BASE_URL parsed as %q / %q", cfg.BaseURL, cfg.BaseHost)
	}
	if cfg.LogLevel != slog.LevelDebug || cfg.CacheEnabled || cfg.CacheTTL != 90*time.Minute ||
		cfg.RateLimitEnabled || cfg.RateLimitBurst != 3 || cfg.RateLimitPerMinute != 0.5 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
}

func TestInvalidValues(t *testing.T) {
	tests := []struct{ key, value string }{
		{"PORT", "http"},
		{"PORT", "70000"},
		{"BASE_URL", "localhost:8080"},
		{"BASE_URL", "http://localhost:8080/links"},
		{"LOG_LEVEL", "loud"},
		{"REDIS_URL", "localhost:6379"},
		{"CACHE_ENABLED", "maybe"},
		{"CACHE_TTL", "24"}, // a duration needs a unit
		{"CACHE_TTL", "10ms"},
		{"RATE_LIMIT_BURST", "0"},
		{"RATE_LIMIT_BURST", "ten"},
		{"RATE_LIMIT_PER_MINUTE", "0"},
		{"RATE_LIMIT_PER_MINUTE", "-5"},
		{"RATE_LIMIT_PER_MINUTE", "NaN"},
		{"RATE_LIMIT_PER_MINUTE", "Inf"},
	}
	for _, tt := range tests {
		setEnv(t, map[string]string{tt.key: tt.value})
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), tt.key) {
			t.Errorf("%s=%q: err = %v, want an error naming %s", tt.key, tt.value, err, tt.key)
		}
	}
}

func TestReportsEveryProblemAtOnce(t *testing.T) {
	setEnv(t, map[string]string{"PORT": "x", "CACHE_TTL": "soon", "RATE_LIMIT_BURST": "-1"})
	_, err := Load()
	if err == nil {
		t.Fatal("no error")
	}
	for _, key := range []string{"PORT", "CACHE_TTL", "RATE_LIMIT_BURST"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error doesn't mention %s:\n%v", key, err)
		}
	}
}
