// Package urls is the core of the service: creating short links and
// resolving them. The layers, top to bottom:
//
//	handler.go     HTTP: decode requests, call the service, write responses
//	service.go     the logic: dedup, key generation, race handling
//	repository.go  SQL against Postgres
package urls

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cakash691/url-shortener/internal/base62"
)

// URL is a stored short link.
type URL struct {
	ID        int64
	Key       string
	LongURL   string
	CreatedAt time.Time
}

var (
	// ErrNotFound means no link exists for the given key or long URL.
	ErrNotFound = errors.New("short link not found")
	// ErrDuplicate means an insert was skipped because a row for the same
	// long URL already exists.
	ErrDuplicate = errors.New("long url already shortened")
)

// Repository is everything the service needs from storage. repository.go
// implements it with Postgres; the unit tests use an in-memory fake.
type Repository interface {
	// FindByLongURL returns the link for longURL, or ErrNotFound.
	FindByLongURL(ctx context.Context, longURL string) (URL, error)
	// FindByKey returns the link stored under key, or ErrNotFound.
	FindByKey(ctx context.Context, key string) (URL, error)
	// NextID reserves a new, never-used id.
	NextID(ctx context.Context) (int64, error)
	// Insert stores u and returns it with CreatedAt set. If a row for the
	// same long URL already exists, it stores nothing and returns ErrDuplicate.
	Insert(ctx context.Context, u URL) (URL, error)
}

// Service creates and resolves short links.
type Service struct {
	repo     Repository
	selfHost string // this service's own host, e.g. "localhost:8080"
}

// NewService returns a Service. selfHost is the host part of BASE_URL; links
// pointing back at it are rejected so short links can't be chained.
func NewService(repo Repository, selfHost string) *Service {
	return &Service{repo: repo, selfHost: selfHost}
}

// Shorten returns the short link for rawURL, creating it if needed.
// created reports whether this call made a new link; it is false when the
// URL had already been shortened.
func (s *Service) Shorten(ctx context.Context, rawURL string) (u URL, created bool, err error) {
	longURL, err := validateLongURL(rawURL, s.selfHost)
	if err != nil {
		return URL{}, false, err
	}

	// 1. Already shortened? Every long URL maps to exactly one short link.
	u, err = s.repo.FindByLongURL(ctx, longURL)
	if err == nil {
		return u, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return URL{}, false, err
	}

	// 2. New URL: reserve the next id and Base62-encode it into the key.
	//    Ids are unique, so keys are unique, with no collision check needed.
	id, err := s.repo.NextID(ctx)
	if err != nil {
		return URL{}, false, err
	}
	if id <= 0 {
		return URL{}, false, fmt.Errorf("sequence returned non-positive id %d", id)
	}
	u, err = s.repo.Insert(ctx, URL{ID: id, Key: base62.Encode(uint64(id)), LongURL: longURL})
	if err == nil {
		return u, true, nil
	}
	if !errors.Is(err, ErrDuplicate) {
		return URL{}, false, err
	}

	// 3. Lost a race: another request inserted the same URL between steps 1
	//    and 2, and the unique index turned our insert into a no-op. Return
	//    the winner's link. Our reserved id is simply never used.
	u, err = s.repo.FindByLongURL(ctx, longURL)
	if err != nil {
		return URL{}, false, fmt.Errorf("re-reading link after duplicate insert: %w", err)
	}
	return u, false, nil
}

// Resolve returns the link stored under key. Keys that can't exist (wrong
// characters or too long) are rejected without a database query, so bots
// probing paths like /wp-login.php cost nothing.
func (s *Service) Resolve(ctx context.Context, key string) (URL, error) {
	if !base62.IsValid(key) {
		return URL{}, ErrNotFound
	}
	return s.repo.FindByKey(ctx, key)
}
