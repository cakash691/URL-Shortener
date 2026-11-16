// Package config reads the server's settings from environment variables.
// Every setting has a default that matches docker-compose.yml, so the
// server runs locally with no .env file at all.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds every setting the server needs.
type Config struct {
	Port        string     // PORT: TCP port to listen on
	BaseURL     string     // BASE_URL: scheme and host used in short links, no trailing slash
	BaseHost    string     // host part of BaseURL, e.g. "localhost:8080"
	DatabaseURL string     // DATABASE_URL: Postgres connection string
	LogLevel    slog.Level // LOG_LEVEL: debug, info, warn or error
}

// Load reads the environment and validates it, so a typo fails at
// startup instead of producing broken links later.
func Load() (Config, error) {
	cfg := Config{
		Port:        getenv("PORT", "8080"),
		BaseURL:     strings.TrimRight(getenv("BASE_URL", "http://localhost:8080"), "/"),
		DatabaseURL: getenv("DATABASE_URL", "postgres://shortener:shortener@localhost:5432/shortener?sslmode=disable"),
	}

	if p, err := strconv.Atoi(cfg.Port); err != nil || p < 1 || p > 65535 {
		return Config{}, fmt.Errorf("PORT must be a number from 1 to 65535, got %q", cfg.Port)
	}

	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, fmt.Errorf("BASE_URL must be an absolute http(s) URL like http://localhost:8080, got %q", cfg.BaseURL)
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return Config{}, fmt.Errorf("BASE_URL must not have a path, query or fragment, got %q", cfg.BaseURL)
	}
	cfg.BaseHost = u.Host

	if err := cfg.LogLevel.UnmarshalText([]byte(getenv("LOG_LEVEL", "info"))); err != nil {
		return Config{}, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
