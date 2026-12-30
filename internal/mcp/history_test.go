package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

func TestMemoryHistoryTool(t *testing.T) {
	env := newMCPTestEnv(t)

	// Seed and overwrite a memory.
	env.seed(store.UpsertInput{
		ID:            "hist-mcp-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Ledger API port",
		Content:       "The ledger API port is 9100.",
		SourceHarness: "seed",
	})
	env.seed(store.UpsertInput{
		ID:            "hist-mcp-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Ledger API port",
		Content:       "The ledger API port is 9200 now.",
		SourceHarness: "seed",
	})

	// memory_history is read-only: must succeed when AllowWrite is false.
	roSrv := env.newServer(func(c *Config) {
		c.AllowWrite = false
	})

	res := env.callTool(roSrv, "memory_history", map[string]any{
		"id": "hist-mcp-1",
	})
	if isToolError(res) {
		t.Fatalf("memory_history failed in read-only mode: %s", resultText(t, res))
	}
	var payload struct {
		MemoryID  string           `json:"memory_id"`
		Count     int              `json:"count"`
		Revisions []store.Revision `json:"revisions"`
	}
	if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
		t.Fatalf("decode history payload: %v", err)
	}
	if payload.MemoryID != "hist-mcp-1" || payload.Count != 1 || len(payload.Revisions) != 1 {
		t.Fatalf("unexpected history payload: %+v", payload)
	}
	if payload.Revisions[0].Content != "The ledger API port is 9100." || payload.Revisions[0].Reason != store.ReasonOverwrite {
		t.Fatalf("unexpected archived revision: %+v", payload.Revisions[0])
	}

	// Limit parameter respected and validated.
	limRes := env.callTool(roSrv, "memory_history", map[string]any{
		"id":    "hist-mcp-1",
		"limit": 1,
	})
	if isToolError(limRes) {
		t.Fatalf("memory_history with limit=1 failed: %s", resultText(t, limRes))
	}

	if !isToolError(env.callTool(roSrv, "memory_history", map[string]any{"id": "   "})) {
		t.Fatalf("expected tool error for blank id")
	}
	if !isToolError(env.callTool(roSrv, "memory_history", map[string]any{"id": "hist-mcp-1", "limit": 0})) {
		t.Fatalf("expected tool error for limit=0")
	}
	if !isToolError(env.callTool(roSrv, "memory_history", map[string]any{"id": "hist-mcp-1", "limit": 501})) {
		t.Fatalf("expected tool error for limit=501")
	}

	missing := env.callTool(roSrv, "memory_history", map[string]any{"id": "no-such-id"})
	if !isToolError(missing) || !strings.Contains(resultText(t, missing), "404") {
		t.Fatalf("expected 404 tool error for unknown id, got %+v", missing)
	}
}

func TestMemorySearchSurfacesStaleClaimsAndConflicts(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()

	t1 := "2026-06-01T12:00:00Z"
	t2 := "2026-06-01T12:01:00Z"
	m1 := env.seed(store.UpsertInput{
		Bucket: "team", Scope: "ops",
		Title: "Ledger API port", Content: "The ledger API port is 9100.",
		ValidAt: &t1,
	})
	m2 := env.seed(store.UpsertInput{
		Bucket: "team", Scope: "ops",
		Title: "Ledger API port", Content: "The ledger API port is 9200 now.",
		ValidAt: &t2,
	})

	res := env.callTool(srv, "memory_search", map[string]any{
		"query":  "ledger api port",
		"bucket": "team",
		"scope":  "ops",
	})
	if isToolError(res) {
		t.Fatalf("memory_search failed: %s", resultText(t, res))
	}
	var payload store.SearchResponse
	if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
		t.Fatalf("decode search payload: %v", err)
	}
	if payload.Status != "ok" {
		t.Fatalf("status = %q, want ok", payload.Status)
	}
	foundOld := false
	for _, r := range payload.Results {
		if r.ID == m1.ID {
			foundOld = true
			if !r.Superseded || r.SupersededBy != m2.ID || len(r.StaleClaims) != 1 || r.StaleClaims[0].Slot != "ledger api.port" {
				t.Fatalf("unexpected stale result: %+v", r)
			}
		}
	}
	if !foundOld {
		t.Fatalf("expected old memory %q in MCP search results", m1.ID)
	}
}
