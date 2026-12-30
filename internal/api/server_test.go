package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
	_ "modernc.org/sqlite"
)

const testToken = "test-secret-token-12345"

func mockOllamaVector(text string) []float64 {
	lower := strings.ToLower(text)
	vec := []float64{0.05, 0.05, 0.05, 0.05}
	for _, w := range []string{"sqlite", "database", "storage", "fts5", "index", "sql"} {
		if strings.Contains(lower, w) {
			vec[0] += 1.0
			break
		}
	}
	for _, w := range []string{"deploy", "terraform", "infra", "server", "docker"} {
		if strings.Contains(lower, w) {
			vec[1] += 1.0
			break
		}
	}
	for _, w := range []string{"language", "tone", "phonics", "pronunciation", "speech"} {
		if strings.Contains(lower, w) {
			vec[2] += 1.0
			break
		}
	}
	for _, w := range []string{"invoice", "billing", "revenue", "budget"} {
		if strings.Contains(lower, w) {
			vec[3] += 1.0
			break
		}
	}
	return vec
}

type testEnv struct {
	t      *testing.T
	ollama *httptest.Server
	apiSrv *httptest.Server
	store  *store.Store
	dbPath string
}

func newTestEnv(t *testing.T, dbPath string, token string) *testEnv {
	t.Helper()

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			w.WriteHeader(http.StatusNotFound)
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

	embedder := embed.NewOllamaEmbedder(ollama.URL+"/api/embed", "nomic-embed-text", 2*time.Second)
	st, err := store.Open(dbPath, embedder)
	if err != nil {
		ollama.Close()
		t.Fatalf("store.Open: %v", err)
	}

	handler := NewServer(st, token, nil)
	apiSrv := httptest.NewServer(handler)

	env := &testEnv{
		t:      t,
		ollama: ollama,
		apiSrv: apiSrv,
		store:  st,
		dbPath: dbPath,
	}
	t.Cleanup(func() {
		apiSrv.Close()
		_ = st.Close()
		ollama.Close()
	})
	return env
}

func (e *testEnv) doJSON(method, path string, body any, token string, includeAuth bool) (int, map[string]any, http.Header) {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.apiSrv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if includeAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		e.t.Fatalf("decode response JSON (%d %s): %v; body=%s", resp.StatusCode, path, err, string(rawResp))
	}
	return resp.StatusCode, decoded, resp.Header
}

func TestHealthzAndAuth(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "holt.db")
	env := newTestEnv(t, dbPath, testToken)

	status, data, hdr := env.doJSON(http.MethodGet, "/healthz", nil, "", false)
	if status != http.StatusOK {
		t.Fatalf("GET /healthz status=%d want 200", status)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type=%q want application/json; charset=utf-8", ct)
	}
	if data["status"] != "ok" || data["memories_count"] != float64(0) {
		t.Fatalf("unexpected healthz payload: %+v", data)
	}

	// Missing auth header
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "scope": "myproject", "title": "T", "content": "C",
	}, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", status)
	}

	// Wrong token
	status, _, _ = env.doJSON(http.MethodGet, "/memories/search?q=test", nil, "wrong", true)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got %d", status)
	}

	// Unconfigured server token
	noTokEnv := newTestEnv(t, ":memory:", "")
	status, errBody, _ := noTokEnv.doJSON(http.MethodGet, "/memories/search?q=test", nil, "any", true)
	if status != http.StatusUnauthorized || errBody["error"] != "MEMORY_SERVICE_TOKEN is not configured" {
		t.Fatalf("expected unconfigured token 401, got status=%d body=%+v", status, errBody)
	}
}

func TestValidationAndMaxBodySize(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	status, data, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "public", "scope": "global", "title": "Bad", "content": "Bucket",
	}, testToken, true)
	if status != http.StatusBadRequest || !strings.Contains(data["error"].(string), "bucket") {
		t.Fatalf("expected 400 bucket error, got %d %+v", status, data)
	}

	status, _, _ = env.doJSON(http.MethodGet, "/memories/search?q=hi&bucket=invalid", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid bucket on search, got %d", status)
	}

	status, _, _ = env.doJSON(http.MethodGet, "/memories/search?q=hi&limit=abc", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 non-integer limit, got %d", status)
	}

	// Exceed 2 MiB body limit
	oversize := strings.Repeat("x", int(MaxBodyBytes)+1024)
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "Huge", "content": oversize,
	}, testToken, true)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >2MiB body, got %d", status)
	}
}

func TestBucketIsolationHybridUpsertDelete(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "holt.db")
	env := newTestEnv(t, dbPath, testToken)

	// Bucket & scope isolation
	s1, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "mem-p1", "bucket": "personal", "scope": "global",
		"title": "Personal sqlite note", "content": "Prefer WAL mode for personal sqlite notes.",
		"tags": []string{"sqlite", "prefs"}, "source_harness": "cli",
	}, testToken, true)
	s2, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "mem-t1", "bucket": "team", "scope": "backend",
		"title": "Team sqlite runbook", "content": "Backend uses sqlite FTS5 for shared memory.",
		"tags": []string{"sqlite", "ops"}, "source_harness": "agent",
	}, testToken, true)
	s3, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "mem-t2", "bucket": "team", "scope": "docs",
		"title": "Language tone drill", "content": "Practice falling and rising tones with sqlite drill logs.",
		"tags": []string{"language", "phonics"}, "source_harness": "agent",
	}, testToken, true)
	if s1 != http.StatusCreated || s2 != http.StatusCreated || s3 != http.StatusCreated {
		t.Fatalf("expected 201 creates, got %d %d %d", s1, s2, s3)
	}

	status, resPersonal, _ := env.doJSON(http.MethodGet, "/memories/search?q=sqlite&bucket=personal", nil, testToken, true)
	if status != http.StatusOK || resPersonal["count"] != float64(1) {
		t.Fatalf("expected 1 personal result, got %d %+v", status, resPersonal)
	}

	status, resScoped, _ := env.doJSON(http.MethodGet, "/memories/search?q=sqlite&bucket=team&scope=docs", nil, testToken, true)
	if status != http.StatusOK || resScoped["count"] != float64(1) {
		t.Fatalf("expected 1 scoped team result, got %d %+v", status, resScoped)
	}

	// Upsert preserves created_at and increments occurrence_count
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "mem-edit", "bucket": "team", "scope": "myproject",
		"title": "Initial title", "content": "Original deployment checklist.",
		"tags": []string{"deploy"}, "source_harness": "agent-a",
	}, testToken, true)
	if status != http.StatusCreated || created["embedded"] != true || created["occurrence_count"] != float64(1) {
		t.Fatalf("unexpected create response: %d %+v", status, created)
	}

	status, updated, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "mem-edit", "bucket": "team", "scope": "myproject",
		"title": "Updated title", "content": "Revised terraform deployment checklist.",
		"tags": []string{"terraform"}, "source_harness": "agent-b",
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("expected 200 on upsert update, got %d", status)
	}
	if updated["created_at"] != created["created_at"] || updated["occurrence_count"] != float64(2) {
		t.Fatalf("upsert did not preserve created_at or increment occurrence_count: %+v", updated)
	}

	// Hybrid search
	q := url.QueryEscape("terraform deployment")
	status, found, _ := env.doJSON(http.MethodGet, "/memories/search?q="+q+"&bucket=team", nil, testToken, true)
	if status != http.StatusOK || found["mode"] != "hybrid" {
		t.Fatalf("expected hybrid search, got %d %+v", status, found)
	}

	// Delete
	status, delResp, _ := env.doJSON(http.MethodDelete, "/memories/mem-edit", nil, testToken, true)
	if status != http.StatusOK || delResp["deleted"] != true {
		t.Fatalf("expected delete 200, got %d %+v", status, delResp)
	}
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/mem-edit", nil, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected second delete 404, got %d", status)
	}
}

func TestTwoPhaseRecallAnalyticsAndSyncHTTP(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "holt.db")
	env := newTestEnv(t, dbPath, testToken)

	// Seed memories
	for _, body := range []map[string]any{
		{
			"id": "rec-1", "bucket": "team", "scope": "backend",
			"title": "WAL mode settings", "content": strings.Repeat("Use WAL mode for concurrent reads. ", 20),
			"tags": []string{"sqlite", "wal"}, "source_harness": "cli",
		},
		{
			"id": "rec-2", "bucket": "personal", "scope": "global",
			"title": "Shortcut keys", "content": "Bind ctrl-k to fuzzy finder.",
			"tags": []string{"editor"}, "source_harness": "cli",
		},
	} {
		st, _, _ := env.doJSON(http.MethodPost, "/memories", body, testToken, true)
		if st != http.StatusCreated {
			t.Fatalf("seed failed: %d", st)
		}
	}

	// Phase 1: GET /memories/index
	status, idxResp, _ := env.doJSON(http.MethodGet, "/memories/index?bucket=team&tag=wal&limit=10&offset=0", nil, testToken, true)
	if status != http.StatusOK || idxResp["total"] != float64(1) || idxResp["count"] != float64(1) {
		t.Fatalf("unexpected /memories/index: %d %+v", status, idxResp)
	}
	items := idxResp["items"].([]any)
	firstItem := items[0].(map[string]any)
	if _, hasContent := firstItem["content"]; hasContent {
		t.Fatalf("index item must not contain full content: %+v", firstItem)
	}
	summary := firstItem["summary"].(string)
	if utf8.RuneCountInString(summary) > store.IndexSummaryMaxRunes {
		t.Fatalf("expected summary <= %d runes, got %d: %q", store.IndexSummaryMaxRunes, utf8.RuneCountInString(summary), summary)
	}
	if strings.ContainsAny(summary, "\n\r\t") {
		t.Fatalf("expected single-line summary, got %q", summary)
	}
	parts := strings.Split(summary, " | ")
	if len(parts) != 4 || parts[0] != "rec-1" || parts[2] != "domain:backend" || parts[3] != "WAL mode settings" {
		t.Fatalf("unexpected standardized index summary: %q", summary)
	}
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(parts[1]) {
		t.Fatalf("unexpected date field in summary: %q", parts[1])
	}

	// Phase 2: GET /memories/<id>
	status, fullMem, _ := env.doJSON(http.MethodGet, "/memories/rec-1", nil, testToken, true)
	if status != http.StatusOK || fullMem["access_count"] != float64(1) || fullMem["last_accessed_at"] == nil {
		t.Fatalf("unexpected GET /memories/rec-1: %d %+v", status, fullMem)
	}

	status, _, _ = env.doJSON(http.MethodGet, "/memories/nonexistent", nil, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown memory, got %d", status)
	}

	// Phase 2 batch: POST /memories/batch
	status, batchResp, _ := env.doJSON(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"rec-1", "rec-2", "missing-id"},
	}, testToken, true)
	if status != http.StatusOK || batchResp["count"] != float64(2) {
		t.Fatalf("unexpected /memories/batch: %d %+v", status, batchResp)
	}
	missing := batchResp["missing"].([]any)
	if len(missing) != 1 || missing[0] != "missing-id" {
		t.Fatalf("unexpected missing list: %+v", missing)
	}

	// GET /analytics
	status, analytics, _ := env.doJSON(http.MethodGet, "/analytics?limit=10", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("GET /analytics failed: %d %+v", status, analytics)
	}
	if analytics["total_memories"] != float64(2) || analytics["total_accesses"] != float64(5) {
		t.Fatalf("unexpected analytics totals: %+v", analytics)
	}
	top := analytics["top_candidates"].([]any)
	if len(top) != 2 {
		t.Fatalf("expected 2 top candidates, got %d", len(top))
	}
	topCandidate := top[0].(map[string]any)
	if topCandidate["id"] != "rec-1" || topCandidate["content"] == "" {
		t.Fatalf("unexpected top candidate: %+v", topCandidate)
	}

	// GET /sync/status
	status, syncStatus, _ := env.doJSON(http.MethodGet, "/sync/status", nil, testToken, true)
	if status != http.StatusOK || syncStatus["journal_mode"] != "wal" || syncStatus["memories_count"] != float64(2) {
		t.Fatalf("unexpected /sync/status: %d %+v", status, syncStatus)
	}

	// POST /sync/checkpoint
	status, cp, _ := env.doJSON(http.MethodPost, "/sync/checkpoint", nil, testToken, true)
	if status != http.StatusOK || cp["busy"] != float64(0) {
		t.Fatalf("unexpected /sync/checkpoint: %d %+v", status, cp)
	}

	// GET /sync/snapshot
	req, err := http.NewRequest(http.MethodGet, env.apiSrv.URL+"/sync/snapshot", nil)
	if err != nil {
		t.Fatalf("new snapshot req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /sync/snapshot: %v", err)
	}
	snapBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read snapshot body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("snapshot status=%d want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/vnd.sqlite3" {
		t.Fatalf("snapshot Content-Type=%q", ct)
	}
	if resp.Header.Get("X-Holt-Memories-Count") != "2" || resp.Header.Get("X-Holt-Snapshot-Time") == "" {
		t.Fatalf("unexpected snapshot headers: %+v", resp.Header)
	}

	// Verify downloaded snapshot is a valid SQLite DB with both memories.
	downloadedPath := filepath.Join(t.TempDir(), "downloaded.db")
	if err := os.WriteFile(downloadedPath, snapBytes, 0o600); err != nil {
		t.Fatalf("write downloaded snapshot: %v", err)
	}
	snapDB, err := sql.Open("sqlite", downloadedPath)
	if err != nil {
		t.Fatalf("open downloaded snapshot: %v", err)
	}
	defer snapDB.Close()
	var cnt int
	if err := snapDB.QueryRow("SELECT COUNT(*) FROM memories").Scan(&cnt); err != nil {
		t.Fatalf("query downloaded snapshot: %v", err)
	}
	if cnt != 2 {
		t.Fatalf("expected 2 memories in downloaded snapshot, got %d", cnt)
	}

	// Snapshot on :memory: DB returns 400.
	memEnv := newTestEnv(t, ":memory:", testToken)
	status, _, _ = memEnv.doJSON(http.MethodGet, "/sync/snapshot", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for :memory: snapshot, got %d", status)
	}
}

func TestEdgeCasesDefaultsRecentAndFTSFallback(t *testing.T) {
	// Point Ollama to an already-closed test server to force FTS5-only fallback.
	deadOllama := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadOllama.URL + "/api/embed"
	deadOllama.Close()

	st, err := store.Open(":memory:", embed.NewOllamaEmbedder(deadURL, "nomic-embed-text", 500*time.Millisecond))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	apiSrv := httptest.NewServer(NewServer(st, testToken, nil))
	defer apiSrv.Close()

	env := &testEnv{t: t, apiSrv: apiSrv, store: st}

	// Default id, scope, source_harness, tags
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"title":   "Fallback check",
		"content": "SQLite FTS5 still serves queries when Ollama is offline.",
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("expected 201, got %d %+v", status, created)
	}
	id := created["id"].(string)
	if len(id) != 32 {
		t.Fatalf("expected 32-char hex id, got %q", id)
	}
	if created["scope"] != "global" || created["source_harness"] != "unknown" || created["embedded"] != false {
		t.Fatalf("unexpected defaults: %+v", created)
	}

	// Empty q returns mode=recent with 0 scores without incrementing access_count.
	status, recent, _ := env.doJSON(http.MethodGet, "/memories/search", nil, testToken, true)
	if status != http.StatusOK || recent["mode"] != "recent" || recent["count"] != float64(1) {
		t.Fatalf("unexpected recent search: %d %+v", status, recent)
	}

	// Non-empty q falls back to fts5_only.
	status, fb, _ := env.doJSON(http.MethodGet, "/memories/search?q=offline+FTS5", nil, testToken, true)
	if status != http.StatusOK || fb["mode"] != "fts5_only" || fb["count"] != float64(1) {
		t.Fatalf("unexpected fts5 fallback: %d %+v", status, fb)
	}

	// Index with query includes score and rejects negative offset.
	status, idxQ, _ := env.doJSON(http.MethodGet, "/memories/index?q=offline&limit=10&offset=0", nil, testToken, true)
	if status != http.StatusOK || idxQ["mode"] != "fts5_only" || idxQ["count"] != float64(1) {
		t.Fatalf("unexpected index with query: %d %+v", status, idxQ)
	}
	idxItem := idxQ["items"].([]any)[0].(map[string]any)
	if _, ok := idxItem["score"]; !ok {
		t.Fatalf("expected score on index item when q is non-empty: %+v", idxItem)
	}

	status, _, _ = env.doJSON(http.MethodGet, "/memories/index?offset=-1", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for negative offset, got %d", status)
	}

	// Batch > 100 IDs rejected with 400.
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = "id"
	}
	status, _, _ = env.doJSON(http.MethodPost, "/memories/batch", map[string]any{"ids": tooMany}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for >100 batch ids, got %d", status)
	}

	// Invalid since on analytics returns 400.
	status, _, _ = env.doJSON(http.MethodGet, "/analytics?since=not-a-timestamp", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid since, got %d", status)
	}

	// Non-array tags returns 400.
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "T", "content": "C", "tags": "not-an-array",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-array tags, got %d", status)
	}
}

func TestExpiresAtHTTPAPI(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	future := "2099-01-01T00:00:00Z"
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "api-ttl-active", "bucket": "team", "scope": "ops",
		"title": "Active TTL", "content": "Still valid.",
		"expires_at": future,
	}, testToken, true)
	if status != http.StatusCreated || created["expires_at"] != future {
		t.Fatalf("expected 201 with expires_at=%q, got %d %+v", future, status, created)
	}

	status, got, _ := env.doJSON(http.MethodGet, "/memories/api-ttl-active", nil, testToken, true)
	if status != http.StatusOK || got["expires_at"] != future {
		t.Fatalf("expected 200 with expires_at=%q, got %d %+v", future, status, got)
	}

	past := "2020-01-01T00:00:00Z"
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "api-ttl-expired", "bucket": "team", "scope": "ops",
		"title": "Expired TTL", "content": "No longer valid.",
		"expires_at": past,
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("expected 201 creating expired memory, got %d", status)
	}

	status, _, _ = env.doJSON(http.MethodGet, "/memories/api-ttl-expired", nil, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for expired memory, got %d", status)
	}

	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "Bad TTL", "content": "Invalid date.",
		"expires_at": "not-a-timestamp",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid expires_at, got %d", status)
	}
}

func (e *testEnv) doJSONWithHeaders(method, path string, body any, headers map[string]string) (int, map[string]any, http.Header) {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.apiSrv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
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
		e.t.Fatalf("http do %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		e.t.Fatalf("decode response JSON (%d %s): %v; body=%s", resp.StatusCode, path, err, string(rawResp))
	}
	return resp.StatusCode, decoded, resp.Header
}

func TestAccessTrackingEmptyQueryAndNoTrackHeader(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	status, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "no-track-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Staleness note",
		"content": "Empty query list and no-track batch reads must not bump access counts.",
		"tags":    []string{"ops"},
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("seed create status=%d want 201", status)
	}

	// Empty-query listing via ?q= and without q must not mutate access_count or last_accessed_at.
	for _, path := range []string{"/memories/search?q=", "/memories/search"} {
		st, body, _ := env.doJSON(http.MethodGet, path, nil, testToken, true)
		if st != http.StatusOK || body["mode"] != "recent" || body["count"] != float64(1) {
			t.Fatalf("GET %s unexpected response: %d %+v", path, st, body)
		}
	}

	noTrackHeaders := map[string]string{"X-Holt-No-Track": "1"}

	// Batch read with X-Holt-No-Track: 1 must not mutate access_count or last_accessed_at.
	status, batchResp, _ := env.doJSONWithHeaders(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"no-track-1"},
	}, noTrackHeaders)
	if status != http.StatusOK || batchResp["count"] != float64(1) {
		t.Fatalf("no-track batch failed: %d %+v", status, batchResp)
	}
	mem := batchResp["memories"].([]any)[0].(map[string]any)
	if mem["access_count"] != float64(0) || mem["last_accessed_at"] != nil {
		t.Fatalf("expected untouched memory after empty search + no-track batch, got %+v", mem)
	}

	// Non-empty search and single GET with X-Holt-No-Track: 1 must also skip tracking.
	status, _, _ = env.doJSONWithHeaders(http.MethodGet, "/memories/search?q=staleness", nil, noTrackHeaders)
	if status != http.StatusOK {
		t.Fatalf("no-track search status=%d want 200", status)
	}
	status, got, _ := env.doJSONWithHeaders(http.MethodGet, "/memories/no-track-1", nil, noTrackHeaders)
	if status != http.StatusOK {
		t.Fatalf("no-track get status=%d want 200", status)
	}
	if got["access_count"] != float64(0) || got["last_accessed_at"] != nil {
		t.Fatalf("expected access_count=0 and nil last_accessed_at, got %+v", got)
	}

	// Tracked batch read without opt-out header increments access_count and sets last_accessed_at.
	status, trackedBatch, _ := env.doJSON(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"no-track-1"},
	}, testToken, true)
	if status != http.StatusOK || trackedBatch["count"] != float64(1) {
		t.Fatalf("tracked batch failed: %d %+v", status, trackedBatch)
	}
	trackedMem := trackedBatch["memories"].([]any)[0].(map[string]any)
	if trackedMem["access_count"] != float64(1) || trackedMem["last_accessed_at"] == nil {
		t.Fatalf("expected tracked batch to set access_count=1 and last_accessed_at, got %+v", trackedMem)
	}
	recordedAt := trackedMem["last_accessed_at"].(string)

	// Re-checking with X-Holt-No-Track: 1 preserves access_count and last_accessed_at.
	status, batchAfter, _ := env.doJSONWithHeaders(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"no-track-1"},
	}, noTrackHeaders)
	if status != http.StatusOK {
		t.Fatalf("second no-track batch status=%d want 200", status)
	}
	afterMem := batchAfter["memories"].([]any)[0].(map[string]any)
	if afterMem["access_count"] != float64(1) || afterMem["last_accessed_at"] != recordedAt {
		t.Fatalf("expected access_count=1 and last_accessed_at=%q preserved, got %+v", recordedAt, afterMem)
	}
}

func TestSearchAndIndexRRFRRecencyAndMentionsHTTP(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	// Create memory with mentions.
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-ment-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Release owner",
		"content": "Alice reviewed 0ttr-hq/holt with @bob.",
		"tags":    []string{"release"},
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create with mentions status=%d want 201", status)
	}
	if _, ok := created["mentions"].([]any); !ok {
		t.Fatalf("expected mentions array on create response, got %+v", created)
	}

	// Create memory without mentions -> key omitted.
	status, createdEmpty, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-ment-empty",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "short note",
		"content": "always check everything carefully",
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create without mentions status=%d want 201", status)
	}
	if _, exists := createdEmpty["mentions"]; exists {
		t.Fatalf("expected mentions omitted when empty, got %+v", createdEmpty)
	}

	// GET /memories/<id> includes mentions when present and omits when empty.
	status, got, _ := env.doJSON(http.MethodGet, "/memories/http-ment-1", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("GET http-ment-1 status=%d", status)
	}
	if _, ok := got["mentions"].([]any); !ok {
		t.Fatalf("expected mentions on GET /memories/http-ment-1, got %+v", got)
	}
	status, gotEmpty, _ := env.doJSON(http.MethodGet, "/memories/http-ment-empty", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("GET http-ment-empty status=%d", status)
	}
	if _, exists := gotEmpty["mentions"]; exists {
		t.Fatalf("expected mentions omitted on empty GET, got %+v", gotEmpty)
	}

	// GET /memories/search with rrf_k & recency_half_life_days ranks mention hit first and omits empty mentions.
	status, searchRes, _ := env.doJSON(http.MethodGet, "/memories/search?q=0ttr-hq/holt&bucket=team&rrf_k=10&recency_half_life_days=30", nil, testToken, true)
	if status != http.StatusOK || searchRes["count"] != float64(2) {
		t.Fatalf("search with rrf_k/recency failed: %d %+v", status, searchRes)
	}
	results := searchRes["results"].([]any)
	sr := results[0].(map[string]any)
	if sr["id"] != "http-ment-1" {
		t.Fatalf("unexpected top search result: %+v", sr)
	}
	if _, ok := sr["mentions"].([]any); !ok {
		t.Fatalf("expected mentions in top search result, got %+v", sr)
	}
	srEmpty := results[1].(map[string]any)
	if srEmpty["id"] != "http-ment-empty" {
		t.Fatalf("unexpected second search result: %+v", srEmpty)
	}
	if _, exists := srEmpty["mentions"]; exists {
		t.Fatalf("expected mentions omitted in empty search result, got %+v", srEmpty)
	}

	// GET /memories/index with rrf_k & recency_half_life_days ranks mention hit first and omits empty mentions.
	status, idxRes, _ := env.doJSON(http.MethodGet, "/memories/index?q=0ttr-hq/holt&bucket=team&rrf_k=10&recency_half_life_days=30", nil, testToken, true)
	if status != http.StatusOK || idxRes["count"] != float64(2) {
		t.Fatalf("index with rrf_k/recency failed: %d %+v", status, idxRes)
	}
	items := idxRes["items"].([]any)
	item := items[0].(map[string]any)
	if item["id"] != "http-ment-1" {
		t.Fatalf("unexpected top index item: %+v", item)
	}
	if _, ok := item["mentions"].([]any); !ok {
		t.Fatalf("expected mentions in top index item, got %+v", item)
	}
	itemEmpty := items[1].(map[string]any)
	if itemEmpty["id"] != "http-ment-empty" {
		t.Fatalf("unexpected second index item: %+v", itemEmpty)
	}
	if _, exists := itemEmpty["mentions"]; exists {
		t.Fatalf("expected mentions omitted in empty index item, got %+v", itemEmpty)
	}

	// Invalid query params return 400 on both endpoints.
	for _, path := range []string{
		"/memories/search?q=test&rrf_k=0",
		"/memories/search?q=test&rrf_k=-5",
		"/memories/search?q=test&rrf_k=abc",
		"/memories/search?q=test&recency_half_life_days=-1",
		"/memories/search?q=test&recency_half_life_days=NaN",
		"/memories/search?q=test&recency_half_life_days=abc",
		"/memories/index?q=test&rrf_k=0",
		"/memories/index?q=test&rrf_k=-2",
		"/memories/index?q=test&rrf_k=abc",
		"/memories/index?q=test&recency_half_life_days=-1",
		"/memories/index?q=test&recency_half_life_days=Inf",
		"/memories/index?q=test&recency_half_life_days=abc",
	} {
		st, _, _ := env.doJSON(http.MethodGet, path, nil, testToken, true)
		if st != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d, want 400", path, st)
		}
	}
}

func TestProvenanceAndDedupOptionsHTTP(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	// Create memory with provenance fields.
	verifiedAt := "2026-03-15T10:00:00Z"
	status, first, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":         "team",
		"scope":          "backend",
		"title":          "SQLite setup",
		"content":        "Use SQLite WAL mode for database storage.",
		"tags":           []string{"sqlite"},
		"source_ref":     "docs/db.md",
		"author_profile": "alice",
		"verified_at":    verifiedAt,
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create first status=%d body=%+v", status, first)
	}
	if first["source_ref"] != "docs/db.md" || first["author_profile"] != "alice" || first["verified_at"] != verifiedAt {
		t.Fatalf("unexpected provenance on create: %+v", first)
	}
	firstID := first["id"].(string)

	// Near-duplicate write with dedup_mode=link creates linked record.
	status, linked, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":          "team",
		"scope":           "backend",
		"title":           "SQLite WAL note",
		"content":         "SQLite database storage uses WAL mode.",
		"source_ref":      "docs/ops.md",
		"author_profile":  "bob",
		"dedup_threshold": 0.90,
		"dedup_mode":      "link",
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create linked status=%d body=%+v", status, linked)
	}
	if linked["deduplicated"] != true || linked["related_id"] != firstID {
		t.Fatalf("expected linked dedup referencing %q, got %+v", firstID, linked)
	}
	if sim, ok := linked["dedup_similarity"].(float64); !ok || sim <= 0.90 {
		t.Fatalf("expected dedup_similarity > 0.90, got %+v", linked["dedup_similarity"])
	}
	linkedID := linked["id"].(string)

	// Verify GET /memories/<id>, POST /memories/batch, and GET /memories/search return provenance & related_id.
	status, got, _ := env.doJSON(http.MethodGet, "/memories/"+linkedID, nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("GET linked status=%d", status)
	}
	if got["source_ref"] != "docs/ops.md" || got["author_profile"] != "bob" || got["related_id"] != firstID || got["verified_at"] == nil {
		t.Fatalf("unexpected GET provenance/related_id: %+v", got)
	}

	status, batch, _ := env.doJSON(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{firstID, linkedID},
	}, testToken, true)
	if status != http.StatusOK || batch["count"] != float64(2) {
		t.Fatalf("batch get failed: %d %+v", status, batch)
	}
	mems := batch["memories"].([]any)
	m0 := mems[0].(map[string]any)
	m1 := mems[1].(map[string]any)
	if m0["source_ref"] != "docs/db.md" || m0["author_profile"] != "alice" || m0["verified_at"] != verifiedAt {
		t.Fatalf("unexpected batch[0] provenance: %+v", m0)
	}
	if m1["source_ref"] != "docs/ops.md" || m1["author_profile"] != "bob" || m1["related_id"] != firstID {
		t.Fatalf("unexpected batch[1] provenance: %+v", m1)
	}

	status, searchRes, _ := env.doJSON(http.MethodGet, "/memories/search?q=SQLite&bucket=team&scope=backend", nil, testToken, true)
	if status != http.StatusOK || searchRes["count"] != float64(2) {
		t.Fatalf("search failed: %d %+v", status, searchRes)
	}
	foundLinked := false
	for _, rawItem := range searchRes["results"].([]any) {
		item := rawItem.(map[string]any)
		if item["id"] == linkedID {
			foundLinked = true
			if item["source_ref"] != "docs/ops.md" || item["author_profile"] != "bob" || item["related_id"] != firstID {
				t.Fatalf("unexpected search provenance/related_id: %+v", item)
			}
		}
	}
	if !foundLinked {
		t.Fatalf("linked record not found in search results: %+v", searchRes)
	}

	// 400 Bad Request for invalid verified_at, dedup_threshold, dedup_mode.
	badPayloads := []map[string]any{
		{
			"bucket": "team", "title": "Bad ts", "content": "C",
			"verified_at": "not-a-timestamp",
		},
		{
			"bucket": "team", "title": "Bad thresh high", "content": "C",
			"dedup_threshold": 1.5,
		},
		{
			"bucket": "team", "title": "Bad thresh low", "content": "C",
			"dedup_threshold": -0.1,
		},
		{
			"bucket": "team", "title": "Bad mode", "content": "C",
			"dedup_mode": "overwrite",
		},
	}
	for _, payload := range badPayloads {
		st, _, _ := env.doJSON(http.MethodPost, "/memories", payload, testToken, true)
		if st != http.StatusBadRequest {
			t.Fatalf("expected 400 for payload %+v, got %d", payload, st)
		}
	}

	// 400 Bad Request when RequireProvenance is enabled and provenance is missing.
	env.store.SetRequireProvenance(true)
	st, errBody, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "No prov", "content": "Missing provenance.",
	}, testToken, true)
	if st != http.StatusBadRequest || !strings.Contains(errBody["error"].(string), "source_ref") {
		t.Fatalf("expected 400 missing source_ref, got %d %+v", st, errBody)
	}
	st, errBody, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "No author", "content": "Missing author.",
		"source_ref": "docs/x.md",
	}, testToken, true)
	if st != http.StatusBadRequest || !strings.Contains(errBody["error"].(string), "author_profile") {
		t.Fatalf("expected 400 missing author_profile, got %d %+v", st, errBody)
	}
	st, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket": "team", "title": "Has prov", "content": "Complete provenance.",
		"source_ref": "docs/x.md", "author_profile": "alice",
	}, testToken, true)
	if st != http.StatusCreated {
		t.Fatalf("expected 201 with full provenance, got %d", st)
	}
}

func TestBiTemporalTiersSupersedeAndArchiveHTTP(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	env.store.SetDedupThreshold(0)

	t1 := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 7, 10, 0, 0, 0, 0, time.UTC)

	env.store.SetNowFunc(func() time.Time { return t1 })

	// Create operational memory v1 with explicit valid_at.
	status, v1, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":       "http-bt-v1",
		"bucket":   "team",
		"scope":    "ops",
		"tier":     "operational",
		"title":    "Deploy region v1",
		"content":  "Primary deploy region is us-east-1.",
		"valid_at": t1.Format(time.RFC3339),
	}, testToken, true)
	if status != http.StatusCreated || v1["tier"] != "operational" || v1["valid_at"] != t1.Format(time.RFC3339) {
		t.Fatalf("create v1 failed: %d %+v", status, v1)
	}

	// Create ephemeral stale memory at t1 (to be archived at t3).
	status, stale, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-bt-stale",
		"bucket":  "team",
		"scope":   "ops",
		"tier":    "ephemeral",
		"title":   "Temporary deploy note",
		"content": "Deploy canary check for us-east-1.",
	}, testToken, true)
	if status != http.StatusCreated || stale["tier"] != "ephemeral" {
		t.Fatalf("create stale failed: %d %+v", status, stale)
	}

	// Create v2 superseding v1 via supersedes_id at t2.
	env.store.SetNowFunc(func() time.Time { return t2 })
	status, v2, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":            "http-bt-v2",
		"bucket":        "team",
		"scope":         "ops",
		"tier":          "world-fact",
		"title":         "Deploy region v2",
		"content":       "Primary deploy region moved to us-west-2.",
		"supersedes_id": "http-bt-v1",
	}, testToken, true)
	if status != http.StatusCreated || v2["tier"] != "world-fact" || v2["related_id"] != "http-bt-v1" {
		t.Fatalf("create v2 superseding v1 failed: %d %+v", status, v2)
	}

	// Default search excludes superseded v1.
	status, searchDef, _ := env.doJSON(http.MethodGet, "/memories/search?q=deploy+region&bucket=team&tier=world-fact", nil, testToken, true)
	if status != http.StatusOK || searchDef["count"] != float64(1) {
		t.Fatalf("tier=world-fact search failed: %d %+v", status, searchDef)
	}
	r0 := searchDef["results"].([]any)[0].(map[string]any)
	if r0["id"] != "http-bt-v2" || r0["tier"] != "world-fact" {
		t.Fatalf("unexpected world-fact search result: %+v", r0)
	}

	// Point-in-time search as_of between t1 and t2 returns v1.
	asOfMid := url.QueryEscape("2026-02-01T00:00:00Z")
	status, searchAsOf, _ := env.doJSON(http.MethodGet, "/memories/search?q=deploy+region&bucket=team&tier=operational&as_of="+asOfMid, nil, testToken, true)
	if status != http.StatusOK || searchAsOf["count"] != float64(1) {
		t.Fatalf("as_of search failed: %d %+v", status, searchAsOf)
	}
	if searchAsOf["results"].([]any)[0].(map[string]any)["id"] != "http-bt-v1" {
		t.Fatalf("expected http-bt-v1 at as_of mid, got %+v", searchAsOf)
	}

	// Index with include_invalid=true returns both v1 and v2 for deploy region.
	status, idxInc, _ := env.doJSON(http.MethodGet, "/memories/index?q=Primary+deploy+region&bucket=team&include_invalid=true", nil, testToken, true)
	if status != http.StatusOK || idxInc["count"].(float64) < 2 {
		t.Fatalf("index include_invalid=true failed: %d %+v", status, idxInc)
	}

	// POST /memories/{id}/supersede with empty body sets invalid_at to now.
	status, supResp, _ := env.doJSON(http.MethodPost, "/memories/http-bt-v2/supersede", nil, testToken, true)
	if status != http.StatusOK || supResp["invalid_at"] != t2.Format(time.RFC3339) {
		t.Fatalf("POST /memories/{id}/supersede failed: %d %+v", status, supResp)
	}

	// POST /memories/{id}/supersede for missing id returns 404.
	status, _, _ = env.doJSON(http.MethodPost, "/memories/missing-id/supersede", map[string]any{}, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for supersede missing id, got %d", status)
	}

	// Advance clock to t3 (> 90 days after t1) and call POST /memories/archive with empty body.
	env.store.SetNowFunc(func() time.Time { return t3 })
	status, archResp, _ := env.doJSON(http.MethodPost, "/memories/archive", nil, testToken, true)
	if status != http.StatusOK || archResp["archived_count"] != float64(1) || archResp["inactive_days"] != float64(90) {
		t.Fatalf("POST /memories/archive failed: %d %+v", status, archResp)
	}

	// Default search excludes archived memory; include_archived=1 retrieves it.
	status, searchNoArch, _ := env.doJSON(http.MethodGet, "/memories/search?q=canary&bucket=team", nil, testToken, true)
	if status != http.StatusOK || searchNoArch["count"] != float64(0) {
		t.Fatalf("expected 0 results for archived memory by default, got %d %+v", status, searchNoArch)
	}
	status, searchWithArch, _ := env.doJSON(http.MethodGet, "/memories/search?q=canary&bucket=team&include_archived=1", nil, testToken, true)
	if status != http.StatusOK || searchWithArch["count"] != float64(1) {
		t.Fatalf("expected 1 result with include_archived=1, got %d %+v", status, searchWithArch)
	}

	// Invalid tier and as_of return 400.
	for _, path := range []string{
		"/memories/search?q=deploy&tier=bogus",
		"/memories/search?q=deploy&as_of=not-a-timestamp",
		"/memories/index?tier=bogus",
		"/memories/index?as_of=not-a-timestamp",
	} {
		st, _, _ := env.doJSON(http.MethodGet, path, nil, testToken, true)
		if st != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d want 400", path, st)
		}
	}
}

func TestAPITelemetryHook(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry-api.db")
	st, err := store.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var recorded []string
	handler := NewServer(st, testToken, nil, WithTelemetry(func(event string) {
		recorded = append(recorded, event)
	}))
	srv := httptest.NewServer(handler)
	defer srv.Close()

	env := &testEnv{t: t, apiSrv: srv, store: st, dbPath: dbPath}

	const secretTitle = "Private payroll credentials"
	const secretContent = "Secret token sk-live-998877 for alice@example.com"

	// Unauthorized request must not emit telemetry.
	status, _, _ := env.doJSON(http.MethodGet, "/memories/search?q=secret", nil, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", status)
	}

	// Create (201) -> api.memory_create
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "tel-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   secretTitle,
		"content": secretContent,
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create status=%d want 201", status)
	}

	// Update (200) -> api.memory_update
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "tel-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   secretTitle,
		"content": secretContent + " updated",
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("update status=%d want 200", status)
	}

	// Search -> api.memory_search
	status, _, _ = env.doJSON(http.MethodGet, "/memories/search?q=payroll", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("search status=%d want 200", status)
	}

	// Index -> api.memory_index
	status, _, _ = env.doJSON(http.MethodGet, "/memories/index?bucket=team", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("index status=%d want 200", status)
	}

	// Batch -> api.memory_batch
	status, _, _ = env.doJSON(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"tel-1"},
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("batch status=%d want 200", status)
	}

	// Analytics -> api.analytics
	status, _, _ = env.doJSON(http.MethodGet, "/analytics", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("analytics status=%d want 200", status)
	}

	// Sync snapshot -> api.sync_snapshot
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/sync/snapshot", nil)
	if err != nil {
		t.Fatalf("new snapshot request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /sync/snapshot: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("snapshot status=%d want 200", resp.StatusCode)
	}

	// Delete -> api.memory_delete
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/tel-1", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("delete status=%d want 200", status)
	}

	// Deleting nonexistent memory (404) must not record delete.
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/tel-1", nil, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("second delete status=%d want 404", status)
	}

	want := []string{
		telemetry.EventAPIMemoryCreate,
		telemetry.EventAPIMemoryUpdate,
		telemetry.EventAPIMemorySearch,
		telemetry.EventAPIMemoryIndex,
		telemetry.EventAPIMemoryBatch,
		telemetry.EventAPIAnalytics,
		telemetry.EventAPISyncSnapshot,
		telemetry.EventAPIMemoryDelete,
	}
	if len(recorded) != len(want) {
		t.Fatalf("recorded events=%v want %v", recorded, want)
	}
	for i := range want {
		if recorded[i] != want[i] {
			t.Fatalf("recorded[%d]=%q want %q (all=%v)", i, recorded[i], want[i], recorded)
		}
		if !telemetry.IsAllowedEvent(recorded[i]) {
			t.Fatalf("recorded non-allowlisted event %q", recorded[i])
		}
	}
	joined := strings.Join(recorded, " ")
	for _, forbidden := range []string{secretTitle, secretContent, "tel-1", "payroll", "alice@example.com"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("telemetry events leaked content %q: %v", forbidden, recorded)
		}
	}
}
