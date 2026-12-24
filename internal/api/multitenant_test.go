package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/tenant"
	_ "modernc.org/sqlite"
)

const testAdminToken = "test-admin-secret-token-98765"

type mtTestEnv struct {
	t      *testing.T
	dir    string
	mgr    *tenant.Manager
	ollama *httptest.Server
	apiSrv *httptest.Server
}

func newMTTestEnv(t *testing.T, adminToken string, limiter *tenant.Limiter) *mtTestEnv {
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

	dir := t.TempDir()
	embedder := embed.NewOllamaEmbedder(ollama.URL+"/api/embed", "nomic-embed-text", 2*time.Second)
	mgr, err := tenant.Open(tenant.Config{
		TenantsDir:         dir,
		Embedder:           embedder,
		DefaultMaxMemories: 1000,
		DefaultRPM:         60,
		DefaultBurst:       20,
	})
	if err != nil {
		ollama.Close()
		t.Fatalf("tenant.Open: %v", err)
	}

	var opts []Option
	if limiter != nil {
		opts = append(opts, WithRateLimiter(limiter))
	}
	handler := NewMultiTenantServer(mgr, adminToken, nil, opts...)
	apiSrv := httptest.NewServer(handler)

	env := &mtTestEnv{
		t:      t,
		dir:    dir,
		mgr:    mgr,
		ollama: ollama,
		apiSrv: apiSrv,
	}
	t.Cleanup(func() {
		apiSrv.Close()
		_ = mgr.Close()
		ollama.Close()
	})
	return env
}

func (e *mtTestEnv) doJSON(method, path string, body any, token string) (int, map[string]any, http.Header) {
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
	if token != "" {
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
		e.t.Fatalf("decode JSON (%d %s): %v; body=%s", resp.StatusCode, path, err, string(rawResp))
	}
	return resp.StatusCode, decoded, resp.Header
}

func (e *mtTestEnv) createTenantViaAdmin(payload map[string]any) (tenantID, apiKey, keyID string) {
	e.t.Helper()
	status, body, _ := e.doJSON(http.MethodPost, "/admin/tenants", payload, testAdminToken)
	if status != http.StatusCreated {
		e.t.Fatalf("POST /admin/tenants status=%d want 201; body=%+v", status, body)
	}
	tObj := body["tenant"].(map[string]any)
	kObj := body["api_key"].(map[string]any)
	return tObj["id"].(string), kObj["key"].(string), kObj["id"].(string)
}

func TestMultiTenantHealthzAndCrossTenantIsolation(t *testing.T) {
	env := newMTTestEnv(t, testAdminToken, nil)

	// Healthz returns multi-tenant mode without auth.
	status, health, _ := env.doJSON(http.MethodGet, "/healthz", nil, "")
	if status != http.StatusOK || health["status"] != "ok" || health["mode"] != "multi-tenant" {
		t.Fatalf("unexpected healthz: status=%d body=%+v", status, health)
	}

	_, keyA, _ := env.createTenantViaAdmin(map[string]any{"id": "tenant-a", "name": "Tenant A"})
	_, keyB, _ := env.createTenantViaAdmin(map[string]any{"id": "tenant-b", "name": "Tenant B"})

	// Tenant A creates two memories.
	st1, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "shared-id-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Alpha database runbook",
		"content": "Tenant A sqlite deployment instructions.",
		"tags":    []string{"sqlite", "alpha"},
	}, keyA)
	st2, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "only-a-2",
		"bucket":  "personal",
		"scope":   "global",
		"title":   "Alpha secret",
		"content": "Exclusive sqlite note for tenant A.",
		"tags":    []string{"sqlite"},
	}, keyA)
	if st1 != http.StatusCreated || st2 != http.StatusCreated {
		t.Fatalf("Tenant A create statuses=%d,%d want 201,201", st1, st2)
	}

	// Tenant B creates a memory with a distinct title (and can even reuse IDs in its own isolated DB).
	stB, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "only-b-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Beta database runbook",
		"content": "Tenant B sqlite deployment instructions.",
		"tags":    []string{"sqlite", "beta"},
	}, keyB)
	if stB != http.StatusCreated {
		t.Fatalf("Tenant B create status=%d want 201", stB)
	}

	// GET /memories/{id}: Tenant B cannot read Tenant A's memory.
	status, _, _ = env.doJSON(http.MethodGet, "/memories/only-a-2", nil, keyB)
	if status != http.StatusNotFound {
		t.Fatalf("Tenant B GET Tenant A memory status=%d want 404", status)
	}
	status, gotA, _ := env.doJSON(http.MethodGet, "/memories/only-a-2", nil, keyA)
	if status != http.StatusOK || gotA["title"] != "Alpha secret" {
		t.Fatalf("Tenant A GET own memory failed: %d %+v", status, gotA)
	}

	// GET /memories/search: isolated per tenant.
	status, searchA, _ := env.doJSON(http.MethodGet, "/memories/search?q=sqlite", nil, keyA)
	if status != http.StatusOK || searchA["count"] != float64(2) {
		t.Fatalf("Tenant A search expected 2, got %d %+v", status, searchA)
	}
	status, searchB, _ := env.doJSON(http.MethodGet, "/memories/search?q=sqlite", nil, keyB)
	if status != http.StatusOK || searchB["count"] != float64(1) {
		t.Fatalf("Tenant B search expected 1, got %d %+v", status, searchB)
	}

	// GET /memories/index: isolated per tenant.
	status, idxA, _ := env.doJSON(http.MethodGet, "/memories/index", nil, keyA)
	if status != http.StatusOK || idxA["total"] != float64(2) {
		t.Fatalf("Tenant A index expected total=2, got %d %+v", status, idxA)
	}
	status, idxB, _ := env.doJSON(http.MethodGet, "/memories/index", nil, keyB)
	if status != http.StatusOK || idxB["total"] != float64(1) {
		t.Fatalf("Tenant B index expected total=1, got %d %+v", status, idxB)
	}

	// POST /memories/batch: Tenant B cannot batch-fetch Tenant A's IDs.
	status, batchB, _ := env.doJSON(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"only-a-2", "only-b-1"},
	}, keyB)
	if status != http.StatusOK || batchB["count"] != float64(1) {
		t.Fatalf("Tenant B batch expected 1 memory, got %d %+v", status, batchB)
	}
	missing := batchB["missing"].([]any)
	if len(missing) != 1 || missing[0] != "only-a-2" {
		t.Fatalf("Tenant B batch expected only-a-2 in missing, got %+v", missing)
	}

	// DELETE /memories/{id}: Tenant B cannot delete Tenant A's memory.
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/only-a-2", nil, keyB)
	if status != http.StatusNotFound {
		t.Fatalf("Tenant B DELETE Tenant A memory status=%d want 404", status)
	}
	// Verify Tenant A's memory is still intact.
	status, _, _ = env.doJSON(http.MethodGet, "/memories/only-a-2", nil, keyA)
	if status != http.StatusOK {
		t.Fatalf("Tenant A memory should still exist, got %d", status)
	}

	// GET /analytics: isolated per tenant.
	status, anaB, _ := env.doJSON(http.MethodGet, "/analytics", nil, keyB)
	if status != http.StatusOK || anaB["total_memories"] != float64(1) {
		t.Fatalf("Tenant B analytics expected 1 memory, got %d %+v", status, anaB)
	}

	// GET /sync/snapshot: Tenant B snapshot only contains Tenant B's 1 memory.
	req, err := http.NewRequest(http.MethodGet, env.apiSrv.URL+"/sync/snapshot", nil)
	if err != nil {
		t.Fatalf("new snapshot req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+keyB)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /sync/snapshot: %v", err)
	}
	snapBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Holt-Memories-Count") != "1" {
		t.Fatalf("Tenant B snapshot unexpected: status=%d count=%q", resp.StatusCode, resp.Header.Get("X-Holt-Memories-Count"))
	}

	snapPath := filepath.Join(t.TempDir(), "tenant-b-snap.db")
	if err := os.WriteFile(snapPath, snapBytes, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	snapDB, err := sql.Open("sqlite", snapPath)
	if err != nil {
		t.Fatalf("open snapshot db: %v", err)
	}
	defer snapDB.Close()

	var snapIDs []string
	rows, err := snapDB.Query("SELECT id FROM memories")
	if err != nil {
		t.Fatalf("query snapshot memories: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan id: %v", err)
		}
		snapIDs = append(snapIDs, id)
	}
	_ = rows.Close()
	if len(snapIDs) != 1 || snapIDs[0] != "only-b-1" {
		t.Fatalf("Tenant B snapshot leaked or missed memories: %+v", snapIDs)
	}
}

func TestMultiTenantAuthFailures(t *testing.T) {
	env := newMTTestEnv(t, testAdminToken, nil)
	_, key, keyID := env.createTenantViaAdmin(map[string]any{"id": "auth-t", "name": "Auth Tenant"})

	// Missing Authorization header on tenant route -> 401.
	status, _, _ := env.doJSON(http.MethodGet, "/memories/index", nil, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("missing auth status=%d want 401", status)
	}

	// Invalid API key -> 401.
	status, _, _ = env.doJSON(http.MethodGet, "/memories/index", nil, "holt_sk_"+strings.Repeat("f", 64))
	if status != http.StatusUnauthorized {
		t.Fatalf("invalid key status=%d want 401", status)
	}

	// Bad / missing admin token -> 401.
	status, _, _ = env.doJSON(http.MethodGet, "/admin/tenants", nil, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("missing admin token status=%d want 401", status)
	}
	status, _, _ = env.doJSON(http.MethodGet, "/admin/tenants", nil, "wrong-admin-token")
	if status != http.StatusUnauthorized {
		t.Fatalf("bad admin token status=%d want 401", status)
	}
	// Tenant key must NOT authorize admin routes.
	status, _, _ = env.doJSON(http.MethodGet, "/admin/tenants", nil, key)
	if status != http.StatusUnauthorized {
		t.Fatalf("tenant key on admin route status=%d want 401", status)
	}

	// Disabled tenant -> 403.
	status, _, _ = env.doJSON(http.MethodPatch, "/admin/tenants/auth-t", map[string]any{"disabled": true}, testAdminToken)
	if status != http.StatusOK {
		t.Fatalf("disable tenant status=%d want 200", status)
	}
	status, _, _ = env.doJSON(http.MethodGet, "/memories/index", nil, key)
	if status != http.StatusForbidden {
		t.Fatalf("disabled tenant status=%d want 403", status)
	}

	// Re-enable tenant, revoke key -> 401.
	status, _, _ = env.doJSON(http.MethodPatch, "/admin/tenants/auth-t", map[string]any{"disabled": false}, testAdminToken)
	if status != http.StatusOK {
		t.Fatalf("re-enable tenant status=%d want 200", status)
	}
	status, _, _ = env.doJSON(http.MethodDelete, "/admin/tenants/auth-t/keys/"+keyID, nil, testAdminToken)
	if status != http.StatusOK {
		t.Fatalf("revoke key status=%d want 200", status)
	}
	status, _, _ = env.doJSON(http.MethodGet, "/memories/index", nil, key)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked key status=%d want 401", status)
	}

	// Unconfigured admin token rejects admin endpoints with 401.
	noAdminEnv := newMTTestEnv(t, "", nil)
	status, errBody, _ := noAdminEnv.doJSON(http.MethodGet, "/admin/tenants", nil, "anything")
	if status != http.StatusUnauthorized || errBody["error"] != "admin token is not configured" {
		t.Fatalf("unconfigured admin token status=%d body=%+v", status, errBody)
	}
}

func TestMultiTenantRateLimiting(t *testing.T) {
	fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	limiter := tenant.NewLimiterWithClock(func() time.Time { return fixedNow })
	env := newMTTestEnv(t, testAdminToken, limiter)

	_, keyA, _ := env.createTenantViaAdmin(map[string]any{
		"id":               "rl-a",
		"name":             "Rate Limited A",
		"rate_limit_rpm":   30,
		"rate_limit_burst": 2,
	})
	_, keyB, _ := env.createTenantViaAdmin(map[string]any{
		"id":               "rl-b",
		"name":             "Rate Limited B",
		"rate_limit_rpm":   30,
		"rate_limit_burst": 2,
	})

	// 1st request allowed, remaining=1.
	st1, _, hdr1 := env.doJSON(http.MethodGet, "/memories/index", nil, keyA)
	if st1 != http.StatusOK {
		t.Fatalf("req 1 status=%d want 200", st1)
	}
	if hdr1.Get("X-RateLimit-Limit") != "30" || hdr1.Get("X-RateLimit-Remaining") != "1" || hdr1.Get("X-RateLimit-Reset") == "" {
		t.Fatalf("unexpected req 1 headers: %+v", hdr1)
	}

	// 2nd request allowed, remaining=0.
	st2, _, hdr2 := env.doJSON(http.MethodGet, "/memories/index", nil, keyA)
	if st2 != http.StatusOK || hdr2.Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("req 2 status=%d remaining=%q", st2, hdr2.Get("X-RateLimit-Remaining"))
	}

	// 3rd request rejected with 429, Retry-After >= 1, and X-RateLimit-* headers.
	st3, body3, hdr3 := env.doJSON(http.MethodGet, "/memories/index", nil, keyA)
	if st3 != http.StatusTooManyRequests || body3["error"] != "rate limit exceeded" {
		t.Fatalf("req 3 expected 429 rate limit exceeded, got %d %+v", st3, body3)
	}
	if hdr3.Get("X-RateLimit-Limit") != "30" || hdr3.Get("X-RateLimit-Remaining") != "0" || hdr3.Get("X-RateLimit-Reset") == "" {
		t.Fatalf("missing X-RateLimit-* headers on 429: %+v", hdr3)
	}
	retryAfter, err := strconv.Atoi(hdr3.Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Fatalf("invalid Retry-After header %q (err=%v)", hdr3.Get("Retry-After"), err)
	}

	// Tenant B is still allowed.
	stB, _, hdrB := env.doJSON(http.MethodGet, "/memories/index", nil, keyB)
	if stB != http.StatusOK || hdrB.Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("tenant B should not be rate limited: status=%d remaining=%q", stB, hdrB.Get("X-RateLimit-Remaining"))
	}
}

func TestMultiTenantQuotaEnforcement(t *testing.T) {
	env := newMTTestEnv(t, testAdminToken, nil)

	_, key, _ := env.createTenantViaAdmin(map[string]any{
		"id":           "quota-t",
		"name":         "Quota Tenant",
		"plan":         "free",
		"max_memories": 2,
	})

	// Create 2 memories up to quota.
	for _, id := range []string{"q1", "q2"} {
		st, _, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
			"id":      id,
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Mem " + id,
			"content": "Content " + id,
		}, key)
		if st != http.StatusCreated {
			t.Fatalf("create %s status=%d want 201", id, st)
		}
	}

	// Creating a 3rd new memory (without ID or with a brand-new ID) returns 402 Payment Required.
	st, body, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Over quota",
		"content": "Should be rejected",
	}, key)
	if st != http.StatusPaymentRequired {
		t.Fatalf("expected 402 Payment Required, got %d %+v", st, body)
	}
	if body["error"] != "memory quota exceeded" || body["limit"] != float64(2) || body["current"] != float64(2) || body["plan"] != "free" {
		t.Fatalf("unexpected 402 body: %+v", body)
	}

	// Updating an existing memory ID when at quota MUST succeed with 200 OK.
	st, updated, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "q1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Mem q1 updated",
		"content": "Updated content while at quota",
	}, key)
	if st != http.StatusOK || updated["title"] != "Mem q1 updated" {
		t.Fatalf("expected 200 updating existing ID at quota, got %d %+v", st, updated)
	}

	// Deleting a memory frees up quota so a new memory succeeds.
	st, _, _ = env.doJSON(http.MethodDelete, "/memories/q2", nil, key)
	if st != http.StatusOK {
		t.Fatalf("delete q2 status=%d want 200", st)
	}
	st, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "q3",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Mem q3",
		"content": "Allowed after delete",
	}, key)
	if st != http.StatusCreated {
		t.Fatalf("create q3 after delete status=%d want 201", st)
	}
}

func TestAdminEndpointsCRUDAndPathTraversal(t *testing.T) {
	env := newMTTestEnv(t, testAdminToken, nil)

	// Path traversal rejected on POST /admin/tenants and path-based routes.
	for _, badID := range []string{"../etc", "foo/bar", "UPPER", ".dot", "-dash"} {
		st, _, _ := env.doJSON(http.MethodPost, "/admin/tenants", map[string]any{
			"id":   badID,
			"name": "Bad",
		}, testAdminToken)
		if st != http.StatusBadRequest {
			t.Fatalf("POST /admin/tenants id=%q status=%d want 400", badID, st)
		}
	}

	// Encoded path traversal on GET /admin/tenants/..%2Fetc rejected with 400.
	st, _, _ := env.doJSON(http.MethodGet, "/admin/tenants/..%2Fetc", nil, testAdminToken)
	if st != http.StatusBadRequest {
		t.Fatalf("GET /admin/tenants/..%%2Fetc status=%d want 400", st)
	}

	// Create tenant + initial key.
	_, key1, key1ID := env.createTenantViaAdmin(map[string]any{
		"id":       "acme-1",
		"name":     "Acme One",
		"plan":     "starter",
		"key_name": "initial",
	})

	// Write a memory so usage reports non-zero memory_count and db_bytes.
	st, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"title":   "Hello",
		"content": "World",
	}, key1)
	if st != http.StatusCreated {
		t.Fatalf("create memory status=%d want 201", st)
	}

	// GET /admin/tenants lists tenants.
	st, listBody, _ := env.doJSON(http.MethodGet, "/admin/tenants", nil, testAdminToken)
	if st != http.StatusOK || listBody["count"] != float64(1) {
		t.Fatalf("GET /admin/tenants unexpected: %d %+v", st, listBody)
	}

	// GET /admin/tenants/{id} includes usage.
	st, getBody, _ := env.doJSON(http.MethodGet, "/admin/tenants/acme-1", nil, testAdminToken)
	if st != http.StatusOK || getBody["id"] != "acme-1" {
		t.Fatalf("GET /admin/tenants/acme-1 unexpected: %d %+v", st, getBody)
	}
	usage := getBody["usage"].(map[string]any)
	if usage["memory_count"] != float64(1) || usage["active_keys"] != float64(1) || usage["db_bytes"].(float64) <= 0 {
		t.Fatalf("unexpected tenant usage: %+v", usage)
	}

	// POST /admin/tenants/{id}/keys creates a second key.
	st, key2Body, _ := env.doJSON(http.MethodPost, "/admin/tenants/acme-1/keys", map[string]any{"name": "ci"}, testAdminToken)
	if st != http.StatusCreated || !strings.HasPrefix(key2Body["key"].(string), tenant.APIKeyPrefix) {
		t.Fatalf("POST /admin/tenants/acme-1/keys unexpected: %d %+v", st, key2Body)
	}

	// GET /admin/tenants/{id}/keys returns 2 keys without secrets.
	st, keysBody, _ := env.doJSON(http.MethodGet, "/admin/tenants/acme-1/keys", nil, testAdminToken)
	if st != http.StatusOK || keysBody["count"] != float64(2) {
		t.Fatalf("GET keys unexpected: %d %+v", st, keysBody)
	}
	for _, rawK := range keysBody["keys"].([]any) {
		kMap := rawK.(map[string]any)
		if _, hasKey := kMap["key"]; hasKey {
			t.Fatalf("list keys must not expose plaintext key: %+v", kMap)
		}
		if _, hasHash := kMap["key_hash"]; hasHash {
			t.Fatalf("list keys must not expose key_hash: %+v", kMap)
		}
	}

	// DELETE /admin/tenants/{id}/keys/{key_id} revokes key1.
	st, revBody, _ := env.doJSON(http.MethodDelete, "/admin/tenants/acme-1/keys/"+key1ID, nil, testAdminToken)
	if st != http.StatusOK || revBody["revoked"] != true {
		t.Fatalf("DELETE key unexpected: %d %+v", st, revBody)
	}

	// PATCH /admin/tenants/{id} updates fields.
	st, patchBody, _ := env.doJSON(http.MethodPatch, "/admin/tenants/acme-1", map[string]any{
		"plan":         "pro",
		"max_memories": 5000,
	}, testAdminToken)
	if st != http.StatusOK || patchBody["plan"] != "pro" || patchBody["max_memories"] != float64(5000) {
		t.Fatalf("PATCH tenant unexpected: %d %+v", st, patchBody)
	}

	// DELETE /admin/tenants/{id} removes tenant and DB files.
	dbPath, err := env.mgr.TenantDBPath("acme-1")
	if err != nil {
		t.Fatalf("TenantDBPath: %v", err)
	}
	st, delBody, _ := env.doJSON(http.MethodDelete, "/admin/tenants/acme-1", nil, testAdminToken)
	if st != http.StatusOK || delBody["deleted"] != true {
		t.Fatalf("DELETE tenant unexpected: %d %+v", st, delBody)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("expected tenant DB file to be deleted, err=%v", err)
	}
}
