package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
)

func TestWebhooksCreateUpdateDeleteAndPassiveDedup(t *testing.T) {
	var (
		mu     sync.Mutex
		events []WebhookEvent
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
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

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      payload.Model,
			"embeddings": [][]float64{mockOllamaVector(payload.Input)},
		})
	}))
	defer ollama.Close()

	dbPath := filepath.Join(t.TempDir(), "webhook.db")
	st, err := store.Open(dbPath, embed.NewOllamaEmbedder(ollama.URL+"/api/embed", "nomic-embed-text", 2*time.Second))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := NewServer(st, testToken, nil, WithWebhookURL(webhookSrv.URL))
	apiSrv := httptest.NewServer(srv)
	defer apiSrv.Close()

	env := &testEnv{t: t, ollama: ollama, apiSrv: apiSrv, store: st, dbPath: dbPath}

	// 1. Create memory -> "create" webhook
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy checklist",
		"content": "Run docker compose deploy steps.",
		"tags":    []string{"deploy"},
	}, testToken, true)
	if status != http.StatusCreated {
		t.Fatalf("create status=%d want 201", status)
	}
	memID := created["id"].(string)

	// 2. Explicit ID update -> "update" webhook
	status, updated, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"id":      memID,
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy checklist v2",
		"content": "Run terraform and docker deploy steps.",
		"tags":    []string{"deploy", "terraform"},
	}, testToken, true)
	if status != http.StatusOK || updated["occurrence_count"] != float64(2) {
		t.Fatalf("update status=%d body=%+v", status, updated)
	}

	// 3. Passive dedup (no ID, cosine > 0.92) -> 200 OK, deduplicated=true, "update" webhook
	status, deduped, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"scope":   "ops",
		"title":   "Deploy checklist copy",
		"content": "Run terraform deploy steps on server.",
		"tags":    []string{"infra"},
	}, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("dedup status=%d want 200; body=%+v", status, deduped)
	}
	if deduped["id"] != memID || deduped["deduplicated"] != true || deduped["occurrence_count"] != float64(3) {
		t.Fatalf("unexpected dedup response: %+v", deduped)
	}

	// 4. Delete memory -> "delete" webhook
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/"+memID, nil, testToken, true)
	if status != http.StatusOK {
		t.Fatalf("delete status=%d want 200", status)
	}

	// 5. Deleting missing memory (404) -> no webhook
	status, _, _ = env.doJSON(http.MethodDelete, "/memories/"+memID, nil, testToken, true)
	if status != http.StatusNotFound {
		t.Fatalf("second delete status=%d want 404", status)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.WaitWebhooks(waitCtx); err != nil {
		t.Fatalf("WaitWebhooks: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 {
		t.Fatalf("expected 4 webhook events, got %d: %+v", len(events), events)
	}

	counts := map[string]int{}
	dedupEvents := 0
	for _, evt := range events {
		counts[evt.Event]++
		if evt.MemoryID != memID {
			t.Fatalf("unexpected memory_id %q want %q", evt.MemoryID, memID)
		}
		if evt.Bucket != "team" {
			t.Fatalf("unexpected bucket %q want team", evt.Bucket)
		}
		if evt.Scope != "ops" {
			t.Fatalf("unexpected scope %q want ops", evt.Scope)
		}
		if evt.Title == "" {
			t.Fatalf("expected non-empty title on event %+v", evt)
		}
		if evt.Event == "update" || evt.Event == "delete" {
			if evt.BeforeTitle == "" || evt.BeforeContent == "" {
				t.Fatalf("expected before_title and before_content on %s event: %+v", evt.Event, evt)
			}
		}
		if evt.Deduplicated {
			dedupEvents++
		}
		if _, err := time.Parse(time.RFC3339, evt.Timestamp); err != nil {
			t.Fatalf("expected RFC3339 timestamp, got %q: %v", evt.Timestamp, err)
		}
	}
	if counts["create"] != 1 || counts["update"] != 2 || counts["delete"] != 1 {
		t.Fatalf("unexpected event counts: %+v (events=%+v)", counts, events)
	}
	if dedupEvents != 1 {
		t.Fatalf("expected 1 deduplicated webhook event, got %d (events=%+v)", dedupEvents, events)
	}
}

func TestWebhookFailureDoesNotBlockOrFailAPI(t *testing.T) {
	brokenWebhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer brokenWebhook.Close()

	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := NewServer(st, testToken, nil, WithWebhookURL(brokenWebhook.URL))
	apiSrv := httptest.NewServer(srv)
	defer apiSrv.Close()

	env := &testEnv{t: t, apiSrv: apiSrv, store: st}
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "personal",
		"title":   "Resilient write",
		"content": "Should succeed even when webhook returns 500.",
	}, testToken, true)
	if status != http.StatusCreated || created["id"] == "" {
		t.Fatalf("expected 201 despite webhook 500, got %d %+v", status, created)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.WaitWebhooks(waitCtx); err != nil {
		t.Fatalf("WaitWebhooks: %v", err)
	}
}
