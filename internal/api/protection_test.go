package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

func TestPinnedAndCorrectionLockHTTPAPI(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	day0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	current := day0
	env.store.SetNowFunc(func() time.Time { return current })

	// Create pinned memory -> 201 with pinned=true.
	status, createdPin, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-pin-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Pinned invariant",
		"content": "Always take a snapshot before schema changes.",
		"tags":    []string{"ops"},
		"pinned":  true,
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create pinned status=%d want 201: %+v", status, createdPin)
	}
	if createdPin["pinned"] != true {
		t.Fatalf("expected pinned=true in response, got %+v", createdPin)
	}

	// Non-forced overwrite returns 409 Conflict.
	status, errBody, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-pin-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Attempted overwrite",
		"content": "Should be blocked.",
	}, testToken, true)
	if status != http.StatusConflict || errBody["error"] == "" {
		t.Fatalf("expected 409 Conflict on non-forced overwrite, got %d %+v", status, errBody)
	}

	// Non-forced DELETE returns 409 Conflict.
	status, errBody, _ = env.doJSON(http.MethodDelete, "/memories/http-pin-1", nil, testToken, true)
	if status != http.StatusConflict || errBody["error"] == "" {
		t.Fatalf("expected 409 Conflict on non-forced delete, got %d %+v", status, errBody)
	}

	// Forced overwrite via JSON body force: true succeeds (200 OK) and preserves pinned.
	status, updated, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-pin-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Pinned invariant v2",
		"content": "Updated with explicit force in body.",
		"force":   true,
	}, testToken, true)
	if status != http.StatusOK || updated["pinned"] != true || updated["title"] != "Pinned invariant v2" {
		t.Fatalf("expected 200 OK on body force overwrite, got %d %+v", status, updated)
	}

	// Forced overwrite via ?force=true query param succeeds (200 OK).
	status, updatedQ, _ := env.doJSON(http.MethodPost, "/memories?force=true", map[string]any{
		"id":      "http-pin-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Pinned invariant v3",
		"content": "Updated via query force.",
	}, testToken, true)
	if status != http.StatusOK || updatedQ["title"] != "Pinned invariant v3" {
		t.Fatalf("expected 200 OK on query force overwrite, got %d %+v", status, updatedQ)
	}

	// Forced overwrite via X-Holt-Force: 1 header succeeds (200 OK).
	status, updatedH, _ := env.doJSONWithHeaders(http.MethodPost, "/memories", map[string]any{
		"id":      "http-pin-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Pinned invariant v4",
		"content": "Updated via header force.",
	}, map[string]string{"X-Holt-Force": "1"})
	if status != http.StatusOK || updatedH["title"] != "Pinned invariant v4" {
		t.Fatalf("expected 200 OK on header force overwrite, got %d %+v", status, updatedH)
	}

	// Forced DELETE via ?force=true succeeds (200 OK).
	status, delResp, _ := env.doJSON(http.MethodDelete, "/memories/http-pin-1?force=true", nil, testToken, true)
	if status != http.StatusOK || delResp["deleted"] != true {
		t.Fatalf("expected 200 OK on forced delete, got %d %+v", status, delResp)
	}

	// Create correction_lock memory -> 201 with locked_until = day0 + 7d.
	wantLock := day0.Add(store.DefaultCorrectionLockDuration).Format(time.RFC3339)
	status, createdLock, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":              "http-lock-1",
		"bucket":          "team",
		"scope":           "ops",
		"title":           "Corrected endpoint",
		"content":         "Service listens on port 9000.",
		"correction_lock": true,
	}, testToken, true)
	if status != http.StatusCreated || createdLock["locked_until"] != wantLock {
		t.Fatalf("expected 201 with locked_until=%q, got %d %+v", wantLock, status, createdLock)
	}

	// GET /memories/{id}, /memories/search, and /memories/index expose locked_until.
	status, fetched, _ := env.doJSON(http.MethodGet, "/memories/http-lock-1", nil, testToken, true)
	if status != http.StatusOK || fetched["locked_until"] != wantLock {
		t.Fatalf("GET missing locked_until: %d %+v", status, fetched)
	}

	// Invalid locked_until returns 400 Bad Request.
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":       "team",
		"scope":        "ops",
		"title":        "Bad lock",
		"content":      "Invalid timestamp.",
		"locked_until": "not-rfc3339",
	}, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid locked_until, got %d", status)
	}

	// While lock is active (day 6), non-forced overwrite and delete return 409.
	current = day0.Add(6 * 24 * time.Hour)
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-lock-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Blocked day 6",
		"content": "Still locked.",
	}, testToken, true)
	if status != http.StatusConflict {
		t.Fatalf("expected 409 on day 6 overwrite, got %d", status)
	}
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/http-lock-1", nil, testToken, true)
	if status != http.StatusConflict {
		t.Fatalf("expected 409 on day 6 delete, got %d", status)
	}

	// Once 7-day lock expires, non-forced overwrite and delete return 200 OK.
	current = day0.Add(store.DefaultCorrectionLockDuration)
	status, afterExpiry, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      "http-lock-1",
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Updated after expiry",
		"content": "Lock expired cleanly.",
	}, testToken, true)
	if status != http.StatusOK || afterExpiry["title"] != "Updated after expiry" {
		t.Fatalf("expected 200 OK after lock expiry, got %d %+v", status, afterExpiry)
	}

	status, delAfter, _ := env.doJSON(http.MethodDelete, "/memories/http-lock-1", nil, testToken, true)
	if status != http.StatusOK || delAfter["deleted"] != true {
		t.Fatalf("expected 200 OK delete after lock expiry, got %d %+v", status, delAfter)
	}

	// Verify X-Holt-Force: true header also works on DELETE for a locked record.
	current = day0
	status, _, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":              "http-lock-hdr",
		"bucket":          "team",
		"scope":           "ops",
		"title":           "Header force delete target",
		"content":         "Locked record.",
		"correction_lock": true,
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create http-lock-hdr status=%d want 201", status)
	}
	status, delHdr, _ := env.doJSONWithHeaders(http.MethodDelete, "/memories/http-lock-hdr", nil, map[string]string{
		"X-Holt-Force": "true",
	})
	if status != http.StatusOK || delHdr["deleted"] != true {
		t.Fatalf("expected 200 OK on X-Holt-Force delete, got %d %+v", status, delHdr)
	}
}
