package breaker

import (
	"sync"
	"testing"
	"time"
)

// newTestBreaker returns a breaker on a fake clock, the clock's advance
// function, and a log of onChange calls.
func newTestBreaker(threshold int, cooldown time.Duration) (*Breaker, func(time.Duration), *[]bool) {
	var changes []bool
	b := New(threshold, cooldown, func(open bool) { changes = append(changes, open) })
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	return b, func(d time.Duration) { now = now.Add(d) }, &changes
}

func TestOpensAfterThresholdFailures(t *testing.T) {
	b, _, changes := newTestBreaker(3, 5*time.Second)

	b.Failure()
	b.Failure()
	if !b.Allow() {
		t.Fatal("open after 2 failures, want closed until the 3rd")
	}
	b.Failure()
	if b.Allow() {
		t.Fatal("still allowing calls after 3 consecutive failures")
	}
	if len(*changes) != 1 || (*changes)[0] != true {
		t.Errorf("onChange calls = %v, want [true]", *changes)
	}
}

func TestSuccessResetsTheCount(t *testing.T) {
	b, _, _ := newTestBreaker(3, 5*time.Second)
	b.Failure()
	b.Failure()
	b.Success() // failures must be consecutive
	b.Failure()
	b.Failure()
	if !b.Allow() {
		t.Error("opened on non-consecutive failures")
	}
}

func TestHalfOpenSuccessCloses(t *testing.T) {
	b, advance, changes := newTestBreaker(3, 5*time.Second)
	for range 3 {
		b.Failure()
	}

	advance(4 * time.Second)
	if b.Allow() {
		t.Fatal("allowed calls before the cooldown ended")
	}
	advance(time.Second)
	if !b.Allow() {
		t.Fatal("still open after the cooldown")
	}
	b.Success()
	if !b.Allow() {
		t.Error("not closed after a successful trial call")
	}
	if got := *changes; len(got) != 2 || got[0] != true || got[1] != false {
		t.Errorf("onChange calls = %v, want [true false]", got)
	}
}

func TestHalfOpenFailureReopens(t *testing.T) {
	b, advance, changes := newTestBreaker(3, 5*time.Second)
	for range 3 {
		b.Failure()
	}
	advance(5 * time.Second)

	b.Failure() // the trial call failed: one failure is enough to reopen
	if b.Allow() {
		t.Fatal("not reopened after a failed trial call")
	}
	advance(5 * time.Second)
	if !b.Allow() {
		t.Error("not half-open again after the second cooldown")
	}
	if len(*changes) != 1 {
		t.Errorf("onChange calls = %v; reopening must not report a new outage", *changes)
	}
}

func TestSuccessWhileClosedDoesNotReport(t *testing.T) {
	b, _, changes := newTestBreaker(3, time.Second)
	b.Success()
	b.Failure()
	b.Success()
	if len(*changes) != 0 {
		t.Errorf("onChange calls = %v, want none", *changes)
	}
}

func TestConcurrentUse(t *testing.T) {
	b := New(5, time.Millisecond, nil)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 1000 {
				if b.Allow() && i%2 == 0 {
					b.Success()
				} else {
					b.Failure()
				}
			}
		})
	}
	wg.Wait() // run with -race: the point is that this doesn't report anything
}
