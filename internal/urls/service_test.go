package urls_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cakash691/url-shortener/internal/urls"
)

// fakeRepo is an in-memory Repository for testing the service's logic
// without a database.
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
	defer f.mu.Unlock()
	f.calls["FindByKey"]++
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

func TestShortenCreatesBase62Key(t *testing.T) {
	repo := newFakeRepo(11157) // the ByteByteGo example id
	svc := urls.NewService(repo, "short.test")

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
	svc := urls.NewService(repo, "short.test")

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
	if n := repo.calls["NextID"]; n != 1 {
		t.Errorf("NextID called %d times, want 1 (no id wasted on a known URL)", n)
	}
}

func TestShortenTrimsWhitespace(t *testing.T) {
	svc := urls.NewService(newFakeRepo(1), "short.test")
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
	svc := urls.NewService(repo, "short.test")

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
			svc := urls.NewService(repo, "short.test")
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
	svc := urls.NewService(repo, "short.test")

	_, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err == nil || !strings.Contains(err.Error(), "sequence unavailable") {
		t.Fatalf("err = %v, want the storage error", err)
	}
	var verr *urls.ValidationError
	if errors.As(err, &verr) {
		t.Error("storage error reported as a validation error; it must become a 500, not a 400")
	}
}

func TestResolve(t *testing.T) {
	repo := newFakeRepo(62)
	svc := urls.NewService(repo, "short.test")
	created, _, err := svc.Shorten(t.Context(), "https://example.com")
	if err != nil {
		t.Fatal(err)
	}

	got, err := svc.Resolve(t.Context(), created.Key)
	if err != nil || got.LongURL != "https://example.com" {
		t.Fatalf("Resolve(%q) = %+v, %v", created.Key, got, err)
	}

	if _, err := svc.Resolve(t.Context(), "zzz"); !errors.Is(err, urls.ErrNotFound) {
		t.Errorf("unknown key: err = %v, want ErrNotFound", err)
	}
}

func TestResolveRejectsImpossibleKeysWithoutQuery(t *testing.T) {
	repo := newFakeRepo(1)
	svc := urls.NewService(repo, "short.test")
	for _, key := range []string{"", "wp-login.php", "favicon.ico", "abc123def456", "a b"} {
		if _, err := svc.Resolve(t.Context(), key); !errors.Is(err, urls.ErrNotFound) {
			t.Errorf("Resolve(%q) err = %v, want ErrNotFound", key, err)
		}
	}
	if n := repo.calls["FindByKey"]; n != 0 {
		t.Errorf("FindByKey called %d times, want 0", n)
	}
}
