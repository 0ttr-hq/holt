package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

func newClaimsTestServer(t *testing.T) (*store.Store, *Server) {
	t.Helper()
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, NewServer(st, testToken, nil)
}

func doClaimsReq(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func decodeClaimsBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode response (%s): %v", rec.Body.String(), err)
	}
}

func TestQuickstartStaleClaimsAndConflictHTTP(t *testing.T) {
	_, srv := newClaimsTestServer(t)

	// 1. Stale claims when second write has later valid_at.
	r1 := doClaimsReq(t, srv, http.MethodPost, "/memories", map[string]any{
		"bucket":   "team",
		"scope":    "ops",
		"title":    "Ledger API port",
		"content":  "The ledger API port is 9100.",
		"valid_at": "2026-06-01T12:00:00Z",
	})
	if r1.Code != http.StatusCreated {
		t.Fatalf("first write status = %d: %s", r1.Code, r1.Body.String())
	}
	var m1 store.UpsertResult
	decodeClaimsBody(t, r1, &m1)

	r2 := doClaimsReq(t, srv, http.MethodPost, "/memories", map[string]any{
		"bucket":   "team",
		"scope":    "ops",
		"title":    "Ledger API port update",
		"content":  "The ledger API port is 9200 now.",
		"valid_at": "2026-06-01T12:00:05Z",
	})
	if r2.Code != http.StatusCreated {
		t.Fatalf("second write status = %d: %s", r2.Code, r2.Body.String())
	}
	var m2 store.UpsertResult
	decodeClaimsBody(t, r2, &m2)

	sr := doClaimsReq(t, srv, http.MethodGet, "/memories/search?q=ledger+api+port&bucket=team&scope=ops", nil)
	if sr.Code != http.StatusOK {
		t.Fatalf("search status = %d: %s", sr.Code, sr.Body.String())
	}
	var resp store.SearchResponse
	decodeClaimsBody(t, sr, &resp)

	if resp.Status != "ok" {
		t.Fatalf("search resp.Status = %q, want ok", resp.Status)
	}
	if len(resp.Conflicts) != 0 {
		t.Fatalf("expected no conflicts, got %+v", resp.Conflicts)
	}

	var foundOld bool
	for _, item := range resp.Results {
		if item.ID == m1.ID {
			foundOld = true
			want := []store.StaleClaim{{
				Slot:         "ledger api.port",
				Value:        "9100",
				CurrentValue: "9200",
				SupersededBy: m2.ID,
			}}
			if !slices.Equal(item.StaleClaims, want) {
				t.Fatalf("stale_claims = %+v, want %+v", item.StaleClaims, want)
			}
			if !item.Superseded || item.SupersededBy != m2.ID {
				t.Fatalf("superseded=%v superseded_by=%q, want true / %q", item.Superseded, item.SupersededBy, m2.ID)
			}
		}
	}
	if !foundOld {
		t.Fatalf("expected old memory %q in search results", m1.ID)
	}

	// 2. Conflict when two writes share the same timestamp in an isolated scope.
	c1 := doClaimsReq(t, srv, http.MethodPost, "/memories", map[string]any{
		"bucket":   "team",
		"scope":    "conflict-test",
		"title":    "Ledger API port A",
		"content":  "The ledger API port is 9100.",
		"valid_at": "2026-06-02T12:00:00Z",
	})
	if c1.Code != http.StatusCreated {
		t.Fatalf("c1 status = %d: %s", c1.Code, c1.Body.String())
	}
	var cm1 store.UpsertResult
	decodeClaimsBody(t, c1, &cm1)

	c2 := doClaimsReq(t, srv, http.MethodPost, "/memories", map[string]any{
		"bucket":   "team",
		"scope":    "conflict-test",
		"title":    "Ledger API port B",
		"content":  "The ledger API port is 9200 now.",
		"valid_at": "2026-06-02T12:00:00Z",
	})
	if c2.Code != http.StatusCreated {
		t.Fatalf("c2 status = %d: %s", c2.Code, c2.Body.String())
	}
	var cm2 store.UpsertResult
	decodeClaimsBody(t, c2, &cm2)

	csr := doClaimsReq(t, srv, http.MethodGet, "/memories/search?q=ledger+api+port&bucket=team&scope=conflict-test", nil)
	if csr.Code != http.StatusOK {
		t.Fatalf("conflict search status = %d: %s", csr.Code, csr.Body.String())
	}
	var cresp store.SearchResponse
	decodeClaimsBody(t, csr, &cresp)
	if cresp.Status != "conflict" {
		t.Fatalf("conflict search status = %q, want conflict", cresp.Status)
	}
	if len(cresp.Conflicts) != 1 || cresp.Conflicts[0].Slot != "ledger api.port" {
		t.Fatalf("unexpected conflicts: %+v", cresp.Conflicts)
	}
	wantVals := []store.ConflictValue{
		{Value: "9100", MemoryID: cm1.ID},
		{Value: "9200", MemoryID: cm2.ID},
	}
	if !slices.Equal(cresp.Conflicts[0].Values, wantVals) {
		t.Fatalf("conflict values = %+v, want %+v", cresp.Conflicts[0].Values, wantVals)
	}
}

func TestMemoryHistoryEndpoint(t *testing.T) {
	_, srv := newClaimsTestServer(t)

	// Non-existent memory -> 404.
	notFound := doClaimsReq(t, srv, http.MethodGet, "/memories/does-not-exist/history", nil)
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown memory, got %d: %s", notFound.Code, notFound.Body.String())
	}

	// Wrong method -> 405.
	badMethod := doClaimsReq(t, srv, http.MethodPost, "/memories/m1/history", map[string]any{})
	if badMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", badMethod.Code)
	}

	// Create memory with 0 revisions -> 200 with count 0 and empty array.
	w1 := doClaimsReq(t, srv, http.MethodPost, "/memories", map[string]any{
		"id":      "hist-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy steps v1",
		"content": "Run migrations first.",
	})
	if w1.Code != http.StatusCreated {
		t.Fatalf("w1 status = %d: %s", w1.Code, w1.Body.String())
	}

	h0 := doClaimsReq(t, srv, http.MethodGet, "/memories/hist-1/history", nil)
	if h0.Code != http.StatusOK {
		t.Fatalf("h0 status = %d: %s", h0.Code, h0.Body.String())
	}
	var p0 struct {
		MemoryID  string           `json:"memory_id"`
		Count     int              `json:"count"`
		Revisions []store.Revision `json:"revisions"`
	}
	decodeClaimsBody(t, h0, &p0)
	if p0.MemoryID != "hist-1" || p0.Count != 0 || p0.Revisions == nil || len(p0.Revisions) != 0 {
		t.Fatalf("unexpected h0 payload: %+v", p0)
	}

	// Overwrite twice.
	for _, body := range []map[string]any{
		{"id": "hist-1", "bucket": "team", "scope": "ops", "title": "Deploy steps v2", "content": "Run migrations then smoke test."},
		{"id": "hist-1", "bucket": "team", "scope": "ops", "title": "Deploy steps v3", "content": "Run migrations, smoke test, and verify alerts."},
	} {
		w := doClaimsReq(t, srv, http.MethodPost, "/memories", body)
		if w.Code != http.StatusOK {
			t.Fatalf("overwrite status = %d: %s", w.Code, w.Body.String())
		}
	}

	h2 := doClaimsReq(t, srv, http.MethodGet, "/memories/hist-1/history", nil)
	if h2.Code != http.StatusOK {
		t.Fatalf("h2 status = %d: %s", h2.Code, h2.Body.String())
	}
	var p2 struct {
		MemoryID  string           `json:"memory_id"`
		Count     int              `json:"count"`
		Revisions []store.Revision `json:"revisions"`
	}
	decodeClaimsBody(t, h2, &p2)
	if p2.Count != 2 || len(p2.Revisions) != 2 {
		t.Fatalf("expected 2 revisions, got %+v", p2)
	}
	if p2.Revisions[0].Title != "Deploy steps v2" || p2.Revisions[1].Title != "Deploy steps v1" {
		t.Fatalf("expected newest-first order, got %+v", p2.Revisions)
	}

	// ?limit=1 returns newest revision only.
	hLim := doClaimsReq(t, srv, http.MethodGet, "/memories/hist-1/history?limit=1", nil)
	if hLim.Code != http.StatusOK {
		t.Fatalf("hLim status = %d: %s", hLim.Code, hLim.Body.String())
	}
	var pLim struct {
		Count     int              `json:"count"`
		Revisions []store.Revision `json:"revisions"`
	}
	decodeClaimsBody(t, hLim, &pLim)
	if pLim.Count != 1 || pLim.Revisions[0].Title != "Deploy steps v2" {
		t.Fatalf("unexpected limited history: %+v", pLim)
	}

	// Invalid limit -> 400.
	for _, q := range []string{"?limit=0", "?limit=-5", "?limit=abc"} {
		bad := doClaimsReq(t, srv, http.MethodGet, "/memories/hist-1/history"+q, nil)
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", q, bad.Code)
		}
	}
}
