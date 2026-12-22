package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	DefaultOllamaURL    = "http://127.0.0.1:11434/api/embed"
	DefaultEmbedModel   = "nomic-embed-text"
	DefaultEmbedTimeout = 5 * time.Second
	maxResponseBytes    = 16 * 1024 * 1024
)

// Embedder computes a dense vector representation for input text.
// A nil vector with nil error indicates embeddings are disabled or input is empty.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float64, error)
}

// OllamaEmbedder calls an Ollama /api/embed endpoint over HTTP.
type OllamaEmbedder struct {
	URL     string
	Model   string
	Timeout time.Duration
	Client  *http.Client
}

// NewOllamaEmbedder constructs an OllamaEmbedder with the given settings.
func NewOllamaEmbedder(url, model string, timeout time.Duration) *OllamaEmbedder {
	if model == "" {
		model = DefaultEmbedModel
	}
	if timeout <= 0 {
		timeout = DefaultEmbedTimeout
	}
	return &OllamaEmbedder{
		URL:     strings.TrimSpace(url),
		Model:   model,
		Timeout: timeout,
		Client: &http.Client{
			Timeout: timeout,
		},
	}
}

type embedRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type embedResponse struct {
	Embeddings [][]float64 `json:"embeddings"`
	Embedding  []float64   `json:"embedding"`
}

// Embed requests an embedding vector from Ollama.
// If URL is empty or text is blank, it returns nil, nil.
func (o *OllamaEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	if o == nil || strings.TrimSpace(o.URL) == "" || strings.TrimSpace(text) == "" {
		return nil, nil
	}

	reqBody, err := json.Marshal(embedRequest{
		Model: o.Model,
		Input: text,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal embed request: %w", err)
	}

	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultEmbedTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, o.URL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create embed request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("embed endpoint returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read embed response: %w", err)
	}

	var parsed embedResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode embed response: %w", err)
	}

	if len(parsed.Embeddings) > 0 && len(parsed.Embeddings[0]) > 0 {
		return parsed.Embeddings[0], nil
	}
	if len(parsed.Embedding) > 0 {
		return parsed.Embedding, nil
	}
	return nil, errors.New("embed response contained no vector")
}
