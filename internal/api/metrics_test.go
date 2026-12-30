package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
)

func getMetrics(t *testing.T, baseURL, token string) (int, MetricsResponse, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/metrics", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var parsed MetricsResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal MetricsResponse: %v; body=%s", err, string(raw))
		}
	}
	return resp.StatusCode, parsed, raw, resp.Header
}

func TestMetricsAuthAndMethodEnforcement(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	// Missing bearer token -> 401.
	status, data, _ := env.doJSON(http.MethodGet, "/metrics", nil, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /metrics without auth status=%d want 401 (body=%+v)", status, data)
	}

	// Wrong bearer token -> 401.
	status, data, _ = env.doJSON(http.MethodGet, "/metrics", nil, "wrong-token", true)
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /metrics wrong token status=%d want 401 (body=%+v)", status, data)
	}

	// Non-GET methods -> 405 with {"error": "method not allowed"}.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		status, data, _ = env.doJSON(method, "/metrics", nil, testToken, true)
		if status != http.StatusMethodNotAllowed {
			t.Fatalf("%s /metrics status=%d want 405", method, status)
		}
		if data["error"] != "method not allowed" {
			t.Fatalf("%s /metrics error=%v want 'method not allowed'", method, data["error"])
		}
	}
}

func TestMetricsEmptyResponseShape(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	status, parsed, raw, hdr := getMetrics(t, env.apiSrv.URL, testToken)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics status=%d want 200 (body=%s)", status, string(raw))
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type=%q want application/json; charset=utf-8", ct)
	}
	if parsed.Status != "ok" {
		t.Fatalf("status=%q want ok", parsed.Status)
	}
	if parsed.ActiveCount != 0 || parsed.FTS5Count != 0 || parsed.VectorCount != 0 || parsed.FTSVectorDrift != 0 {
		t.Fatalf("expected zero index counts, got %+v", parsed)
	}
	if parsed.QueryLatencyMS.P50 != 0 || parsed.QueryLatencyMS.P95 != 0 || parsed.QueryLatencyMS.SampleCount != 0 {
		t.Fatalf("expected zero latency metrics, got %+v", parsed.QueryLatencyMS)
	}
	if parsed.ThrottledWrites.Total != 0 || parsed.ThrottledWrites.Hourly != 0 || parsed.ThrottledWrites.Burst != 0 {
		t.Fatalf("expected zero throttle counts, got %+v", parsed.ThrottledWrites)
	}
	if parsed.ThrottledWrites.ByProfile == nil || len(parsed.ThrottledWrites.ByProfile) != 0 {
		t.Fatalf("expected non-nil empty by_profile map, got %#v", parsed.ThrottledWrites.ByProfile)
	}
	if !strings.Contains(string(raw), `"by_profile":{}`) {
		t.Fatalf("expected by_profile serialized as {}, got raw=%s", string(raw))
	}
}

func TestMetricsQueryLatencyRecording(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	status, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "lat-1",
		"bucket":  "team",
		"scope":   "backend",
		"title":   "SQLite latency note",
		"content": "FTS5 and vector search latency test record.",
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("POST /memories status=%d want 201", status)
	}

	// Execute search requests.
	for i := 0; i < 3; i++ {
		s, _, _ := env.doJSON(http.MethodGet, "/memories/search?q=sqlite&bucket=team", nil, testToken, true)
		if s != http.StatusOK {
			t.Fatalf("search #%d status=%d want 200", i, s)
		}
	}

	// Execute an index request.
	s, _, _ := env.doJSON(http.MethodGet, "/memories/index?q=sqlite&bucket=team", nil, testToken, true)
	if s != http.StatusOK {
		t.Fatalf("index status=%d want 200", s)
	}

	// Invalid query should not record a latency sample.
	s, _, _ = env.doJSON(http.MethodGet, "/memories/search?q=sqlite&bucket=invalid", nil, testToken, true)
	if s != http.StatusBadRequest {
		t.Fatalf("invalid search status=%d want 400", s)
	}

	status, m, _, _ := getMetrics(t, env.apiSrv.URL, testToken)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics status=%d want 200", status)
	}
	if m.QueryLatencyMS.SampleCount != 4 {
		t.Fatalf("sample_count=%d want 4", m.QueryLatencyMS.SampleCount)
	}
	if m.QueryLatencyMS.P50 < 0 || m.QueryLatencyMS.P95 < 0 {
		t.Fatalf("expected non-negative p50/p95, got %+v", m.QueryLatencyMS)
	}
	if m.QueryLatencyMS.P95 < m.QueryLatencyMS.P50 {
		t.Fatalf("expected p95 >= p50, got %+v", m.QueryLatencyMS)
	}
}

func TestLatencyTrackerMathAndWraparound(t *testing.T) {
	t.Run("empty_returns_zeros", func(t *testing.T) {
		lt := newLatencyTracker(1024)
		snap := lt.Snapshot()
		if snap.P50 != 0 || snap.P95 != 0 || snap.SampleCount != 0 {
			t.Fatalf("expected zeros, got %+v", snap)
		}
	})

	t.Run("single_sample_and_rounding", func(t *testing.T) {
		lt := newLatencyTracker(16)
		lt.Record(1234567 * time.Nanosecond) // 1.234567 ms -> 1.235 ms
		snap := lt.Snapshot()
		if snap.SampleCount != 1 || snap.P50 != 1.235 || snap.P95 != 1.235 {
			t.Fatalf("unexpected single-sample snapshot: %+v", snap)
		}
	})

	t.Run("negative_duration_clamped_to_zero", func(t *testing.T) {
		lt := newLatencyTracker(16)
		lt.Record(-5 * time.Millisecond)
		snap := lt.Snapshot()
		if snap.SampleCount != 1 || snap.P50 != 0 || snap.P95 != 0 {
			t.Fatalf("expected clamped zero latency, got %+v", snap)
		}
	})

	t.Run("exact_percentiles_100_unsorted", func(t *testing.T) {
		lt := newLatencyTracker(1024)
		// Insert 1ms..100ms in reverse order to verify sorting.
		for i := 100; i >= 1; i-- {
			lt.Record(time.Duration(i) * time.Millisecond)
		}
		snap := lt.Snapshot()
		if snap.SampleCount != 100 {
			t.Fatalf("sample_count=%d want 100", snap.SampleCount)
		}
		if snap.P50 != 50 {
			t.Fatalf("p50=%v want 50", snap.P50)
		}
		if snap.P95 != 95 {
			t.Fatalf("p95=%v want 95", snap.P95)
		}
	})

	t.Run("exact_percentiles_20_samples", func(t *testing.T) {
		lt := newLatencyTracker(1024)
		for i := 1; i <= 20; i++ {
			lt.Record(time.Duration(i) * time.Millisecond)
		}
		snap := lt.Snapshot()
		if snap.SampleCount != 20 || snap.P50 != 10 || snap.P95 != 19 {
			t.Fatalf("got %+v want sample_count=20 p50=10 p95=19", snap)
		}
	})

	t.Run("ring_buffer_wraparound_small", func(t *testing.T) {
		lt := newLatencyTracker(10)
		for i := 0; i < 10; i++ {
			lt.Record(100 * time.Millisecond)
		}
		// Overwrite half the buffer with 1ms samples: 5x 1ms, 5x 100ms.
		for i := 0; i < 5; i++ {
			lt.Record(1 * time.Millisecond)
		}
		snap := lt.Snapshot()
		if snap.SampleCount != 10 || snap.P50 != 1 || snap.P95 != 100 {
			t.Fatalf("partial wraparound got %+v want sample_count=10 p50=1 p95=100", snap)
		}

		// Overwrite the remaining 5 slots with 2ms samples: 5x 1ms, 5x 2ms.
		for i := 0; i < 5; i++ {
			lt.Record(2 * time.Millisecond)
		}
		snap = lt.Snapshot()
		if snap.SampleCount != 10 || snap.P50 != 1 || snap.P95 != 2 {
			t.Fatalf("full wraparound got %+v want sample_count=10 p50=1 p95=2", snap)
		}
	})

	t.Run("ring_buffer_wraparound_default_1024", func(t *testing.T) {
		lt := newLatencyTracker(defaultLatencyBufferCapacity)
		for i := 0; i < defaultLatencyBufferCapacity; i++ {
			lt.Record(50 * time.Millisecond)
		}
		for i := 0; i < defaultLatencyBufferCapacity; i++ {
			lt.Record(3 * time.Millisecond)
		}
		snap := lt.Snapshot()
		if snap.SampleCount != 1024 || snap.P50 != 3 || snap.P95 != 3 {
			t.Fatalf("1024 wraparound got %+v want sample_count=1024 p50=3 p95=3", snap)
		}
	})
}

func TestMetricsActiveCountExclusions(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	env.store.SetDedupThreshold(0)

	past := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)

	// 1. Active memory.
	s, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "m-active", "bucket": "team", "scope": "ops",
		"title": "Active memory", "content": "Counts toward active_count.",
		"expires_at": future,
	}, testToken, true)
	if s != http.StatusCreated {
		t.Fatalf("create active status=%d", s)
	}

	// 2. Expired memory.
	s, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "m-expired", "bucket": "team", "scope": "ops",
		"title": "Expired memory", "content": "Excluded because expired.",
		"expires_at": past,
	}, testToken, true)
	if s != http.StatusCreated {
		t.Fatalf("create expired status=%d", s)
	}

	// 3. Invalidated (superseded) memory.
	s, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "m-superseded", "bucket": "team", "scope": "ops",
		"title": "Superseded memory", "content": "Excluded once superseded.",
		"valid_at": past,
	}, testToken, true)
	if s != http.StatusCreated {
		t.Fatalf("create superseded status=%d", s)
	}
	s, _, _ = env.doJSON(http.MethodPost, "/memories/m-superseded/supersede", map[string]any{
		"invalid_at": past,
	}, testToken, true)
	if s != http.StatusOK {
		t.Fatalf("supersede status=%d", s)
	}

	// 4. Archived memory.
	s, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "m-archived", "bucket": "team", "scope": "ops",
		"title": "Archived memory", "content": "Excluded once archived.",
	}, testToken, true)
	if s != http.StatusCreated {
		t.Fatalf("create archived status=%d", s)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), "UPDATE memories SET archived_at = ? WHERE id = ?", past, "m-archived"); err != nil {
		t.Fatalf("archive memory: %v", err)
	}

	status, m, _, _ := getMetrics(t, env.apiSrv.URL, testToken)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics status=%d want 200", status)
	}
	if m.ActiveCount != 1 {
		t.Fatalf("active_count=%d want 1 (full=%+v)", m.ActiveCount, m)
	}
	if m.FTS5Count != 4 || m.VectorCount != 4 || m.FTSVectorDrift != 0 {
		t.Fatalf("expected fts5=4 vector=4 drift=0, got %+v", m)
	}
}

func TestMetricsFTSVectorDriftAcceptance(t *testing.T) {
	t.Run("orphaned_fts5_row", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "drift-orphan.db")
		env := newTestEnv(t, dbPath, testToken)

		// Create 1 embedded memory so FTS5 and vector counts match at 1 (drift 0).
		status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
			"id":      "embedded-1",
			"bucket":  "team",
			"scope":   "backend",
			"title":   "SQLite FTS5 indexing",
			"content": "Embedded memory for drift baseline.",
		}, testToken, true)
		if status != http.StatusCreated || created["embedded"] != true {
			t.Fatalf("expected 201 embedded memory, got status=%d body=%+v", status, created)
		}

		status, baseline, _, _ := getMetrics(t, env.apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("baseline GET /metrics status=%d want 200", status)
		}
		if baseline.ActiveCount != 1 || baseline.FTS5Count != 1 || baseline.VectorCount != 1 || baseline.FTSVectorDrift != 0 {
			t.Fatalf("expected baseline counts 1/1/1 drift 0, got %+v", baseline)
		}

		// Seed an intentional 1-row orphaned FTS5 mismatch via SQLite.
		if _, err := env.store.DB().ExecContext(
			context.Background(),
			"INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES (?, ?, ?, ?, ?, ?)",
			"orphaned-fts-row", "Orphan title", "Orphaned FTS5 entry without memory row", "drift", "backend", "",
		); err != nil {
			t.Fatalf("insert orphaned FTS5 row: %v", err)
		}

		status, after, _, _ := getMetrics(t, env.apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("after mismatch GET /metrics status=%d want 200", status)
		}
		if after.ActiveCount != 1 || after.FTS5Count != 2 || after.VectorCount != 1 || after.FTSVectorDrift != 1 {
			t.Fatalf("expected active=1 fts5=2 vector=1 fts_vector_drift=1, got %+v", after)
		}
	})

	t.Run("unembedded_memory", func(t *testing.T) {
		var failEmbed atomic.Bool
		ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failEmbed.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var payload struct {
				Model string `json:"model"`
				Input string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":      payload.Model,
				"embeddings": [][]float64{mockOllamaVector(payload.Input)},
			})
		}))
		defer ollama.Close()

		embedder := embed.NewOllamaEmbedder(ollama.URL+"/api/embed", "nomic-embed-text", 2*time.Second)
		st, err := store.Open(":memory:", embedder)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		st.SetDedupThreshold(0)

		srv := NewServer(st, testToken, nil)
		apiSrv := httptest.NewServer(srv)
		defer apiSrv.Close()

		env := &testEnv{t: t, ollama: ollama, apiSrv: apiSrv, store: st}

		// 1. Store 1 embedded memory.
		status, created1, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
			"id":      "mem-embedded",
			"bucket":  "team",
			"scope":   "backend",
			"title":   "Embedded record",
			"content": "Stored while Ollama is healthy.",
		}, testToken, true)
		if status != http.StatusCreated || created1["embedded"] != true {
			t.Fatalf("expected embedded memory, got status=%d body=%+v", status, created1)
		}

		// 2. Store 1 non-embedded memory while Ollama fails.
		failEmbed.Store(true)
		status, created2, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
			"id":      "mem-unembedded",
			"bucket":  "team",
			"scope":   "backend",
			"title":   "Unembedded record",
			"content": "Stored while Ollama is returning 503.",
		}, testToken, true)
		if status != http.StatusCreated || created2["embedded"] != false {
			t.Fatalf("expected unembedded memory, got status=%d body=%+v", status, created2)
		}

		status, m, _, _ := getMetrics(t, apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("GET /metrics status=%d want 200", status)
		}
		if m.ActiveCount != 2 || m.FTS5Count != 2 || m.VectorCount != 1 || m.FTSVectorDrift != 1 {
			t.Fatalf("expected active=2 fts5=2 vector=1 fts_vector_drift=1, got %+v", m)
		}
	})
}

func TestMetricsThrottleCounters(t *testing.T) {
	t.Run("record_throttled_write", func(t *testing.T) {
		st, err := store.Open(":memory:", nil)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()

		srv := NewServer(st, testToken, nil)
		apiSrv := httptest.NewServer(srv)
		defer apiSrv.Close()

		srv.RecordThrottledWrite("agent-a", "hourly_quota")
		srv.RecordThrottledWrite("agent-a", "hourly")
		srv.RecordThrottledWrite("agent-b", "burst_rate")
		srv.RecordThrottledWrite("", "burst")
		srv.RecordThrottledWrite("   ", "other_reason")

		status, m, _, _ := getMetrics(t, apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("GET /metrics status=%d want 200", status)
		}
		tw := m.ThrottledWrites
		if tw.Total != 5 || tw.Hourly != 2 || tw.Burst != 2 {
			t.Fatalf("unexpected throttle totals: %+v", tw)
		}
		if tw.ByProfile["agent-a"] != 2 || tw.ByProfile["agent-b"] != 1 || tw.ByProfile["unattributed"] != 2 {
			t.Fatalf("unexpected by_profile counts: %+v", tw.ByProfile)
		}
	})

	t.Run("with_throttle_stats_func", func(t *testing.T) {
		st, err := store.Open(":memory:", nil)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()

		var returnNilMap atomic.Bool
		srv := NewServer(st, testToken, nil, WithThrottleStatsFunc(func() ThrottleMetrics {
			if returnNilMap.Load() {
				return ThrottleMetrics{Total: 1, Hourly: 1, ByProfile: nil}
			}
			return ThrottleMetrics{
				Total:  7,
				Hourly: 4,
				Burst:  3,
				ByProfile: map[string]int64{
					"worker-1": 5,
					"worker-2": 2,
				},
			}
		}))
		apiSrv := httptest.NewServer(srv)
		defer apiSrv.Close()

		status, m, _, _ := getMetrics(t, apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("GET /metrics status=%d want 200", status)
		}
		if m.ThrottledWrites.Total != 7 || m.ThrottledWrites.Hourly != 4 || m.ThrottledWrites.Burst != 3 {
			t.Fatalf("unexpected external throttle metrics: %+v", m.ThrottledWrites)
		}
		if m.ThrottledWrites.ByProfile["worker-1"] != 5 || m.ThrottledWrites.ByProfile["worker-2"] != 2 {
			t.Fatalf("unexpected external by_profile: %+v", m.ThrottledWrites.ByProfile)
		}

		// Ensure nil ByProfile from external callback still serializes as {}.
		returnNilMap.Store(true)
		status, m2, raw, _ := getMetrics(t, apiSrv.URL, testToken)
		if status != http.StatusOK {
			t.Fatalf("GET /metrics nil-map status=%d want 200", status)
		}
		if m2.ThrottledWrites.ByProfile == nil || !strings.Contains(string(raw), `"by_profile":{}`) {
			t.Fatalf("expected non-nil {} by_profile, got parsed=%+v raw=%s", m2.ThrottledWrites, string(raw))
		}
	})
}

func TestMetricsConcurrency(t *testing.T) {
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, _, err := st.UpsertMemory(context.Background(), store.UpsertInput{
		ID:      "conc-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Concurrency memory",
		Content: "Used to test concurrent metrics and search queries.",
	}); err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	srv := NewServer(st, testToken, nil)
	apiSrv := httptest.NewServer(srv)
	defer apiSrv.Close()

	const workers = 8
	const iters = 20

	var wg sync.WaitGroup
	wg.Add(workers * 3)

	// Writers recording throttled writes concurrently.
	for w := 0; w < workers; w++ {
		profile := "worker"
		if w%2 == 0 {
			profile = ""
		}
		go func(p string) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if i%2 == 0 {
					srv.RecordThrottledWrite(p, "hourly_quota")
				} else {
					srv.RecordThrottledWrite(p, "burst_rate")
				}
			}
		}(profile)
	}

	// Concurrent search/index requests recording latency samples.
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			path := "/memories/search?q=concurrency"
			if id%2 == 1 {
				path = "/memories/index?q=concurrency"
			}
			for i := 0; i < iters; i++ {
				req, err := http.NewRequest(http.MethodGet, apiSrv.URL+path, nil)
				if err != nil {
					t.Errorf("new request: %v", err)
					return
				}
				req.Header.Set("Authorization", "Bearer "+testToken)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Errorf("do %s: %v", path, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}(w)
	}

	// Concurrent GET /metrics readers.
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				status, _, _, _ := getMetrics(t, apiSrv.URL, testToken)
				if status != http.StatusOK {
					t.Errorf("concurrent GET /metrics status=%d want 200", status)
					return
				}
			}
		}()
	}

	wg.Wait()

	status, m, _, _ := getMetrics(t, apiSrv.URL, testToken)
	if status != http.StatusOK {
		t.Fatalf("final GET /metrics status=%d want 200", status)
	}
	wantThrottles := int64(workers * iters)
	if m.ThrottledWrites.Total != wantThrottles {
		t.Fatalf("throttled total=%d want %d", m.ThrottledWrites.Total, wantThrottles)
	}
	if m.ThrottledWrites.Hourly != wantThrottles/2 || m.ThrottledWrites.Burst != wantThrottles/2 {
		t.Fatalf("unexpected hourly/burst split: %+v", m.ThrottledWrites)
	}
	if m.QueryLatencyMS.SampleCount != workers*iters {
		t.Fatalf("sample_count=%d want %d", m.QueryLatencyMS.SampleCount, workers*iters)
	}
}
