package tenant

import (
	"math"
	"sync"
	"time"
)

// RateLimitResult reports the outcome and header metadata for a single rate-limit check.
type RateLimitResult struct {
	Allowed    bool
	Limit      int
	Remaining  int
	ResetUnix  int64
	RetryAfter time.Duration
}

type tokenBucket struct {
	tokens     float64
	lastRefill time.Time
}

// Limiter implements a thread-safe per-tenant token bucket rate limiter.
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	now     func() time.Time
}

// NewLimiter creates a Limiter backed by the system wall clock.
func NewLimiter() *Limiter {
	return NewLimiterWithClock(time.Now)
}

// NewLimiterWithClock creates a Limiter using a custom clock function (useful in tests).
func NewLimiterWithClock(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		buckets: make(map[string]*tokenBucket),
		now:     now,
	}
}

// Allow consumes one token from tenantID's bucket configured at rpm requests per minute
// with the given burst capacity. If rpm <= 0, rate limiting is bypassed for the tenant.
func (l *Limiter) Allow(tenantID string, rpm, burst int) RateLimitResult {
	now := l.now()
	if rpm <= 0 {
		return RateLimitResult{
			Allowed:    true,
			Limit:      0,
			Remaining:  0,
			ResetUnix:  now.Unix(),
			RetryAfter: 0,
		}
	}
	if burst <= 0 {
		burst = 1
	}

	rate := float64(rpm) / 60.0
	capacity := float64(burst)

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[tenantID]
	if !ok {
		b = &tokenBucket{
			tokens:     capacity,
			lastRefill: now,
		}
		l.buckets[tenantID] = b
	} else {
		elapsed := now.Sub(b.lastRefill).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * rate
			b.lastRefill = now
		}
		if b.tokens > capacity {
			b.tokens = capacity
		}
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		remaining := int(math.Floor(b.tokens))
		if remaining < 0 {
			remaining = 0
		}
		missing := capacity - b.tokens
		resetUnix := now.Unix()
		if missing > 0 {
			resetUnix += int64(math.Ceil(missing / rate))
		}
		return RateLimitResult{
			Allowed:    true,
			Limit:      rpm,
			Remaining:  remaining,
			ResetUnix:  resetUnix,
			RetryAfter: 0,
		}
	}

	needed := 1.0 - b.tokens
	waitSecs := needed / rate
	retryAfter := time.Duration(math.Ceil(waitSecs * float64(time.Second)))
	if retryAfter < time.Millisecond {
		retryAfter = time.Millisecond
	}
	resetUnix := now.Unix() + int64(math.Ceil(waitSecs))
	if resetUnix <= now.Unix() {
		resetUnix = now.Unix() + 1
	}

	return RateLimitResult{
		Allowed:    false,
		Limit:      rpm,
		Remaining:  0,
		ResetUnix:  resetUnix,
		RetryAfter: retryAfter,
	}
}

// Remove deletes any tracked rate-limit state for tenantID.
func (l *Limiter) Remove(tenantID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, tenantID)
}
