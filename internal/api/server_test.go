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
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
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
			"title": "WAL mode settings", "content": strings.Repeat("Use WAL mode for concurrent reads. ", 10),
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
	if !strings.HasSuffix(firstItem["summary"].(string), "...") {
		t.Fatalf("expected truncated summary: %+v", firstItem)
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
	lora := analytics["lora_candidates"].([]any)
	if len(lora) != 2 {
		t.Fatalf("expected 2 lora candidates, got %d", len(lora))
	}
	topCandidate := lora[0].(map[string]any)
	if topCandidate["id"] != "rec-1" || topCandidate["content"] == "" {
		t.Fatalf("unexpected top lora candidate: %+v", topCandidate)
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

	// Empty q returns mode=recent with 0 scores and increments access_count.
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

func TestPatchMemoryPartialUpdate(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "holt.db")
	env := newTestEnv(t, dbPath, testToken)

	// Seed a memory with known content and embedding.
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id": "patch-1", "bucket": "team", "scope": "backend",
		"title": "Original title", "content": "Original sqlite content for FTS5 indexing.",
		"tags": []string{"sqlite", "ops"}, "source_harness": "cli",
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("expected 201, got %d %+v", status, created)
	}
	if created["embedded"] != true {
		t.Fatalf("expected initial embedding, got embedded=%v", created["embedded"])
	}
	origContent := created["content"].(string)

	// --- AC1: PATCH with only tags updates tags without touching content ---
	status, patched, _ := env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"tags": []string{"sqlite", "ops", "patched"},
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("expected 200 on tags-only patch, got %d %+v", status, patched)
	}
	if patched["content"] != origContent {
		t.Fatalf("content changed on tags-only patch: got %q want %q", patched["content"], origContent)
	}
	patchedTags := patched["tags"].([]any)
	if len(patchedTags) != 3 || patchedTags[2] != "patched" {
		t.Fatalf("unexpected tags after patch: %+v", patchedTags)
	}
	// occurrence_count should increment (was 1, now 2).
	if patched["occurrence_count"] != float64(2) {
		t.Fatalf("expected occurrence_count=2, got %v", patched["occurrence_count"])
	}

	// --- AC3: Embedding unchanged if content unchanged ---
	if patched["embedded"] != true {
		t.Fatalf("expected embedding preserved on tags-only patch, got embedded=%v", patched["embedded"])
	}

	// --- AC2: FTS5 reflects the change (new tag is searchable) ---
	status, searchRes, _ := env.doJSON(http.MethodGet, "/memories/search?q=patched&bucket=team", nil, testToken, true)
	if status != http.StatusOK || searchRes["count"] != float64(1) {
		t.Fatalf("expected 1 search result for new tag, got %d %+v", status, searchRes)
	}
	results := searchRes["results"].([]any)
	if results[0].(map[string]any)["id"] != "patch-1" {
		t.Fatalf("expected patch-1 in search results, got %+v", results)
	}

	// --- AC4: Partial update of title only ---
	status, titlePatch, _ := env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"title": "Updated title",
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("expected 200 on title-only patch, got %d", status)
	}
	if titlePatch["title"] != "Updated title" || titlePatch["content"] != origContent {
		t.Fatalf("title patch failed: %+v", titlePatch)
	}
	if titlePatch["occurrence_count"] != float64(3) {
		t.Fatalf("expected occurrence_count=3, got %v", titlePatch["occurrence_count"])
	}

	// FTS5: search by new title.
	status, titleSearch, _ := env.doJSON(http.MethodGet, "/memories/search?q=Updated+title", nil, testToken, true)
	if status != http.StatusOK || titleSearch["count"] != float64(1) {
		t.Fatalf("expected title searchable after patch: %d %+v", status, titleSearch)
	}

	// --- AC4: Partial update of content only (triggers re-embed) ---
	status, contentPatch, _ := env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"content": "New deployment terraform content for infrastructure.",
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("expected 200 on content-only patch, got %d", status)
	}
	if contentPatch["content"] != "New deployment terraform content for infrastructure." {
		t.Fatalf("content not updated: %+v", contentPatch)
	}
	if contentPatch["embedded"] != true {
		t.Fatalf("expected re-embedding on content change, got embedded=%v", contentPatch["embedded"])
	}

	// FTS5: search by new content.
	status, contentSearch, _ := env.doJSON(http.MethodGet, "/memories/search?q=terraform+infrastructure", nil, testToken, true)
	if status != http.StatusOK || contentSearch["count"] != float64(1) {
		t.Fatalf("expected new content searchable: %d %+v", status, contentSearch)
	}

	// --- AC4: Partial update of scope ---
	status, scopePatch, _ := env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"scope": "frontend",
	}, testToken, true)
	if status != http.StatusOK || scopePatch["scope"] != "frontend" {
		t.Fatalf("scope patch failed: %d %+v", status, scopePatch)
	}

	// --- AC4: Partial update of bucket ---
	status, bucketPatch, _ := env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"bucket": "personal",
	}, testToken, true)
	if status != http.StatusOK || bucketPatch["bucket"] != "personal" {
		t.Fatalf("bucket patch failed: %d %+v", status, bucketPatch)
	}

	// --- Error cases ---

	// PATCH nonexistent memory returns 404.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/nonexistent", map[string]any{
		"title": "Nope",
	}, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent memory patch, got %d", status)
	}

	// PATCH with empty body returns 400.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty patch, got %d", status)
	}

	// PATCH with invalid bucket returns 400.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"bucket": "invalid",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid bucket in patch, got %d", status)
	}

	// PATCH with empty title returns 400.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"title": "",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty title in patch, got %d", status)
	}

	// PATCH with empty content returns 400.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"content": "",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty content in patch, got %d", status)
	}

	// PATCH with metadata-only (removed field) returns 400 since no recognized field is set.
	status, _, _ = env.doJSON(http.MethodPatch, "/memories/patch-1", map[string]any{
		"metadata": "some value",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for metadata-only patch (unrecognized field), got %d", status)
	}
}
