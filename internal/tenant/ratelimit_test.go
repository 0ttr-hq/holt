package tenant

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLimiterBurstRefillAndIsolation(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	limiter := NewLimiterWithClock(clock)

	// 60 RPM = 1 token/sec, burst 3.
	r1 := limiter.Allow("tenant-a", 60, 3)
	if !r1.Allowed || r1.Limit != 60 || r1.Remaining != 2 || r1.RetryAfter != 0 {
		t.Fatalf("r1 unexpected: %+v", r1)
	}
	r2 := limiter.Allow("tenant-a", 60, 3)
	if !r2.Allowed || r2.Remaining != 1 {
		t.Fatalf("r2 unexpected: %+v", r2)
	}
	r3 := limiter.Allow("tenant-a", 60, 3)
	if !r3.Allowed || r3.Remaining != 0 {
		t.Fatalf("r3 unexpected: %+v", r3)
	}

	// 4th immediate request is rejected.
	r4 := limiter.Allow("tenant-a", 60, 3)
	if r4.Allowed || r4.Limit != 60 || r4.Remaining != 0 || r4.RetryAfter <= 0 || r4.ResetUnix <= now.Unix() {
		t.Fatalf("r4 expected rejection, got: %+v", r4)
	}

	// Tenant B is completely isolated from Tenant A.
	rb := limiter.Allow("tenant-b", 60, 3)
	if !rb.Allowed || rb.Remaining != 2 {
		t.Fatalf("tenant-b should not be affected by tenant-a: %+v", rb)
	}

	// Advance 500ms: only 0.5 tokens refilled -> still rejected.
	advance(500 * time.Millisecond)
	r5 := limiter.Allow("tenant-a", 60, 3)
	if r5.Allowed {
		t.Fatalf("expected still rejected after 500ms, got: %+v", r5)
	}

	// Advance another 500ms (total 1s): 1 token refilled -> allowed.
	advance(500 * time.Millisecond)
	r6 := limiter.Allow("tenant-a", 60, 3)
	if !r6.Allowed || r6.Remaining != 0 {
		t.Fatalf("expected allowed after 1s refill, got: %+v", r6)
	}

	// Advance 10s: capped at burst capacity (3), consuming 1 leaves 2.
	advance(10 * time.Second)
	r7 := limiter.Allow("tenant-a", 60, 3)
	if !r7.Allowed || r7.Remaining != 2 {
		t.Fatalf("expected capped burst remaining=2, got: %+v", r7)
	}

	// Remove resets bucket state.
	limiter.Remove("tenant-a")
	r8 := limiter.Allow("tenant-a", 60, 5)
	if !r8.Allowed || r8.Remaining != 4 {
		t.Fatalf("expected fresh bucket after Remove, got: %+v", r8)
	}

	// rpm <= 0 disables rate limiting.
	rUnlimited := limiter.Allow("tenant-u", 0, 0)
	if !rUnlimited.Allowed || rUnlimited.Limit != 0 {
		t.Fatalf("expected unlimited when rpm=0, got: %+v", rUnlimited)
	}
}

func TestLimiterConcurrentSafety(t *testing.T) {
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	limiter := NewLimiterWithClock(func() time.Time { return fixed })

	const (
		burst   = 10
		workers = 40
	)
	var allowedCount atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if limiter.Allow("concurrent-t", 60, burst).Allowed {
				allowedCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := allowedCount.Load(); got != burst {
		t.Fatalf("concurrent allowed=%d want exactly %d", got, burst)
	}
}
