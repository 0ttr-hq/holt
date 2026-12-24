package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

func TestAuditEndpointAuthAndMethod(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	// Missing auth -> 401
	status, _, _ := env.doJSON(http.MethodGet, "/audit", nil, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /audit without auth status=%d want 401", status)
	}

	// Wrong token -> 401
	status, _, _ = env.doJSON(http.MethodGet, "/audit", nil, "wrong-token", true)
	if status != http.StatusUnauthorized {
		t.Fatalf("GET /audit wrong token status=%d want 401", status)
	}

	// Non-GET method -> 405
	status, _, _ = env.doJSON(http.MethodPost, "/audit", map[string]any{}, testToken, true)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("POST /audit status=%d want 405", status)
	}
}

func TestAuditEndpointQueriesAndNoTrack(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	authHeaders := func(caller string, noTrack bool) map[string]string {
		h := map[string]string{"Authorization": "Bearer " + testToken}
		if caller != "" {
			h["X-Holt-Caller"] = caller
		}
		if noTrack {
			h["X-Holt-No-Track"] = "1"
		}
		return h
	}

	startTime := time.Now().UTC().Add(-time.Second).Format(time.RFC3339)

	// 1. Create team memory (even with X-Holt-No-Track: 1, writes MUST audit)
	status, created1, _ := env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"id":      "aud-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy steps",
		"content": "Step one: build binary.",
		"tags":    []string{"deploy"},
	}, authHeaders("hermes", true))
	if status != http.StatusCreated || created1["id"] != "aud-1" {
		t.Fatalf("create aud-1 failed: status=%d body=%+v", status, created1)
	}

	// 2. Create personal memory
	status, _, _ = env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"id":      "aud-2",
		"bucket":  "personal",
		"scope":   "notes",
		"title":   "Private note",
		"content": "Personal reminder about deploy.",
	}, authHeaders("athena", false))
	if status != http.StatusCreated {
		t.Fatalf("create aud-2 failed: status=%d", status)
	}

	// 3. Update team memory
	status, _, _ = env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"id":      "aud-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy steps v2",
		"content": "Step one: build. Step two: restart.",
	}, authHeaders("hermes", false))
	if status != http.StatusOK {
		t.Fatalf("update aud-1 failed: status=%d", status)
	}

	// 4. Tracked GET, BatchGet, Search
	status, _, _ = env.doJSONWithHeaders(http.MethodGet, "/memories/aud-1", nil, authHeaders("reader-a", false))
	if status != http.StatusOK {
		t.Fatalf("get aud-1 failed: status=%d", status)
	}
	status, _, _ = env.doJSONWithHeaders(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"aud-1"},
	}, authHeaders("reader-b", false))
	if status != http.StatusOK {
		t.Fatalf("batch get failed: status=%d", status)
	}
	status, _, _ = env.doJSONWithHeaders(http.MethodGet, "/memories/search?q=deploy&bucket=team", nil, authHeaders("hermes", false))
	if status != http.StatusOK {
		t.Fatalf("search failed: status=%d", status)
	}

	// 5. No-track GET, BatchGet, Search -> should NOT produce audit entries
	status, _, _ = env.doJSONWithHeaders(http.MethodGet, "/memories/aud-1", nil, authHeaders("silent-get", true))
	if status != http.StatusOK {
		t.Fatalf("no-track get failed: status=%d", status)
	}
	status, _, _ = env.doJSONWithHeaders(http.MethodPost, "/memories/batch", map[string]any{
		"ids": []string{"aud-1"},
	}, authHeaders("silent-batch", true))
	if status != http.StatusOK {
		t.Fatalf("no-track batch failed: status=%d", status)
	}
	status, _, _ = env.doJSONWithHeaders(http.MethodGet, "/memories/search?q=deploy", nil, authHeaders("silent-search", true))
	if status != http.StatusOK {
		t.Fatalf("no-track search failed: status=%d", status)
	}

	// 6. Delete personal memory (even with No-Track, delete MUST audit)
	status, _, _ = env.doJSONWithHeaders(http.MethodDelete, "/memories/aud-2", nil, authHeaders("cleaner", true))
	if status != http.StatusOK {
		t.Fatalf("delete aud-2 failed: status=%d", status)
	}

	endTime := time.Now().UTC().Add(time.Second).Format(time.RFC3339)

	// Query all entries -> expect 7 (2 creates, 1 update, 1 get, 1 batch_get, 1 search, 1 delete)
	status, all, _ := env.doJSON(http.MethodGet, "/audit", nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("GET /audit status=%d body=%+v", status, all)
	}
	if all["total"] != float64(7) || all["count"] != float64(7) || all["limit"] != float64(50) || all["offset"] != float64(0) {
		t.Fatalf("unexpected /audit summary: %+v", all)
	}

	// Filter by caller=hermes -> create, update, search = 3
	status, byCaller, _ := env.doJSON(http.MethodGet, "/audit?caller=hermes", nil, testToken, true)
	if status != http.StatusOK || byCaller["total"] != float64(3) {
		t.Fatalf("caller filter failed: status=%d body=%+v", status, byCaller)
	}

	// Filter by comma-separated event_type=create,delete -> 3
	status, byTypes, _ := env.doJSON(http.MethodGet, "/audit?event_type=create,delete", nil, testToken, true)
	if status != http.StatusOK || byTypes["total"] != float64(3) {
		t.Fatalf("event_type filter failed: status=%d body=%+v", status, byTypes)
	}

	// Filter by memory_id=aud-1 -> create, update, get, batch_get, search = 5
	status, byMem, _ := env.doJSON(http.MethodGet, "/audit?memory_id=aud-1", nil, testToken, true)
	if status != http.StatusOK || byMem["total"] != float64(5) {
		t.Fatalf("memory_id filter failed: status=%d body=%+v", status, byMem)
	}

	// Filter by bucket=personal -> create(aud-2) + delete(aud-2) = 2
	status, byBucket, _ := env.doJSON(http.MethodGet, "/audit?bucket=personal", nil, testToken, true)
	if status != http.StatusOK || byBucket["total"] != float64(2) {
		t.Fatalf("bucket=personal filter failed: status=%d body=%+v", status, byBucket)
	}

	// Filter by since & until with pagination
	q := url.Values{}
	q.Set("since", startTime)
	q.Set("until", endTime)
	q.Set("limit", "2")
	q.Set("offset", "1")
	status, paged, _ := env.doJSON(http.MethodGet, "/audit?"+q.Encode(), nil, testToken, true)
	if status != http.StatusOK || paged["total"] != float64(7) || paged["count"] != float64(2) ||
		paged["limit"] != float64(2) || paged["offset"] != float64(1) {
		t.Fatalf("paged /audit failed: status=%d body=%+v", status, paged)
	}

	// Verify silent callers never appeared
	for _, silent := range []string{"silent-get", "silent-batch", "silent-search"} {
		status, sres, _ := env.doJSON(http.MethodGet, "/audit?caller="+silent, nil, testToken, true)
		if status != http.StatusOK || sres["total"] != float64(0) {
			t.Fatalf("expected 0 entries for no-track caller %s, got %+v", silent, sres)
		}
	}

	// Validation errors -> 400
	for _, badPath := range []string{
		"/audit?bucket=invalid",
		"/audit?limit=abc",
		"/audit?offset=-1",
		"/audit?since=not-a-timestamp",
		"/audit?until=not-a-timestamp",
	} {
		status, _, _ := env.doJSON(http.MethodGet, badPath, nil, testToken, true)
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badPath, status)
		}
	}
}

func TestEnhancedWebhookEventsIncludeCallerScopeAndBeforeState(t *testing.T) {
	var (
		mu     sync.Mutex
		events []WebhookEvent
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var evt WebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&evt); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		events = append(events, evt)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhookSrv.Close()

	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := NewServer(st, testToken, nil, WithWebhookURL(webhookSrv.URL))
	apiSrv := httptest.NewServer(srv)
	defer apiSrv.Close()

	env := &testEnv{t: t, apiSrv: apiSrv, store: st}

	// 1. Create
	status, created, _ := env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "backend",
		"title":   "DB pool",
		"content": "Max connections = 25.",
	}, map[string]string{
		"Authorization": "Bearer " + testToken,
		"X-Holt-Caller": "hermes",
	})
	if status != http.StatusCreated {
		t.Fatalf("create failed: %d", status)
	}
	memID := created["id"].(string)

	// 2. Update
	status, _, _ = env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"id":      memID,
		"bucket":  "team",
		"scope":   "backend",
		"title":   "DB pool v2",
		"content": "Max connections = 50.",
	}, map[string]string{
		"Authorization": "Bearer " + testToken,
		"X-Holt-Caller": "athena",
	})
	if status != http.StatusOK {
		t.Fatalf("update failed: %d", status)
	}

	// 3. Delete
	status, _, _ = env.doJSONWithHeaders(http.MethodDelete, "/memories/"+memID, nil, map[string]string{
		"Authorization": "Bearer " + testToken,
		"X-Holt-Caller": "cleaner",
	})
	if status != http.StatusOK {
		t.Fatalf("delete failed: %d", status)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.WaitWebhooks(waitCtx); err != nil {
		t.Fatalf("WaitWebhooks: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("expected 3 webhook events, got %d: %+v", len(events), events)
	}

	byEvent := make(map[string]WebhookEvent, len(events))
	for _, e := range events {
		byEvent[e.Event] = e
	}

	createEvt := byEvent["create"]
	if createEvt.Scope != "backend" || createEvt.Caller != "hermes" ||
		createEvt.BeforeTitle != "" || createEvt.BeforeContent != "" || createEvt.Deduplicated {
		t.Fatalf("unexpected create webhook: %+v", createEvt)
	}

	updateEvt := byEvent["update"]
	if updateEvt.Scope != "backend" || updateEvt.Caller != "athena" ||
		updateEvt.Title != "DB pool v2" ||
		updateEvt.BeforeTitle != "DB pool" || updateEvt.BeforeContent != "Max connections = 25." ||
		updateEvt.Deduplicated {
		t.Fatalf("unexpected update webhook: %+v", updateEvt)
	}

	deleteEvt := byEvent["delete"]
	if deleteEvt.Scope != "backend" || deleteEvt.Caller != "cleaner" ||
		deleteEvt.Title != "DB pool v2" ||
		deleteEvt.BeforeTitle != "DB pool v2" || deleteEvt.BeforeContent != "Max connections = 50." {
		t.Fatalf("unexpected delete webhook: %+v", deleteEvt)
	}
}
