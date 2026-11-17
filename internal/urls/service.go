// Package urls is the core of the service: creating short links and
// resolving them. The layers, top to bottom:
//
//	handler.go     HTTP: decode requests, call the service, write responses
//	service.go     the logic: dedup, key generation, caching, race handling
//	cache.go       Redis, in front of Postgres on the redirect path
//	repository.go  SQL against Postgres
package urls

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/sync/singleflight"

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
	// ErrCacheMiss means the cache has no answer for a key.
	ErrCacheMiss = errors.New("cache miss")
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

// Cache is a fast store in front of the Repository. cache.go implements it
// with Redis. Links never change once created, so a cached link can't go
// stale. The one entry that can is a cached "not found" for a key that gets
// created later, which is why Shorten calls Delete.
type Cache interface {
	// Get returns the cached link for key, ErrNotFound if the cache remembers
	// that key doesn't exist, or ErrCacheMiss if it has no answer.
	Get(ctx context.Context, key string) (URL, error)
	// Set caches u.
	Set(ctx context.Context, u URL) error
	// SetNotFound caches the fact that key doesn't exist.
	SetNotFound(ctx context.Context, key string) error
	// Delete removes whatever is cached for key.
	Delete(ctx context.Context, key string) error
}

// CacheStatus says where Resolve found its answer. The handler reports it
// in the X-Cache response header.
type CacheStatus string

const (
	CacheHit    CacheStatus = "HIT"    // answered by the cache
	CacheMiss   CacheStatus = "MISS"   // not cached: read from Postgres, then cached
	CacheBypass CacheStatus = "BYPASS" // cache off or failing: read from Postgres only
)

// loadTimeout bounds a Postgres lookup that several requests share (see load).
const loadTimeout = 3 * time.Second

// Service creates and resolves short links.
type Service struct {
	repo     Repository
	cache    Cache  // nil means caching is off
	selfHost string // this service's own host, e.g. "localhost:8080"
	log      *slog.Logger
	loads    singleflight.Group // Postgres lookups in progress, by key
}

// NewService returns a Service. cache may be nil to turn caching off.
// selfHost is the host part of BASE_URL; links pointing back at it are
// rejected so short links can't be chained.
func NewService(repo Repository, cache Cache, selfHost string, log *slog.Logger) *Service {
	return &Service{repo: repo, cache: cache, selfHost: selfHost, log: log}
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
		s.forgetNotFound(ctx, u.Key)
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

// forgetNotFound clears a cached "not found" for a key that now exists. That
// entry exists only if someone requested the key before it was created, but
// then this is the difference between a working link and a minute of 404s.
func (s *Service) forgetNotFound(ctx context.Context, key string) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Delete(ctx, key); err != nil {
		s.log.Debug("cache delete failed", "key", key, "err", err)
	}
}

// Resolve returns the link stored under key, and where the answer came from.
//
// It's cache-aside: ask the cache first; on a miss, read Postgres and cache
// the answer, including "not found", so repeated requests for a missing key
// don't each reach Postgres. If the cache fails, Postgres answers alone.
//
// Keys that can't exist (wrong characters or too long) are rejected without
// touching either store, so bots probing paths like /wp-login.php cost nothing.
func (s *Service) Resolve(ctx context.Context, key string) (URL, CacheStatus, error) {
	if !base62.IsValid(key) {
		return URL{}, "", ErrNotFound
	}
	if s.cache == nil {
		u, err := s.load(ctx, key, false)
		return u, CacheBypass, err
	}

	u, err := s.cache.Get(ctx, key)
	switch {
	case err == nil:
		return u, CacheHit, nil
	case errors.Is(err, ErrNotFound):
		return URL{}, CacheHit, ErrNotFound
	case errors.Is(err, ErrCacheMiss):
		u, err := s.load(ctx, key, true)
		return u, CacheMiss, err
	default:
		// Redis failed. Don't write the answer back: writing to a failing
		// Redis would only add another timeout to this request.
		s.log.Debug("cache read failed; reading postgres", "key", key, "err", err)
		u, err := s.load(ctx, key, false)
		return u, CacheBypass, err
	}
}

// load reads key from Postgres and, if fill is set, caches the answer.
//
// Concurrent loads of the same key share a single query (singleflight). When
// a popular link isn't cached, say right after its entry expires or while
// Redis is down, the requests arriving together cost Postgres one query
// between them instead of one each.
func (s *Service) load(ctx context.Context, key string, fill bool) (URL, error) {
	ch := s.loads.DoChan(key, func() (any, error) {
		// This query answers every request waiting on the key, so it must not
		// be cancelled just because the first request's client disconnects.
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
		defer cancel()

		u, err := s.repo.FindByKey(loadCtx, key)
		if fill {
			s.fill(loadCtx, key, u, err)
		}
		return u, err
	})
	select {
	case r := <-ch:
		u, _ := r.Val.(URL)
		return u, r.Err
	case <-ctx.Done(): // this request's client gave up; stop waiting
		return URL{}, ctx.Err()
	}
}

// fill caches the result of a Postgres lookup. A failed cache write only
// costs a future cache miss, so errors are logged and otherwise ignored.
func (s *Service) fill(ctx context.Context, key string, u URL, lookupErr error) {
	var err error
	switch {
	case lookupErr == nil:
		err = s.cache.Set(ctx, u)
	case errors.Is(lookupErr, ErrNotFound):
		err = s.cache.SetNotFound(ctx, key)
	default:
		return // Postgres failed: there's no answer worth caching
	}
	if err != nil {
		s.log.Debug("cache write failed", "key", key, "err", err)
	}
}
