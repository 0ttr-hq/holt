package api

import (
	"net/http"
	"net/url"
	"testing"
)

func TestDownrankHTTPAPI(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	env.store.SetDedupThreshold(0)

	// Seed 6 memories matching "sqlite database storage index" where target ranks #1.
	seeds := []map[string]any{
		{
			"id":      "api-target",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "SQLite database storage index primary",
			"content": "sqlite database storage index sqlite database storage index sqlite database storage index.",
			"tags":    []string{"domain:brand"},
		},
		{
			"id":      "api-ops-1",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Ops sqlite note 1",
			"content": "Ops sqlite database storage index runbook one.",
			"tags":    []string{"domain:ops"},
		},
		{
			"id":      "api-ops-2",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Ops sqlite note 2",
			"content": "Ops sqlite database storage index runbook two.",
			"tags":    []string{"domain:ops"},
		},
		{
			"id":      "api-ops-3",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Ops sqlite note 3",
			"content": "Ops sqlite database storage index runbook three.",
			"tags":    []string{"domain:ops"},
		},
		{
			"id":      "api-ops-4",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Ops sqlite note 4",
			"content": "Ops sqlite database storage index runbook four.",
			"tags":    []string{"domain:ops"},
		},
		{
			"id":      "api-ops-5",
			"bucket":  "team",
			"scope":   "ops",
			"title":   "Ops sqlite note 5",
			"content": "Ops sqlite database storage index runbook five.",
			"tags":    []string{"domain:ops"},
		},
	}
	for _, m := range seeds {
		status, body, _ := env.doJSON(http.MethodPost, "/memories", m, testToken, true)
		if status != http.StatusCreated {
			t.Fatalf("seed %v status=%d body=%+v", m["id"], status, body)
		}
	}

	// Auth required for downrank routes.
	status, _, _ := env.doJSON(http.MethodPost, "/memories/api-target/downrank", map[string]any{"domain": "domain:ops"}, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on POST downrank, got %d", status)
	}
	status, _, _ = env.doJSON(http.MethodGet, "/memories/api-target/downrank", nil, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on GET downrank, got %d", status)
	}
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/api-target/downrank?domain=domain:ops", nil, "", false)
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth on DELETE downrank, got %d", status)
	}

	// Baseline search under domain:ops (X-Holt-No-Track to keep access_count constant).
	searchPath := "/memories/search?q=" + url.QueryEscape("sqlite database storage index") + "&bucket=team&limit=10"
	status, baseOps, _ := env.doJSONWithHeaders(http.MethodGet, searchPath+"&domain=domain:ops", nil, map[string]string{
		"X-Holt-No-Track": "1",
	})
	if status != http.StatusOK {
		t.Fatalf("baseline search status=%d body=%+v", status, baseOps)
	}
	baseResults := baseOps["results"].([]any)
	first := baseResults[0].(map[string]any)
	if first["id"] != "api-target" {
		t.Fatalf("expected api-target #1 before downrank, got %v", first["id"])
	}
	baseScore := first["score"].(float64)

	// POST /memories/{id}/downrank
	status, drRec, _ := env.doJSONWithHeaders(http.MethodPost, "/memories/api-target/downrank", map[string]any{
		"domain": "domain:ops",
		"weight": 0.25,
		"reason": "noisy in ops queries",
	}, map[string]string{
		"X-Holt-Caller": "ops-reviewer",
	})
	if status != http.StatusOK {
		t.Fatalf("POST downrank status=%d body=%+v", status, drRec)
	}
	if drRec["memory_id"] != "api-target" || drRec["domain"] != "domain:ops" ||
		drRec["count"] != float64(1) || drRec["weight"] != float64(0.25) ||
		drRec["reason"] != "noisy in ops queries" || drRec["caller"] != "ops-reviewer" {
		t.Fatalf("unexpected POST downrank payload: %+v", drRec)
	}

	// GET /memories/{id}/downrank
	status, listBody, _ := env.doJSON(http.MethodGet, "/memories/api-target/downrank?domain=domain:ops", nil, testToken, true)
	if status != http.StatusOK || listBody["count"] != float64(1) || listBody["memory_id"] != "api-target" {
		t.Fatalf("GET downrank status=%d body=%+v", status, listBody)
	}
	downranks := listBody["downranks"].([]any)
	if len(downranks) != 1 || downranks[0].(map[string]any)["domain"] != "domain:ops" {
		t.Fatalf("unexpected downranks list: %+v", downranks)
	}

	// Search under domain:ops drops api-target below top-5.
	status, afterOps, _ := env.doJSONWithHeaders(http.MethodGet, searchPath+"&domain=domain:ops", nil, map[string]string{
		"X-Holt-No-Track": "1",
	})
	if status != http.StatusOK {
		t.Fatalf("afterOps search status=%d body=%+v", status, afterOps)
	}
	opsResults := afterOps["results"].([]any)
	targetIdx := -1
	for i, raw := range opsResults {
		if raw.(map[string]any)["id"] == "api-target" {
			targetIdx = i
			break
		}
	}
	if targetIdx < 5 {
		t.Fatalf("expected api-target below top-5 in domain:ops, got index %d", targetIdx)
	}

	// Search under unaffected domain:brand preserves exact baseline score and rank #1.
	status, afterBrand, _ := env.doJSONWithHeaders(http.MethodGet, searchPath+"&domain=domain:brand", nil, map[string]string{
		"X-Holt-No-Track": "1",
	})
	if status != http.StatusOK {
		t.Fatalf("afterBrand search status=%d body=%+v", status, afterBrand)
	}
	brandFirst := afterBrand["results"].([]any)[0].(map[string]any)
	if brandFirst["id"] != "api-target" || brandFirst["score"].(float64) != baseScore {
		t.Fatalf("expected api-target rank #1 score %v under domain:brand, got %+v", baseScore, brandFirst)
	}

	// Index with domain=domain:ops also drops api-target below top-5.
	indexPath := "/memories/index?q=" + url.QueryEscape("sqlite database storage index") + "&bucket=team&limit=10&domain=domain:ops"
	status, idxOps, _ := env.doJSON(http.MethodGet, indexPath, nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("index status=%d body=%+v", status, idxOps)
	}
	idxItems := idxOps["items"].([]any)
	idxTargetPos := -1
	for i, raw := range idxItems {
		if raw.(map[string]any)["id"] == "api-target" {
			idxTargetPos = i
			break
		}
	}
	if idxTargetPos < 5 {
		t.Fatalf("expected api-target below top-5 in /memories/index domain:ops, got index %d", idxTargetPos)
	}

	// Validation errors -> 400; unknown memory -> 404.
	for _, badPath := range []string{
		searchPath + "&domain=ops",
		searchPath + "&downrank_weight=0",
		searchPath + "&downrank_weight=1",
		searchPath + "&downrank_weight=abc",
		"/memories/index?q=sqlite&domain=bad",
		"/memories/index?q=sqlite&downrank_weight=1.5",
	} {
		st, _, _ := env.doJSON(http.MethodGet, badPath, nil, testToken, true)
		if st != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d want 400", badPath, st)
		}
	}
	status, _, _ = env.doJSON(http.MethodPost, "/memories/missing-id/downrank", map[string]any{"domain": "domain:ops"}, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown memory downrank, got %d", status)
	}
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/api-target/downrank", nil, testToken, true)
	if status != http.StatusBadRequest {
		t.Fatalf("expected 400 for DELETE downrank without domain, got %d", status)
	}
	status, _, _ = env.doJSON(http.MethodPut, "/memories/api-target/downrank", nil, testToken, true)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for PUT downrank, got %d", status)
	}

	// DELETE /memories/{id}/downrank?domain=domain:ops
	status, delBody, _ := env.doJSON(http.MethodDelete, "/memories/api-target/downrank?domain=domain:ops", nil, testToken, true)
	if status != http.StatusOK || delBody["deleted"] != true || delBody["memory_id"] != "api-target" || delBody["domain"] != "domain:ops" {
		t.Fatalf("DELETE downrank status=%d body=%+v", status, delBody)
	}

	// After deletion, api-target returns to rank #1 in domain:ops.
	status, restoredOps, _ := env.doJSONWithHeaders(http.MethodGet, searchPath+"&domain=domain:ops", nil, map[string]string{
		"X-Holt-No-Track": "1",
	})
	if status != http.StatusOK {
		t.Fatalf("restoredOps search status=%d body=%+v", status, restoredOps)
	}
	restoredFirst := restoredOps["results"].([]any)[0].(map[string]any)
	if restoredFirst["id"] != "api-target" || restoredFirst["score"].(float64) != baseScore {
		t.Fatalf("expected restored api-target rank #1 score %v, got %+v", baseScore, restoredFirst)
	}
}
