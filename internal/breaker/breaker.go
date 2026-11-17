// Package breaker is a minimal circuit breaker for a dependency the service
// can run without, like Redis.
//
// Without a breaker, every request keeps trying a dead or hung dependency and
// waits out its timeout. With one, a few consecutive failures "open" the
// breaker and callers skip the dependency entirely until a cooldown passes:
//
//	closed ──(Threshold consecutive failures)──▶ open
//	open ──(Cooldown passes)──▶ calls go through again (half-open)
//	half-open ──(first success)──▶ closed
//	half-open ──(first failure)──▶ open for another Cooldown
package breaker

import (
	"sync"
	"time"
)

// Breaker tracks consecutive failures of a dependency. It is safe for
// concurrent use.
type Breaker struct {
	threshold int
	cooldown  time.Duration
	onChange  func(open bool)
	now       func() time.Time // replaced in tests

	mu        sync.Mutex
	failures  int       // consecutive failures, capped at threshold
	openUntil time.Time // Allow returns false until then
}

// New returns a closed breaker that opens after threshold consecutive
// failures and stays open for cooldown. onChange, if not nil, is called
// with true when the breaker opens and false when it closes again; it is
// where callers log outages and recoveries, once each.
func New(threshold int, cooldown time.Duration, onChange func(open bool)) *Breaker {
	if threshold < 1 {
		threshold = 1
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, onChange: onChange, now: time.Now}
}

// Allow reports whether a call should be attempted now.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.now().Before(b.openUntil)
}

// Success records a call that worked, closing the breaker.
func (b *Breaker) Success() {
	b.mu.Lock()
	wasOpen := b.failures >= b.threshold
	b.failures = 0
	b.openUntil = time.Time{}
	b.mu.Unlock()

	if wasOpen && b.onChange != nil {
		b.onChange(false)
	}
}

// Failure records a call that failed. Reaching the threshold opens the
// breaker; a failure while already at the threshold (a failed half-open
// call) reopens it for another cooldown.
func (b *Breaker) Failure() {
	b.mu.Lock()
	opened := false
	if b.failures < b.threshold {
		b.failures++
		opened = b.failures == b.threshold
	}
	if b.failures == b.threshold {
		b.openUntil = b.now().Add(b.cooldown)
	}
	b.mu.Unlock()

	// Called outside the lock, so a slow logger never holds up other callers.
	if opened && b.onChange != nil {
		b.onChange(true)
	}
}
