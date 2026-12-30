package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newRateLimitedTestServer(t *testing.T, opts ...Option) (*httptest.Server, *Server, *bytes.Buffer) {
	t.Helper()
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := NewServer(st, testToken, logger, opts...)
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(func() {
		httpSrv.Close()
		_ = st.Close()
	})
	return httpSrv, srv, &logBuf
}

func doAuthedJSON(t *testing.T, baseURL, method, path string, body any, headers map[string]string) (int, map[string]any, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, baseURL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		t.Fatalf("decode JSON (%d %s): %v; body=%s", resp.StatusCode, path, err, string(rawResp))
	}
	return resp.StatusCode, decoded, resp.Header
}

func TestWriteLimiterDisabledByDefault(t *testing.T) {
	limiter := NewWriteLimiter(WriteRateLimitConfig{})
	if limiter.Enabled() {
		t.Fatalf("expected zero WriteRateLimitConfig to disable limiter")
	}
	for i := 0; i < 50; i++ {
		res := limiter.Allow("alpha")
		if !res.Allowed {
			t.Fatalf("write %d rejected by disabled limiter: %+v", i, res)
		}
	}
	stats := limiter.Stats()
	if stats.Total != 0 || stats.HourlyQuota != 0 || stats.BurstLimit != 0 {
		t.Fatalf("unexpected stats on disabled limiter: %+v", stats)
	}
	if stats.ByProfile == nil || len(stats.ByProfile) != 0 {
		t.Fatalf("expected non-nil empty ByProfile map, got %#v", stats.ByProfile)
	}
}

func TestWriteLimiterHourlyQuotaRetryAfterAndRecovery(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	limiter := NewWriteLimiter(WriteRateLimitConfig{
		HourlyLimit: 2,
		Now:         clk.Now,
	})

	if res := limiter.Allow("Alpha"); !res.Allowed || res.Profile != "alpha" {
		t.Fatalf("1st write expected allowed for alpha, got %+v", res)
	}
	clk.Advance(10 * time.Second)
	if res := limiter.Allow("alpha"); !res.Allowed {
		t.Fatalf("2nd write expected allowed, got %+v", res)
	}

	// 3rd write at t=+10s should be rejected; oldest write expires at t=+3600s -> wait 3590s.
	res := limiter.Allow("alpha")
	if res.Allowed {
		t.Fatalf("3rd write expected rejected")
	}
	if res.Reason != ThrottleReasonHourlyQuota {
		t.Fatalf("reason=%q want %q", res.Reason, ThrottleReasonHourlyQuota)
	}
	if res.Limit != 2 || res.Remaining != 0 {
		t.Fatalf("limit/remaining=%d/%d want 2/0", res.Limit, res.Remaining)
	}
	if res.RetryAfterSeconds != 3590 {
		t.Fatalf("retry_after_seconds=%d want 3590", res.RetryAfterSeconds)
	}
	wantReset := clk.Now().Add(3590 * time.Second).Unix()
	if res.ResetUnix != wantReset {
		t.Fatalf("reset_unix=%d want %d", res.ResetUnix, wantReset)
	}

	// Advance to fractional wait of 250ms before oldest expires; ceiling must be 1s.
	clk.Advance(3589*time.Second + 750*time.Millisecond)
	res = limiter.Allow("alpha")
	if res.Allowed {
		t.Fatalf("write before expiry expected rejected")
	}
	if res.RetryAfterSeconds != 1 {
		t.Fatalf("retry_after_seconds=%d want 1 for 250ms remaining", res.RetryAfterSeconds)
	}

	// Advance past oldest write's 1h expiry (still 9.75s before 2nd write expires).
	// Because rejected writes MUST NOT consume quota, exactly 1 write is allowed now.
	clk.Advance(250 * time.Millisecond)
	if res := limiter.Allow("alpha"); !res.Allowed {
		t.Fatalf("expected 1 write allowed after oldest expired, got %+v", res)
	}
	if res := limiter.Allow("alpha"); res.Allowed {
		t.Fatalf("expected next write rejected until 2nd write expires")
	}

	// Advance 10s so 2nd write also expires -> 1 more write allowed.
	clk.Advance(10 * time.Second)
	if res := limiter.Allow("alpha"); !res.Allowed {
		t.Fatalf("expected write allowed after 2nd write expired, got %+v", res)
	}

	// Stats should record exactly the 3 rejected hourly quota hits.
	stats := limiter.Stats()
	if stats.Total != 3 || stats.HourlyQuota != 3 || stats.BurstLimit != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	ps := stats.ByProfile["alpha"]
	if ps.Total != 3 || ps.HourlyQuota != 3 || ps.BurstLimit != 0 {
		t.Fatalf("unexpected alpha stats: %+v", ps)
	}
}

func TestWriteLimiterProfileOverrides(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	limiter := NewWriteLimiter(WriteRateLimitConfig{
		HourlyLimit: 2,
		ProfileHourlyLimits: map[string]int{
			"  VIP  ": 0, // disables hourly limit
			" Tight ": 1, // stricter override
			"Wide":    4, // looser override
		},
		Now: clk.Now,
	})

	// VIP is unlimited.
	for i := 0; i < 10; i++ {
		if res := limiter.Allow("vip"); !res.Allowed {
			t.Fatalf("vip write %d rejected: %+v", i, res)
		}
	}

	// Tight is capped at 1.
	if !limiter.Allow("TIGHT").Allowed {
		t.Fatalf("tight 1st write should be allowed")
	}
	if res := limiter.Allow("tight"); res.Allowed || res.Limit != 1 {
		t.Fatalf("tight 2nd write expected rejected with limit=1, got %+v", res)
	}

	// Wide is capped at 4.
	for i := 0; i < 4; i++ {
		if !limiter.Allow("wide").Allowed {
			t.Fatalf("wide write %d should be allowed", i)
		}
	}
	if res := limiter.Allow("wide"); res.Allowed || res.Limit != 4 {
		t.Fatalf("wide 5th write expected rejected with limit=4, got %+v", res)
	}

	// Override-only config (HourlyLimit=0) still enables limiter.
	overrideOnly := NewWriteLimiter(WriteRateLimitConfig{
		ProfileHourlyLimits: map[string]int{"noisy": 1},
		Now:                 clk.Now,
	})
	if !overrideOnly.Enabled() {
		t.Fatalf("expected override-only limiter to be enabled")
	}
	if !overrideOnly.Allow("noisy").Allowed || overrideOnly.Allow("noisy").Allowed {
		t.Fatalf("expected noisy capped at 1 in override-only config")
	}
	if !overrideOnly.Allow("other").Allowed {
		t.Fatalf("expected unconfigured profile allowed when HourlyLimit=0")
	}
}

func TestWriteLimiterBurstAndDualPrecedence(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))

	// Default BurstWindow (1m) when BurstWindow <= 0.
	burstOnly := NewWriteLimiter(WriteRateLimitConfig{
		BurstLimit: 2,
		Now:        clk.Now,
	})
	if !burstOnly.Allow("a").Allowed || !burstOnly.Allow("a").Allowed {
		t.Fatalf("expected first 2 burst writes allowed")
	}
	res := burstOnly.Allow("a")
	if res.Allowed || res.Reason != ThrottleReasonBurstLimit || res.RetryAfterSeconds != 60 {
		t.Fatalf("expected burst rejection with Retry-After=60, got %+v", res)
	}
	clk.Advance(time.Minute)
	if !burstOnly.Allow("a").Allowed {
		t.Fatalf("expected burst window to recover after 1m")
	}

	// Both burst and hourly exceeded: hourly wait >= burst wait => hourly_quota.
	dual := NewWriteLimiter(WriteRateLimitConfig{
		HourlyLimit:  2,
		HourlyWindow: time.Hour,
		BurstLimit:   2,
		BurstWindow:  time.Minute,
		Now:          clk.Now,
	})
	dual.Allow("both")
	dual.Allow("both")
	res = dual.Allow("both")
	if res.Allowed || res.Reason != ThrottleReasonHourlyQuota || res.RetryAfterSeconds != 3600 {
		t.Fatalf("expected hourly_quota (3600s) when both exceeded, got %+v", res)
	}

	// Both exceeded where burst wait > hourly wait => burst_limit.
	burstLonger := NewWriteLimiter(WriteRateLimitConfig{
		HourlyLimit:  1,
		HourlyWindow: 10 * time.Second,
		BurstLimit:   1,
		BurstWindow:  30 * time.Second,
		Now:          clk.Now,
	})
	burstLonger.Allow("skew")
	res = burstLonger.Allow("skew")
	if res.Allowed || res.Reason != ThrottleReasonBurstLimit || res.RetryAfterSeconds != 30 {
		t.Fatalf("expected burst_limit (30s) when burst wait > hourly wait, got %+v", res)
	}
	stats := burstLonger.Stats()
	if stats.Total != 1 || stats.BurstLimit != 1 || stats.HourlyQuota != 0 {
		t.Fatalf("unexpected stats for burstLonger: %+v", stats)
	}

	// Exact tie (hourly wait == burst wait) => hourly_quota.
	tie := NewWriteLimiter(WriteRateLimitConfig{
		HourlyLimit:  1,
		HourlyWindow: 30 * time.Second,
		BurstLimit:   1,
		BurstWindow:  30 * time.Second,
		Now:          clk.Now,
	})
	tie.Allow("eq")
	res = tie.Allow("eq")
	if res.Allowed || res.Reason != ThrottleReasonHourlyQuota {
		t.Fatalf("expected hourly_quota on tie, got %+v", res)
	}
}

func TestExtractAgentProfilePrecedence(t *testing.T) {
	reqWithCaller := httptest.NewRequest(http.MethodPost, "/memories", nil)
	reqWithCaller.Header.Set("X-Holt-Caller", "  Claude-Code  ")

	reqEmpty := httptest.NewRequest(http.MethodPost, "/memories", nil)

	cases := []struct {
		name   string
		tags   []string
		author string
		req    *http.Request
		want   string
	}{
		{
			name:   "agent tag wins over author and caller",
			tags:   []string{"ops", "  Agent:Curator  ", "agent:second"},
			author: "alice",
			req:    reqWithCaller,
			want:   "curator",
		},
		{
			name:   "skips empty agent tag suffix",
			tags:   []string{"agent:", "AGENT:   ", "agent:Beta"},
			author: "alice",
			req:    reqWithCaller,
			want:   "beta",
		},
		{
			name:   "falls back to author_profile",
			tags:   []string{"agent:  ", "notes"},
			author: "  Bob  ",
			req:    reqWithCaller,
			want:   "bob",
		},
		{
			name:   "falls back to X-Holt-Caller",
			tags:   []string{"notes"},
			author: "   ",
			req:    reqWithCaller,
			want:   "claude-code",
		},
		{
			name:   "falls back to unattributed",
			tags:   nil,
			author: "",
			req:    reqEmpty,
			want:   "unattributed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractAgentProfile(tc.tags, tc.author, tc.req); got != tc.want {
				t.Fatalf("ExtractAgentProfile()=%q want %q", got, tc.want)
			}
		})
	}
}

func TestHTTPWriteHourlyQuotaAndAnalyticsAndTelemetry(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	var throttledEvents atomic.Int64
	var telMu sync.Mutex
	var telEvents []string

	httpSrv, srv, logBuf := newRateLimitedTestServer(t,
		WithWriteRateLimit(WriteRateLimitConfig{
			HourlyLimit: 2,
			Now:         clk.Now,
		}),
		WithTelemetry(func(event string) {
			telMu.Lock()
			telEvents = append(telEvents, event)
			telMu.Unlock()
			if event == telemetry.EventAPIMemoryThrottled {
				throttledEvents.Add(1)
			}
		}),
	)

	// Invalid JSON body must not consume quota.
	req, err := http.NewRequest(http.MethodPost, httpSrv.URL+"/memories", strings.NewReader("{bad"))
	if err != nil {
		t.Fatalf("new bad request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do bad request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", resp.StatusCode)
	}

	// First 2 writes for agent:noisy succeed.
	for i := 1; i <= 2; i++ {
		st, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Noisy write",
			"content": "Entry " + strconv.Itoa(i),
			"tags":    []string{"agent:Noisy"},
		}, nil)
		if st != http.StatusCreated {
			t.Fatalf("write %d status=%d want 201", i, st)
		}
	}

	// 3rd write hits hourly quota -> HTTP 429.
	st, payload, hdr := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Noisy throttled",
		"content": "Should be rejected",
		"tags":    []string{"agent:noisy"},
	}, nil)
	if st != http.StatusTooManyRequests {
		t.Fatalf("3rd write status=%d want 429; body=%+v", st, payload)
	}
	retryAfter, err := strconv.Atoi(hdr.Get("Retry-After"))
	if err != nil || retryAfter != 3600 {
		t.Fatalf("Retry-After=%q parsed=%d err=%v want 3600", hdr.Get("Retry-After"), retryAfter, err)
	}
	if hdr.Get("X-RateLimit-Limit") != "2" || hdr.Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("unexpected rate limit headers: limit=%q remaining=%q", hdr.Get("X-RateLimit-Limit"), hdr.Get("X-RateLimit-Remaining"))
	}
	resetUnix, err := strconv.ParseInt(hdr.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil || resetUnix != clk.Now().Add(3600*time.Second).Unix() {
		t.Fatalf("X-RateLimit-Reset=%q err=%v", hdr.Get("X-RateLimit-Reset"), err)
	}
	if payload["error"] != "write rate limit exceeded" ||
		payload["reason"] != "hourly_quota" ||
		payload["profile"] != "noisy" ||
		payload["retry_after_seconds"] != float64(3600) {
		t.Fatalf("unexpected 429 payload: %+v", payload)
	}

	// Structured warning logged.
	if logStr := logBuf.String(); !strings.Contains(logStr, "level=WARN") || !strings.Contains(logStr, "profile=noisy") {
		t.Fatalf("expected structured WARN log for throttled write, got:\n%s", logStr)
	}

	// Telemetry callback invoked.
	if throttledEvents.Load() != 1 {
		t.Fatalf("expected 1 %s telemetry event, got %d (all=%v)", telemetry.EventAPIMemoryThrottled, throttledEvents.Load(), telEvents)
	}

	// Server.ThrottleStats() matches.
	stats := srv.ThrottleStats()
	if stats.Total != 1 || stats.HourlyQuota != 1 || stats.BurstLimit != 0 {
		t.Fatalf("unexpected ThrottleStats: %+v", stats)
	}
	if ps := stats.ByProfile["noisy"]; ps.Total != 1 || ps.HourlyQuota != 1 || ps.BurstLimit != 0 {
		t.Fatalf("unexpected noisy ThrottleStats: %+v", ps)
	}

	// GET /analytics exposes write_throttles while preserving existing fields.
	st, analytics, _ := doAuthedJSON(t, httpSrv.URL, http.MethodGet, "/analytics", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /analytics status=%d want 200", st)
	}
	if analytics["total_memories"] != float64(2) {
		t.Fatalf("expected existing total_memories=2 preserved, got %+v", analytics)
	}
	wt, ok := analytics["write_throttles"].(map[string]any)
	if !ok {
		t.Fatalf("expected write_throttles object in analytics response, got %+v", analytics)
	}
	if wt["total"] != float64(1) || wt["hourly_quota"] != float64(1) || wt["burst_limit"] != float64(0) {
		t.Fatalf("unexpected analytics.write_throttles: %+v", wt)
	}
	byProf := wt["by_profile"].(map[string]any)
	noisyStats := byProf["noisy"].(map[string]any)
	if noisyStats["total"] != float64(1) || noisyStats["hourly_quota"] != float64(1) {
		t.Fatalf("unexpected analytics.write_throttles.by_profile.noisy: %+v", noisyStats)
	}
}

func TestHTTPConcurrentIsolationCreatesAndUpdates(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	httpSrv, srv, _ := newRateLimitedTestServer(t,
		WithWriteRateLimit(WriteRateLimitConfig{
			HourlyLimit: 100,
			ProfileHourlyLimits: map[string]int{
				"noisy":  2,
				"steady": 100,
			},
			Now: clk.Now,
		}),
	)

	// Seed an existing memory that agent:steady will concurrently update (expecting 200 OK).
	st, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
		"id":      "steady-existing",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Steady baseline",
		"content": "Initial content",
		"tags":    []string{"agent:steady"},
	}, nil)
	if st != http.StatusCreated {
		t.Fatalf("seed steady-existing status=%d want 201", st)
	}

	// Exhaust agent:noisy quota.
	for i := 0; i < 2; i++ {
		st, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Noisy seed",
			"content": "Noisy " + strconv.Itoa(i),
			"tags":    []string{"agent:noisy"},
		}, nil)
		if st != http.StatusCreated {
			t.Fatalf("noisy seed %d status=%d want 201", i, st)
		}
	}

	// Concurrently fire:
	// - noisy writes (all must return 429)
	// - steady creates (all must return 201 Created)
	// - steady updates to "steady-existing" (all must return 200 OK)
	const n = 10
	var (
		wg            sync.WaitGroup
		noisy429      atomic.Int64
		steady201     atomic.Int64
		steady200     atomic.Int64
		unexpectedErr atomic.Int64
	)

	for i := 0; i < n; i++ {
		i := i
		wg.Add(3)
		go func() {
			defer wg.Done()
			code, _, hdr := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
				"bucket":  "team",
				"scope":   "ops",
				"title":   "Noisy flood",
				"content": "Flood " + strconv.Itoa(i),
				"tags":    []string{"agent:noisy"},
			}, nil)
			if code == http.StatusTooManyRequests && hdr.Get("Retry-After") != "" {
				noisy429.Add(1)
			} else {
				unexpectedErr.Add(1)
				t.Errorf("noisy write %d got status=%d Retry-After=%q, want 429", i, code, hdr.Get("Retry-After"))
			}
		}()
		go func() {
			defer wg.Done()
			code, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
				"bucket":  "team",
				"scope":   "ops",
				"title":   "Steady create",
				"content": "Unique create content number " + strconv.Itoa(i),
				"tags":    []string{"agent:steady"},
			}, nil)
			if code == http.StatusCreated {
				steady201.Add(1)
			} else {
				unexpectedErr.Add(1)
				t.Errorf("steady create %d got status=%d, want 201", i, code)
			}
		}()
		go func() {
			defer wg.Done()
			code, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
				"id":      "steady-existing",
				"bucket":  "team",
				"scope":   "ops",
				"title":   "Steady baseline",
				"content": "Updated content " + strconv.Itoa(i),
				"tags":    []string{"agent:steady"},
			}, nil)
			if code == http.StatusOK {
				steady200.Add(1)
			} else {
				unexpectedErr.Add(1)
				t.Errorf("steady update %d got status=%d, want 200", i, code)
			}
		}()
	}

	wg.Wait()
	if unexpectedErr.Load() != 0 {
		t.Fatalf("unexpected concurrent errors: %d", unexpectedErr.Load())
	}
	if noisy429.Load() != n || steady201.Load() != n || steady200.Load() != n {
		t.Fatalf("counts noisy429=%d steady201=%d steady200=%d (want %d each)", noisy429.Load(), steady201.Load(), steady200.Load(), n)
	}

	stats := srv.ThrottleStats()
	if stats.Total != n || stats.ByProfile["noisy"].Total != n || stats.ByProfile["steady"].Total != 0 {
		t.Fatalf("unexpected throttle stats after concurrent test: %+v", stats)
	}
}

func TestHTTPBurstRateLimit(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	httpSrv, srv, _ := newRateLimitedTestServer(t,
		WithWriteRateLimit(WriteRateLimitConfig{
			BurstLimit:  2,
			BurstWindow: 30 * time.Second,
			Now:         clk.Now,
		}),
	)

	// Use X-Holt-Caller fallback to exercise profile extraction via HTTP.
	callerHeaders := map[string]string{"X-Holt-Caller": "LoopBot"}
	for i := 0; i < 2; i++ {
		st, _, _ := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Burst",
			"content": "Item " + strconv.Itoa(i),
		}, callerHeaders)
		if st != http.StatusCreated {
			t.Fatalf("burst write %d status=%d want 201", i, st)
		}
	}

	clk.Advance(5 * time.Second)
	st, payload, hdr := doAuthedJSON(t, httpSrv.URL, http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Burst blocked",
		"content": "Item 3",
	}, callerHeaders)
	if st != http.StatusTooManyRequests {
		t.Fatalf("burst 3rd write status=%d want 429", st)
	}
	if hdr.Get("Retry-After") != "25" {
		t.Fatalf("Retry-After=%q want 25", hdr.Get("Retry-After"))
	}
	if payload["reason"] != "burst_limit" || payload["profile"] != "loopbot" || payload["retry_after_seconds"] != float64(25) {
		t.Fatalf("unexpected burst 429 payload: %+v", payload)
	}

	stats := srv.ThrottleStats()
	if stats.Total != 1 || stats.BurstLimit != 1 || stats.HourlyQuota != 0 {
		t.Fatalf("unexpected burst throttle stats: %+v", stats)
	}
}
