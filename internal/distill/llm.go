package distill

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
	// DefaultOllamaBaseURL is the default Ollama server base URL.
	DefaultOllamaBaseURL = "http://127.0.0.1:11434"

	// DefaultModel is the default Ollama LLM model used by holt distill.
	DefaultModel = "qwen3.5:9b"

	// DefaultLLMTimeout is the default HTTP timeout for Ollama LLM calls.
	DefaultLLMTimeout = 120 * time.Second

	maxLLMResponseBytes = 16 * 1024 * 1024
)

// LLMClient generates structured JSON completions for memory distillation.
type LLMClient interface {
	GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

// NormalizeOllamaBaseURL strips trailing slashes and known Ollama API paths
// so callers may pass either a base URL or a full endpoint URL.
func NormalizeOllamaBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	for _, suffix := range []string{"/api/embed", "/api/embeddings", "/api/chat", "/api/generate"} {
		if strings.HasSuffix(trimmed, suffix) {
			return strings.TrimRight(strings.TrimSuffix(trimmed, suffix), "/")
		}
	}
	return trimmed
}

// EmbedEndpointFromURL derives the Ollama /api/embed URL from a base or endpoint URL.
func EmbedEndpointFromURL(raw string) string {
	base := NormalizeOllamaBaseURL(raw)
	if base == "" {
		return ""
	}
	return base + "/api/embed"
}

// OllamaClient calls Ollama's /api/chat (or /api/generate) endpoint.
type OllamaClient struct {
	URL     string
	Model   string
	Timeout time.Duration
	Client  *http.Client
	Think   *bool
	useGen  bool
}

// NewOllamaClient constructs an OllamaClient from a base URL or full endpoint URL.
func NewOllamaClient(rawURL, model string, timeout time.Duration) *OllamaClient {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if model == "" {
		model = DefaultModel
	}
	if timeout <= 0 {
		timeout = DefaultLLMTimeout
	}

	useGen := strings.HasSuffix(trimmed, "/api/generate")
	endpoint := ""
	if trimmed != "" {
		if useGen {
			endpoint = trimmed
		} else {
			endpoint = NormalizeOllamaBaseURL(trimmed) + "/api/chat"
		}
	}

	return &OllamaClient{
		URL:     endpoint,
		Model:   model,
		Timeout: timeout,
		Client:  &http.Client{Timeout: timeout},
		useGen:  useGen,
	}
}

type ollamaChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ollamaChatRequest struct {
	Model    string              `json:"model"`
	Messages []ollamaChatMessage `json:"messages"`
	Stream   bool                `json:"stream"`
	Think    bool                `json:"think"`
	Format   string              `json:"format,omitempty"`
}

type ollamaChatResponse struct {
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
	Response string `json:"response"`
	Error    string `json:"error"`
}

type ollamaGenerateRequest struct {
	Model  string `json:"model"`
	System string `json:"system,omitempty"`
	Prompt string `json:"prompt"`
	Stream bool   `json:"stream"`
	Think  bool   `json:"think"`
	Format string `json:"format,omitempty"`
}

// GenerateJSON sends a prompt to Ollama and returns the extracted JSON payload.
func (c *OllamaClient) GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	if c == nil || strings.TrimSpace(c.URL) == "" {
		return "", errors.New("ollama url is not configured")
	}

	think := false
	if c.Think != nil {
		think = *c.Think
	}

	var (
		reqBody []byte
		err     error
	)
	if c.useGen {
		reqBody, err = json.Marshal(ollamaGenerateRequest{
			Model:  c.Model,
			System: systemPrompt,
			Prompt: userPrompt,
			Stream: false,
			Think:  think,
			Format: "json",
		})
	} else {
		reqBody, err = json.Marshal(ollamaChatRequest{
			Model: c.Model,
			Messages: []ollamaChatMessage{
				{Role: "system", Content: systemPrompt},
				{Role: "user", Content: userPrompt},
			},
			Stream: false,
			Think:  think,
			Format: "json",
		})
	}
	if err != nil {
		return "", fmt.Errorf("marshal ollama request: %w", err)
	}

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultLLMTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.URL, bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("create ollama request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("ollama request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read ollama response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ollama returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed ollamaChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode ollama response: %w", err)
	}
	if parsed.Error != "" {
		return "", fmt.Errorf("ollama error: %s", parsed.Error)
	}

	content := strings.TrimSpace(parsed.Message.Content)
	if content == "" {
		content = strings.TrimSpace(parsed.Response)
	}
	if content == "" {
		return "", errors.New("ollama returned empty response")
	}

	return ExtractJSON(content), nil
}

// ExtractJSON strips reasoning tags (<think>...</think>), markdown code fences,
// and surrounding prose to isolate a JSON object or array from an LLM reply.
func ExtractJSON(raw string) string {
	s := strings.TrimSpace(raw)

	// Strip any <think>...</think> blocks emitted by reasoning models such as qwen3.
	for {
		start := strings.Index(s, "<think>")
		if start == -1 {
			break
		}
		end := strings.Index(s[start:], "</think>")
		if end == -1 {
			s = strings.TrimSpace(s[:start])
			break
		}
		s = strings.TrimSpace(s[:start] + s[start+end+len("</think>"):])
	}

	// Strip markdown code fences if present.
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl != -1 {
			s = s[nl+1:]
		}
		if closeIdx := strings.LastIndex(s, "```"); closeIdx != -1 {
			s = s[:closeIdx]
		}
		s = strings.TrimSpace(s)
	}

	if json.Valid([]byte(s)) {
		return s
	}

	// Fallback: isolate the outermost JSON object or array.
	objStart := strings.IndexByte(s, '{')
	objEnd := strings.LastIndexByte(s, '}')
	if objStart != -1 && objEnd > objStart {
		candidate := strings.TrimSpace(s[objStart : objEnd+1])
		if json.Valid([]byte(candidate)) {
			return candidate
		}
	}

	arrStart := strings.IndexByte(s, '[')
	arrEnd := strings.LastIndexByte(s, ']')
	if arrStart != -1 && arrEnd > arrStart {
		candidate := strings.TrimSpace(s[arrStart : arrEnd+1])
		if json.Valid([]byte(candidate)) {
			return candidate
		}
	}

	return s
}
