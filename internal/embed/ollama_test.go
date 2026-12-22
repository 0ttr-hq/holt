package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOllamaEmbedderSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		var req embedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Model != "nomic-embed-text" || req.Input != "hello world" {
			t.Errorf("unexpected request: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      req.Model,
			"embeddings": [][]float64{{0.1, 0.2, 0.3}},
		})
	}))
	defer srv.Close()

	client := NewOllamaEmbedder(srv.URL, "nomic-embed-text", 2*time.Second)
	vec, err := client.Embed(context.Background(), "hello world")
	if err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	if len(vec) != 3 || vec[0] != 0.1 || vec[2] != 0.3 {
		t.Fatalf("unexpected vector: %v", vec)
	}
}

func TestOllamaEmbedderLegacyEmbeddingField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embedding": []float64{0.5, 0.6},
		})
	}))
	defer srv.Close()

	client := NewOllamaEmbedder(srv.URL, "nomic-embed-text", 2*time.Second)
	vec, err := client.Embed(context.Background(), "legacy test")
	if err != nil {
		t.Fatalf("Embed failed: %v", err)
	}
	if len(vec) != 2 || vec[0] != 0.5 || vec[1] != 0.6 {
		t.Fatalf("unexpected vector: %v", vec)
	}
}

func TestOllamaEmbedderDisabledOrBlank(t *testing.T) {
	disabled := NewOllamaEmbedder("", "nomic-embed-text", time.Second)
	vec, err := disabled.Embed(context.Background(), "hello")
	if err != nil || vec != nil {
		t.Fatalf("expected nil, nil when URL empty; got %v, %v", vec, err)
	}

	enabled := NewOllamaEmbedder("http://127.0.0.1:1/api/embed", "nomic-embed-text", time.Second)
	vec, err = enabled.Embed(context.Background(), "   ")
	if err != nil || vec != nil {
		t.Fatalf("expected nil, nil for blank text; got %v, %v", vec, err)
	}
}

func TestOllamaEmbedderErrorsAndTimeout(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	client := NewOllamaEmbedder(errSrv.URL, "nomic-embed-text", time.Second)
	vec, err := client.Embed(context.Background(), "fail")
	if err == nil || vec != nil {
		t.Fatalf("expected error on 500, got vec=%v err=%v", vec, err)
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	fastClient := NewOllamaEmbedder(slowSrv.URL, "nomic-embed-text", 50*time.Millisecond)
	vec, err = fastClient.Embed(context.Background(), "timeout")
	if err == nil || vec != nil {
		t.Fatalf("expected timeout error, got vec=%v err=%v", vec, err)
	}
}
