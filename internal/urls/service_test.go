package urls_test

// Unit tests for the service's logic, using in-memory fakes for the
// repository and the cache. They need no database.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cakash691/url-shortener/internal/urls"
)

// fakeRepo is an in-memory Repository.
type fakeRepo struct {
	mu     sync.Mutex
	byKey  map[string]urls.URL
	byLong map[string]urls.URL
	nextID int64
	calls  map[string]int

	// raceOnInsert, when set, stores a competing row for the same long URL
	// just before Insert runs, as if another request won the race.
	raceOnInsert bool
	// failNextID, when set, makes NextID return this error.
	failNextID error
	// release, when set, makes FindByKey wait until it's closed.
	release chan struct{}
}

func newFakeRepo(firstID int64) *fakeRepo {
	return &fakeRepo{
		byKey:  map[string]urls.URL{},
		byLong: map[string]urls.URL{},
		nextID: firstID,
		calls:  map[string]int{},
	}
}

func (f *fakeRepo) FindByLongURL(_ context.Context, longURL string) (urls.URL, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["FindByLongURL"]++
	if u, ok := f.byLong[longURL]; ok {
		return u, nil
	}
	return urls.URL{}, urls.ErrNotFound
}

func (f *fakeRepo) FindByKey(_ context.Context, key string) (urls.URL, error) {
	f.mu.Lock()
	f.calls["FindByKey"]++
	release := f.release
	f.mu.Unlock()
	if release != nil {
		<-release // wait without holding the lock
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.byKey[key]; ok {
		return u, nil
	}
	return urls.URL{}, urls.ErrNotFound
}

func (f *fakeRepo) NextID(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["NextID"]++
	if f.failNextID != nil {
		return 0, f.failNextID
	}
	id := f.nextID
	f.nextID++
	return id, nil
}

func (f *fakeRepo) Insert(_ context.Context, u urls.URL) (urls.URL, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["Insert"]++
	if f.raceOnInsert {
		f.raceOnInsert = false
		f.store(urls.URL{ID: 999, Key: "winner", LongURL: u.LongURL, CreatedAt: time.Now()})
	}
	if _, exists := f.byLong[u.LongURL]; exists {
		return urls.URL{}, urls.ErrDuplicate
	}
	u.CreatedAt = time.Now()
	f.store(u)
	return u, nil
}

func (f *fakeRepo) store(u urls.URL) {
	f.byKey[u.Key] = u
	f.byLong[u.LongURL] = u
}

func (f *fakeRepo) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// fakeCache is an in-memory Cache.
type fakeCache struct {
	mu      sync.Mutex
	entries map[string]*urls.URL // a nil value is a cached "not found"
	calls   map[string]int
	failGet error // when set, every Get returns it, like a broken Redis
}

func newFakeCache() *fakeCache {
	return &fakeCache{entries: map[string]*urls.URL{}, calls: map[string]int{}}
}

func (c *fakeCache) Get(_ context.Context, key string) (urls.URL, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["Get"]++
	if c.failGet != nil {
		return urls.URL{}, c.failGet
	}
	u, ok := c.entries[key]
	switch {
	case !ok:
		return urls.URL{}, urls.ErrCacheMiss
	case u == nil:
		return urls.URL{}, urls.ErrNotFound
	}
	return *u, nil
}

func (c *fakeCache) Set(_ context.Context, u urls.URL) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["Set"]++
	c.entries[u.Key] = &u
	return nil
}

func (c *fakeCache) SetNotFound(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["SetNotFound"]++
	c.entries[key] = nil
	return nil
}

func (c *fakeCache) Delete(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["Delete"]++
	delete(c.entries, key)
	return nil
}

func (c *fakeCache) count(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[method]
}

// newService returns a service over fresh fakes. cache may be nil.
func newService(repo *fakeRepo, cache *fakeCache) *urls.Service {
	if cache == nil {
		return urls.NewService(repo, nil, "short.test", quietLog) // a true nil interface: caching off
	}
	return urls.NewService(repo, cache, "short.test", quietLog)
}

// ---- Shorten ----

func TestShortenCreatesBase62Key(t *testing.T) {
	svc := newService(newFakeRepo(11157), nil) // the ByteByteGo example id

	u, created, err := svc.Shorten(t.Context(), "https://example.com/a/long/path")
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Error("created = false for a new URL, want true")
	}
	if u.ID != 11157 || u.Key != "2TX" {
		t.Errorf("got id %d key %q, want id 11157 key %q", u.ID, u.Key, "2TX")
	}
}

func TestShortenSameURLReturnsExistingLink(t *testing.T) {
	repo := newFakeRepo(1)
	svc := newService(repo, nil)

	first, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	second, created, err := svc.Shorten(t.Context(), "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("created = true for a URL shortened before, want false")
	}
	if second.Key != first.Key {
		t.Errorf("second key %q != first key %q", second.Key, first.Key)
	}
	if n := repo.count("NextID"); n != 1 {
		t.Errorf("NextID called %d times, want 1 (no id wasted on a known URL)", n)
	}
}

func TestShortenTrimsWhitespace(t *testing.T) {
	svc := newService(newFakeRepo(1), nil)
	u, _, err := svc.Shorten(t.Context(), "  https://example.com/page \n")
	if err != nil {
		t.Fatal(err)
	}
	if u.LongURL != "https://example.com/page" {
		t.Errorf("LongURL = %q, want it trimmed", u.LongURL)
	}
}

func TestShortenLosingRaceReturnsWinner(t *testing.T) {
	repo := newFakeRepo(1)
	repo.raceOnInsert = true
	svc := newService(repo, nil)

	u, created, err := svc.Shorten(t.Context(), "https://example.com/contested")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Error("created = true after losing the race, want false")
	}
	if u.Key != "winner" {
		t.Errorf("key = %q, want the winning request's key %q", u.Key, "winner")
	}
}

func TestShortenRejectsInvalidURLs(t *testing.T) {
	tests := []struct {
		name, in, wantMsg string
	}{
		{"empty", "", "required"},
		{"only spaces", "   ", "required"},
		{"no scheme", "example.com/page", "http:// or https://"},
		{"ftp", "ftp://example.com/file", "http:// or https://"},
		{"javascript", "javascript:alert(1)", "http:// or https://"},
		{"no host", "https://", "host"},
		{"credentials", "https://google.com@evil.example/login", "username or password"},
		{"own short link", "http://short.test/abc", "already a short link"},
		{"own short link, any case", "http://SHORT.test/abc", "already a short link"},
		{"control character", "https://example.com/\nLocation: evil", "not a valid URL"},
		{"too long", "https://example.com/" + strings.Repeat("a", 2048), "at most 2048"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFakeRepo(1)
			svc := newService(repo, nil)
			_, _, err := svc.Shorten(t.Context(), tt.in)
			var verr *urls.ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("err = %v, want *ValidationError", err)
			}
			if !strings.Contains(verr.Message, tt.wantMsg) {
				t.Errorf("message %q does not mention %q", verr.Message, tt.wantMsg)
			}
			if len(repo.calls) != 0 {
				t.Errorf("repository was called (%v); invalid input should stop first", repo.calls)
			}
		})
	}
}

func TestShortenPropagatesStorageErrors(t *testing.T) {
	repo := newFakeRepo(1)
	repo.failNextID = errors.New("sequence unavailable")
	svc := newService(repo, nil)

	_, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err == nil || !strings.Contains(err.Error(), "sequence unavailable") {
		t.Fatalf("err = %v, want the storage error", err)
	}
	var verr *urls.ValidationError
	if errors.As(err, &verr) {
		t.Error("storage error reported as a validation error; it must become a 500, not a 400")
	}
}

// TestShortenClearsCachedNotFound covers someone requesting a key before it
// exists (a scanner, or a typo that happens to match a future key). The
// cached "not found" must not hide the link once it's created.
func TestShortenClearsCachedNotFound(t *testing.T) {
	cache := newFakeCache()
	svc := newService(newFakeRepo(1), cache)

	if _, _, err := svc.Resolve(t.Context(), "1"); !errors.Is(err, urls.ErrNotFound) {
		t.Fatalf("before creation: err = %v, want ErrNotFound", err)
	}
	if _, status, _ := svc.Resolve(t.Context(), "1"); status != urls.CacheHit {
		t.Fatalf("second lookup status = %q, want the cached not-found to be a HIT", status)
	}

	created, _, err := svc.Shorten(t.Context(), "https://example.com/new")
	if err != nil || created.Key != "1" {
		t.Fatalf("Shorten = %+v, %v; want key 1", created, err)
	}
	u, _, err := svc.Resolve(t.Context(), "1")
	if err != nil || u.LongURL != "https://example.com/new" {
		t.Errorf("after creation: Resolve = %+v, %v; want the new link", u, err)
	}
}

// ---- Resolve ----

func TestResolveWithoutCache(t *testing.T) {
	repo := newFakeRepo(62)
	svc := newService(repo, nil)
	created, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err != nil {
		t.Fatal(err)
	}

	got, status, err := svc.Resolve(t.Context(), created.Key)
	if err != nil || got.LongURL != "https://example.com" || status != urls.CacheBypass {
		t.Fatalf("Resolve(%q) = %+v, %q, %v; want the link, BYPASS", created.Key, got, status, err)
	}
	if _, _, err := svc.Resolve(t.Context(), "zzz"); !errors.Is(err, urls.ErrNotFound) {
		t.Errorf("unknown key: err = %v, want ErrNotFound", err)
	}
}

func TestResolveMissThenHit(t *testing.T) {
	repo := newFakeRepo(1)
	cache := newFakeCache()
	svc := newService(repo, cache)
	created, _, err := svc.Shorten(t.Context(), "https://example.com/cached")
	if err != nil {
		t.Fatal(err)
	}

	for i, want := range []urls.CacheStatus{urls.CacheMiss, urls.CacheHit, urls.CacheHit} {
		u, status, err := svc.Resolve(t.Context(), created.Key)
		if err != nil || u.LongURL != "https://example.com/cached" || u.ID != created.ID {
			t.Fatalf("lookup %d = %+v, %v; want the link", i+1, u, err)
		}
		if status != want {
			t.Errorf("lookup %d status = %q, want %q", i+1, status, want)
		}
	}
	if n := repo.count("FindByKey"); n != 1 {
		t.Errorf("Postgres queried %d times for 3 lookups, want 1", n)
	}
}

func TestResolveCachesNotFound(t *testing.T) {
	repo := newFakeRepo(1)
	svc := newService(repo, newFakeCache())

	for i, want := range []urls.CacheStatus{urls.CacheMiss, urls.CacheHit, urls.CacheHit} {
		_, status, err := svc.Resolve(t.Context(), "nope")
		if !errors.Is(err, urls.ErrNotFound) || status != want {
			t.Errorf("lookup %d = %q, %v; want %q, ErrNotFound", i+1, status, err, want)
		}
	}
	if n := repo.count("FindByKey"); n != 1 {
		t.Errorf("Postgres queried %d times for 3 lookups of a missing key, want 1", n)
	}
}

func TestResolveFallsBackWhenCacheFails(t *testing.T) {
	repo := newFakeRepo(1)
	cache := newFakeCache()
	svc := newService(repo, cache)
	created, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err != nil {
		t.Fatal(err)
	}

	cache.failGet = errors.New("redis: connection refused")
	u, status, err := svc.Resolve(t.Context(), created.Key)
	if err != nil || u.LongURL != "https://example.com" {
		t.Fatalf("Resolve = %+v, %v; want the link from Postgres", u, err)
	}
	if status != urls.CacheBypass {
		t.Errorf("status = %q, want BYPASS", status)
	}
	if n := cache.count("Set"); n != 0 {
		t.Errorf("wrote to a failing cache %d times, want 0", n)
	}
}

func TestResolveRejectsImpossibleKeysWithoutLookups(t *testing.T) {
	repo := newFakeRepo(1)
	cache := newFakeCache()
	svc := newService(repo, cache)
	for _, key := range []string{"", "wp-login.php", "favicon.ico", "abc123def456", "a b"} {
		_, status, err := svc.Resolve(t.Context(), key)
		if !errors.Is(err, urls.ErrNotFound) || status != "" {
			t.Errorf("Resolve(%q) = %q, %v; want no status, ErrNotFound", key, status, err)
		}
	}
	if n := repo.count("FindByKey") + cache.count("Get"); n != 0 {
		t.Errorf("made %d lookups, want 0", n)
	}
}

// TestResolveCollapsesConcurrentLoads sends 50 simultaneous requests for an
// uncached link and checks that Postgres sees exactly one query.
//
// It runs inside a synctest bubble: synctest.Wait returns once every
// goroutine in the bubble is blocked, which here means all 50 requests have
// joined the single in-flight query. No sleeps, no timing luck.
func TestResolveCollapsesConcurrentLoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := newFakeRepo(1)
		repo.store(urls.URL{ID: 1, Key: "1", LongURL: "https://example.com/hot"})
		repo.release = make(chan struct{}) // hold the query open
		svc := newService(repo, newFakeCache())

		const n = 50
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				u, status, err := svc.Resolve(t.Context(), "1")
				if err != nil || u.LongURL != "https://example.com/hot" || status != urls.CacheMiss {
					t.Errorf("Resolve = %+v, %q, %v; want the link, MISS", u, status, err)
				}
			})
		}
		synctest.Wait()     // all 50 are blocked: one in the query, the rest waiting on it
		close(repo.release) // let the query finish
		wg.Wait()

		if got := repo.count("FindByKey"); got != 1 {
			t.Errorf("Postgres queried %d times for %d simultaneous lookups, want 1", got, n)
		}
	})
}
