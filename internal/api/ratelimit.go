package api

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHourlyWindow is the default sliding window for per-profile hourly write quotas.
	DefaultHourlyWindow = time.Hour
	// DefaultBurstWindow is the default sliding window for per-profile burst write limits.
	DefaultBurstWindow = time.Minute

	// ThrottleReasonHourlyQuota indicates rejection due to the hourly write quota.
	ThrottleReasonHourlyQuota = "hourly_quota"
	// ThrottleReasonBurstLimit indicates rejection due to the burst rate limit.
	ThrottleReasonBurstLimit = "burst_limit"

	// UnattributedProfile is used when a write has no agent tag, author profile, or caller header.
	UnattributedProfile = "unattributed"

	agentTagPrefix = "agent:"
)

// WriteRateLimitConfig configures per-profile sliding-window write rate limiting
// for POST /memories.
type WriteRateLimitConfig struct {
	// HourlyLimit is the default max writes per agent profile in HourlyWindow.
	// 0 disables the default hourly limit.
	HourlyLimit int
	// ProfileHourlyLimits provides optional per-profile hourly overrides.
	// Keys are normalized to lowercase trimmed strings. A positive value sets
	// the cap for that profile; 0 disables the hourly limit for that profile.
	ProfileHourlyLimits map[string]int
	// BurstLimit is the max writes per agent profile in BurstWindow.
	// 0 disables burst limiting.
	BurstLimit int
	// BurstWindow is the sliding window for burst limiting.
	// Defaults to 1 minute when BurstLimit > 0 and BurstWindow <= 0.
	BurstWindow time.Duration
	// HourlyWindow is the sliding window for hourly quotas.
	// Defaults to 1 hour when <= 0.
	HourlyWindow time.Duration
	// Now is an optional clock override for deterministic unit tests (defaults to time.Now).
	Now func() time.Time
}

// ProfileThrottleStats tracks throttled write counters for a single agent profile.
type ProfileThrottleStats struct {
	Total       int64 `json:"total"`
	HourlyQuota int64 `json:"hourly_quota"`
	BurstLimit  int64 `json:"burst_limit"`
}

// ThrottleStats snapshots aggregate and per-profile write throttle counters.
type ThrottleStats struct {
	Total       int64                           `json:"total"`
	HourlyQuota int64                           `json:"hourly_quota"`
	BurstLimit  int64                           `json:"burst_limit"`
	ByProfile   map[string]ProfileThrottleStats `json:"by_profile"`
}

// RateLimitResult describes the decision returned by WriteLimiter.Allow.
type RateLimitResult struct {
	Allowed           bool
	Profile           string
	Reason            string
	Limit             int
	Remaining         int
	ResetUnix         int64
	RetryAfterSeconds int
}

type profileWindowState struct {
	hourly []time.Time
	burst  []time.Time
}

// WriteLimiter enforces thread-safe per-profile sliding-window hourly quotas
// and burst rate limits for memory writes.
type WriteLimiter struct {
	enabled             bool
	hourlyLimit         int
	profileHourlyLimits map[string]int
	burstLimit          int
	hourlyWindow        time.Duration
	burstWindow         time.Duration
	now                 func() time.Time

	mu          sync.Mutex
	buckets     map[string]*profileWindowState
	total       int64
	hourlyQuota int64
	burstCount  int64
	byProfile   map[string]ProfileThrottleStats
}

// NewWriteLimiter constructs a WriteLimiter from cfg. When HourlyLimit <= 0,
// BurstLimit <= 0, and ProfileHourlyLimits has no positive entries, the limiter
// is disabled and allows all writes.
func NewWriteLimiter(cfg WriteRateLimitConfig) *WriteLimiter {
	hourlyLimit := cfg.HourlyLimit
	if hourlyLimit < 0 {
		hourlyLimit = 0
	}
	burstLimit := cfg.BurstLimit
	if burstLimit < 0 {
		burstLimit = 0
	}

	var overrides map[string]int
	hasPositiveOverride := false
	if len(cfg.ProfileHourlyLimits) > 0 {
		overrides = make(map[string]int, len(cfg.ProfileHourlyLimits))
		for rawKey, rawLimit := range cfg.ProfileHourlyLimits {
			key := normalizeProfile(rawKey)
			if key == "" {
				continue
			}
			limit := rawLimit
			if limit < 0 {
				limit = 0
			}
			overrides[key] = limit
			if limit > 0 {
				hasPositiveOverride = true
			}
		}
	}

	hourlyWindow := cfg.HourlyWindow
	if hourlyWindow <= 0 {
		hourlyWindow = DefaultHourlyWindow
	}
	burstWindow := cfg.BurstWindow
	if burstWindow <= 0 {
		burstWindow = DefaultBurstWindow
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	enabled := hourlyLimit > 0 || burstLimit > 0 || hasPositiveOverride

	return &WriteLimiter{
		enabled:             enabled,
		hourlyLimit:         hourlyLimit,
		profileHourlyLimits: overrides,
		burstLimit:          burstLimit,
		hourlyWindow:        hourlyWindow,
		burstWindow:         burstWindow,
		now:                 nowFn,
		buckets:             make(map[string]*profileWindowState),
		byProfile:           make(map[string]ProfileThrottleStats),
	}
}

// Enabled reports whether any rate limit or quota is active.
func (l *WriteLimiter) Enabled() bool {
	return l != nil && l.enabled
}

// Allow checks both burst and hourly sliding windows for profile. If either
// limit would be exceeded, the write is rejected without consuming quota,
// throttle counters are incremented, and RetryAfterSeconds is set to the
// ceiling of the longest required wait (minimum 1 second).
func (l *WriteLimiter) Allow(profile string) RateLimitResult {
	norm := normalizeProfile(profile)
	if norm == "" {
		norm = UnattributedProfile
	}
	if !l.Enabled() {
		return RateLimitResult{Allowed: true, Profile: norm}
	}

	hourlyCap := l.hourlyLimitFor(norm)
	burstCap := l.burstLimit
	if hourlyCap <= 0 && burstCap <= 0 {
		return RateLimitResult{Allowed: true, Profile: norm}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	bucket := l.buckets[norm]
	if bucket == nil {
		bucket = &profileWindowState{}
		l.buckets[norm] = bucket
	}

	if hourlyCap > 0 {
		bucket.hourly = pruneExpired(bucket.hourly, now, l.hourlyWindow)
	} else {
		bucket.hourly = nil
	}
	if burstCap > 0 {
		bucket.burst = pruneExpired(bucket.burst, now, l.burstWindow)
	} else {
		bucket.burst = nil
	}

	hourlyBlocked := hourlyCap > 0 && len(bucket.hourly) >= hourlyCap
	burstBlocked := burstCap > 0 && len(bucket.burst) >= burstCap

	if hourlyBlocked || burstBlocked {
		var (
			reason string
			limit  int
			wait   time.Duration
		)

		var hourlyWait, burstWait time.Duration
		if hourlyBlocked {
			blockingTS := bucket.hourly[len(bucket.hourly)-hourlyCap]
			hourlyWait = l.hourlyWindow - now.Sub(blockingTS)
		}
		if burstBlocked {
			blockingTS := bucket.burst[len(bucket.burst)-burstCap]
			burstWait = l.burstWindow - now.Sub(blockingTS)
		}

		switch {
		case hourlyBlocked && burstBlocked:
			if hourlyWait >= burstWait {
				reason = ThrottleReasonHourlyQuota
				limit = hourlyCap
				wait = hourlyWait
			} else {
				reason = ThrottleReasonBurstLimit
				limit = burstCap
				wait = burstWait
			}
		case hourlyBlocked:
			reason = ThrottleReasonHourlyQuota
			limit = hourlyCap
			wait = hourlyWait
		default:
			reason = ThrottleReasonBurstLimit
			limit = burstCap
			wait = burstWait
		}

		retryAfter := ceilDurationSeconds(wait)
		resetUnix := now.Add(time.Duration(retryAfter) * time.Second).Unix()

		l.total++
		ps := l.byProfile[norm]
		ps.Total++
		if reason == ThrottleReasonHourlyQuota {
			l.hourlyQuota++
			ps.HourlyQuota++
		} else {
			l.burstCount++
			ps.BurstLimit++
		}
		l.byProfile[norm] = ps

		return RateLimitResult{
			Allowed:           false,
			Profile:           norm,
			Reason:            reason,
			Limit:             limit,
			Remaining:         0,
			ResetUnix:         resetUnix,
			RetryAfterSeconds: retryAfter,
		}
	}

	if hourlyCap > 0 {
		bucket.hourly = append(bucket.hourly, now)
	}
	if burstCap > 0 {
		bucket.burst = append(bucket.burst, now)
	}

	return RateLimitResult{
		Allowed: true,
		Profile: norm,
	}
}

// Stats returns a thread-safe snapshot of throttle counters.
func (l *WriteLimiter) Stats() ThrottleStats {
	if l == nil {
		return ThrottleStats{ByProfile: make(map[string]ProfileThrottleStats)}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	byProfile := make(map[string]ProfileThrottleStats, len(l.byProfile))
	for k, v := range l.byProfile {
		byProfile[k] = v
	}
	return ThrottleStats{
		Total:       l.total,
		HourlyQuota: l.hourlyQuota,
		BurstLimit:  l.burstCount,
		ByProfile:   byProfile,
	}
}

func (l *WriteLimiter) hourlyLimitFor(profile string) int {
	if l.profileHourlyLimits != nil {
		if override, ok := l.profileHourlyLimits[profile]; ok {
			return override
		}
	}
	return l.hourlyLimit
}

// ExtractAgentProfile determines the rate-limiting profile for POST /memories:
//  1. First tag in tags with case-insensitive prefix "agent:" and non-empty suffix.
//  2. Fallback: authorProfile.
//  3. Fallback: X-Holt-Caller header.
//  4. Fallback: "unattributed".
func ExtractAgentProfile(tags []string, authorProfile string, r *http.Request) string {
	for _, rawTag := range tags {
		tag := strings.TrimSpace(rawTag)
		if len(tag) >= len(agentTagPrefix) && strings.EqualFold(tag[:len(agentTagPrefix)], agentTagPrefix) {
			suffix := normalizeProfile(tag[len(agentTagPrefix):])
			if suffix != "" {
				return suffix
			}
		}
	}
	if author := normalizeProfile(authorProfile); author != "" {
		return author
	}
	if r != nil {
		if caller := normalizeProfile(r.Header.Get("X-Holt-Caller")); caller != "" {
			return caller
		}
	}
	return UnattributedProfile
}

func normalizeProfile(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func pruneExpired(timestamps []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	keep := 0
	for i, ts := range timestamps {
		if ts.After(cutoff) {
			keep = i
			break
		}
		keep = len(timestamps)
	}
	if keep == 0 {
		return timestamps
	}
	if keep >= len(timestamps) {
		return timestamps[:0]
	}
	remaining := copy(timestamps, timestamps[keep:])
	return timestamps[:remaining]
}

func ceilDurationSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	secs := int(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		return 1
	}
	return secs
}
