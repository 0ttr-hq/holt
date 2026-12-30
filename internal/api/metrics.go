package api

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const defaultLatencyBufferCapacity = 1024

// QueryLatencyMetrics reports query duration percentiles in milliseconds.
type QueryLatencyMetrics struct {
	P50         float64 `json:"p50"`
	P95         float64 `json:"p95"`
	SampleCount int     `json:"sample_count"`
}

// ThrottleMetrics reports counts of throttled write requests.
type ThrottleMetrics struct {
	Total     int64            `json:"total"`
	Hourly    int64            `json:"hourly"`
	Burst     int64            `json:"burst"`
	ByProfile map[string]int64 `json:"by_profile"`
}

// MetricsResponse is returned by GET /metrics.
type MetricsResponse struct {
	Status          string              `json:"status"`
	ActiveCount     int                 `json:"active_count"`
	FTS5Count       int                 `json:"fts5_count"`
	VectorCount     int                 `json:"vector_count"`
	FTSVectorDrift  int                 `json:"fts_vector_drift"`
	QueryLatencyMS  QueryLatencyMetrics `json:"query_latency_ms"`
	ThrottledWrites ThrottleMetrics     `json:"throttled_writes"`
}

// WithThrottleStatsFunc configures an external callback supplying live throttle
// counters for GET /metrics. When set, its return value is used instead of the
// server's internal throttle counters.
func WithThrottleStatsFunc(fn func() ThrottleMetrics) Option {
	return func(cfg *serverConfig) {
		cfg.throttleStatsFn = fn
	}
}

type latencyTracker struct {
	mu      sync.Mutex
	samples []time.Duration
	cap     int
	next    int
	count   int
}

func newLatencyTracker(capacity int) *latencyTracker {
	if capacity <= 0 {
		capacity = defaultLatencyBufferCapacity
	}
	return &latencyTracker{
		samples: make([]time.Duration, capacity),
		cap:     capacity,
	}
}

func (lt *latencyTracker) Record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()

	lt.samples[lt.next] = d
	lt.next = (lt.next + 1) % lt.cap
	if lt.count < lt.cap {
		lt.count++
	}
}

func (lt *latencyTracker) Snapshot() QueryLatencyMetrics {
	lt.mu.Lock()
	n := lt.count
	if n == 0 {
		lt.mu.Unlock()
		return QueryLatencyMetrics{}
	}
	cp := make([]time.Duration, n)
	copy(cp, lt.samples[:n])
	lt.mu.Unlock()

	slices.Sort(cp)

	return QueryLatencyMetrics{
		P50:         durationToRoundedMS(nearestRank(cp, 50)),
		P95:         durationToRoundedMS(nearestRank(cp, 95)),
		SampleCount: n,
	}
}

// nearestRank returns the p-th percentile (1..100) from a non-empty sorted slice
// using the nearest-rank method: rank = ceil(p/100 * N).
func nearestRank(sorted []time.Duration, p int) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := (p*n+99)/100 - 1
	if idx < 0 {
		idx = 0
	} else if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func durationToRoundedMS(d time.Duration) float64 {
	ms := float64(d) / float64(time.Millisecond)
	return math.Round(ms*1000) / 1000
}

type throttleTracker struct {
	mu        sync.Mutex
	total     int64
	hourly    int64
	burst     int64
	byProfile map[string]int64
}

func newThrottleTracker() *throttleTracker {
	return &throttleTracker{
		byProfile: make(map[string]int64),
	}
}

func (tt *throttleTracker) Record(profile, reason string) {
	prof := strings.TrimSpace(profile)
	if prof == "" {
		prof = "unattributed"
	}

	tt.mu.Lock()
	defer tt.mu.Unlock()

	tt.total++
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "hourly_quota", "hourly":
		tt.hourly++
	case "burst_rate", "burst_limit", "burst":
		tt.burst++
	}
	tt.byProfile[prof]++
}

func (tt *throttleTracker) Snapshot() ThrottleMetrics {
	tt.mu.Lock()
	defer tt.mu.Unlock()

	byProfile := make(map[string]int64, len(tt.byProfile))
	for k, v := range tt.byProfile {
		byProfile[k] = v
	}
	return ThrottleMetrics{
		Total:     tt.total,
		Hourly:    tt.hourly,
		Burst:     tt.burst,
		ByProfile: byProfile,
	}
}

// RecordThrottledWrite records a throttled write event for metrics reporting.
func (s *Server) RecordThrottledWrite(profile, reason string) {
	s.throttles.Record(profile, reason)
}

func (s *Server) throttleMetrics() ThrottleMetrics {
	if s.throttleStatsFn != nil {
		m := s.throttleStatsFn()
		byProfile := make(map[string]int64, len(m.ByProfile))
		for k, v := range m.ByProfile {
			byProfile[k] = v
		}
		m.ByProfile = byProfile
		return m
	}
	return s.throttles.Snapshot()
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.IndexStats(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, MetricsResponse{
		Status:          "ok",
		ActiveCount:     stats.ActiveCount,
		FTS5Count:       stats.FTS5Count,
		VectorCount:     stats.VectorCount,
		FTSVectorDrift:  stats.FTSVectorDrift,
		QueryLatencyMS:  s.latency.Snapshot(),
		ThrottledWrites: s.throttleMetrics(),
	})
}
