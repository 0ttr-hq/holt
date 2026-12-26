package distill

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// ProviderOllama selects the local Ollama LLM client.
	ProviderOllama = "ollama"
	// ProviderAnthropic selects the Anthropic Messages API client.
	ProviderAnthropic = "anthropic"
	// ProviderOpenAI selects an OpenAI-compatible chat completions client.
	ProviderOpenAI = "openai"

	// DefaultAnthropicBaseURL is the default Anthropic API base URL.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// DefaultAnthropicModel is the default model for the anthropic provider.
	DefaultAnthropicModel = "claude-sonnet-5-6"
	// DefaultOpenAIBaseURL is the default OpenAI-compatible base URL.
	DefaultOpenAIBaseURL = "https://api.openai.com/v1"

	anthropicVersion   = "2026-10-21"
	anthropicMaxTokens = 16000
	maxHostedRetries   = 2
	maxRetryAfter      = 30 * time.Second
	maxErrorBodyBytes  = 512
)

var validEfforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

var retryableStatus = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true, 529: true}

type hostedTransport struct {
	apiKey  string
	client  *http.Client
	timeout time.Duration
	wait    func(ctx context.Context, d time.Duration) error
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (t *hostedTransport) redact(s string) string {
	if t.apiKey == "" {
		return s
	}
	return strings.ReplaceAll(s, t.apiKey, "[redacted]")
}

func retryDelay(resp *http.Response, attempt int) time.Duration {
	if v := strings.TrimSpace(resp.Header.Get("Retry-After")); v != "" {
		d, ok := time.Duration(0), false
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			d, ok = time.Duration(min(secs, int(maxRetryAfter/time.Second)))*time.Second, true
		} else if when, err := http.ParseTime(v); err == nil {
			d, ok = max(time.Until(when), 0), true
		}
		if ok {
			return min(d, maxRetryAfter)
		}
	}
	return time.Duration(1<<attempt) * time.Second
}

func (t *hostedTransport) errorText(body string) string {
	s := strings.TrimSpace(t.redact(body))
	if len(s) > maxErrorBodyBytes {
		s = s[:maxErrorBodyBytes] + "..."
	}
	return s
}

// post sends body to endpoint, retrying retryable statuses. On a non-200
// final status it returns the status and body with a nil error.
func (t *hostedTransport) post(ctx context.Context, name, endpoint string, headers map[string]string, body []byte) (int, []byte, error) {
	timeout := t.timeout
	if timeout <= 0 {
		timeout = DefaultLLMTimeout
	}
	client := &http.Client{Timeout: timeout}
	if t.client != nil {
		copied := *t.client
		client = &copied
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	wait := t.wait
	if wait == nil {
		wait = sleepContext
	}

	for attempt := 0; ; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			cancel()
			return 0, nil, fmt.Errorf("create %s request: %s", name, t.redact(err.Error()))
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			return 0, nil, fmt.Errorf("%s request failed: %s", name, t.redact(err.Error()))
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseBytes))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return 0, nil, fmt.Errorf("read %s response: %s", name, t.redact(readErr.Error()))
		}
		if resp.StatusCode == http.StatusOK {
			return resp.StatusCode, data, nil
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return 0, nil, fmt.Errorf("%s returned redirect status %d; redirects are not followed", name, resp.StatusCode)
		}
		if !retryableStatus[resp.StatusCode] || attempt >= maxHostedRetries {
			return resp.StatusCode, data, nil
		}
		if err := wait(ctx, retryDelay(resp, attempt)); err != nil {
			return 0, nil, fmt.Errorf("%s retry aborted: %w", name, err)
		}
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func joinURL(base, path string) string {
	return strings.TrimRight(strings.TrimSpace(base), "/") + path
}

// AnthropicClient calls the Anthropic Messages API.
type AnthropicClient struct {
	BaseURL string
	APIKey  string
	Model   string
	Effort  string
	Timeout time.Duration
	Client  *http.Client

	wait func(ctx context.Context, d time.Duration) error
}

// NewAnthropicClient constructs an AnthropicClient. An empty baseURL uses the
// public API; an empty effort omits the output_config field.
func NewAnthropicClient(baseURL, apiKey, model, effort string, timeout time.Duration) *AnthropicClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultAnthropicBaseURL
	}
	if model == "" {
		model = DefaultAnthropicModel
	}
	if timeout <= 0 {
		timeout = DefaultLLMTimeout
	}
	return &AnthropicClient{BaseURL: baseURL, APIKey: apiKey, Model: model, Effort: effort, Timeout: timeout}
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	System       string                 `json:"system"`
	Messages     []anthropicMessage     `json:"messages"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
}

type anthropicResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
}

type anthropicErrorBody struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// GenerateJSON sends a prompt to the Messages API and returns the extracted JSON payload.
func (c *AnthropicClient) GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	if c == nil || strings.TrimSpace(c.APIKey) == "" {
		return "", errors.New("anthropic api key is not configured")
	}
	req := anthropicRequest{
		Model:     c.Model,
		MaxTokens: anthropicMaxTokens,
		System:    systemPrompt,
		Messages:  []anthropicMessage{{Role: "user", Content: userPrompt}},
	}
	if c.Effort != "" {
		req.OutputConfig = &anthropicOutputConfig{Effort: c.Effort}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("marshal anthropic request: %w", err)
	}

	t := &hostedTransport{apiKey: c.APIKey, client: c.Client, timeout: c.Timeout, wait: c.wait}
	status, data, err := t.post(ctx, "anthropic", joinURL(c.BaseURL, "/v1/messages"), map[string]string{
		"content-type":      "application/json",
		"x-api-key":         c.APIKey,
		"anthropic-version": anthropicVersion,
	}, body)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		var eb anthropicErrorBody
		if json.Unmarshal(data, &eb) == nil && (eb.Error.Type != "" || eb.Error.Message != "") {
			return "", fmt.Errorf("anthropic returned status %d: %s: %s", status, t.errorText(eb.Error.Type), t.errorText(eb.Error.Message))
		}
		return "", fmt.Errorf("anthropic returned status %d: %s", status, t.errorText(string(data)))
	}

	var parsed anthropicResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("decode anthropic response: %w", err)
	}
	switch parsed.StopReason {
	case "refusal":
		return "", errors.New("anthropic model declined the request (stop_reason refusal)")
	case "max_tokens":
		return "", errors.New("anthropic reply was truncated (stop_reason max_tokens)")
	}
	var text strings.Builder
	for _, block := range parsed.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	content := strings.TrimSpace(text.String())
	if content == "" {
		return "", errors.New("anthropic returned empty response")
	}
	return ExtractJSON(content), nil
}

// OpenAIClient calls an OpenAI-compatible chat completions endpoint.
type OpenAIClient struct {
	BaseURL string
	APIKey  string
	Model   string
	Timeout time.Duration
	Client  *http.Client

	wait func(ctx context.Context, d time.Duration) error
}

// NewOpenAIClient constructs an OpenAIClient. An empty baseURL uses the public API.
func NewOpenAIClient(baseURL, apiKey, model string, timeout time.Duration) *OpenAIClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultOpenAIBaseURL
	}
	if timeout <= 0 {
		timeout = DefaultLLMTimeout
	}
	return &OpenAIClient{BaseURL: baseURL, APIKey: apiKey, Model: model, Timeout: timeout}
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIRequest struct {
	Model          string            `json:"model"`
	Messages       []openAIMessage   `json:"messages"`
	ResponseFormat map[string]string `json:"response_format"`
}

type openAIResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

type openAIErrorBody struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// GenerateJSON sends a prompt to the chat completions endpoint and returns the extracted JSON payload.
func (c *OpenAIClient) GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	if c == nil || strings.TrimSpace(c.APIKey) == "" {
		return "", errors.New("openai api key is not configured")
	}
	body, err := json.Marshal(openAIRequest{
		Model: c.Model,
		Messages: []openAIMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		ResponseFormat: map[string]string{"type": "json_object"},
	})
	if err != nil {
		return "", fmt.Errorf("marshal openai request: %w", err)
	}

	t := &hostedTransport{apiKey: c.APIKey, client: c.Client, timeout: c.Timeout, wait: c.wait}
	status, data, err := t.post(ctx, "openai", joinURL(c.BaseURL, "/chat/completions"), map[string]string{
		"content-type":  "application/json",
		"authorization": "Bearer " + c.APIKey,
	}, body)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		var eb openAIErrorBody
		if json.Unmarshal(data, &eb) == nil && (eb.Error.Type != "" || eb.Error.Message != "") {
			return "", fmt.Errorf("openai returned status %d: %s: %s", status, t.errorText(eb.Error.Type), t.errorText(eb.Error.Message))
		}
		return "", fmt.Errorf("openai returned status %d: %s", status, t.errorText(string(data)))
	}

	var parsed openAIResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("decode openai response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("openai returned no choices")
	}
	choice := parsed.Choices[0]
	if choice.FinishReason == "length" {
		return "", errors.New("openai reply was truncated (finish_reason length)")
	}
	content := strings.TrimSpace(choice.Message.Content)
	if content == "" {
		return "", errors.New("openai returned empty response")
	}
	return ExtractJSON(content), nil
}

// ProviderConfig describes the LLM selection for distillation.
type ProviderConfig struct {
	Provider  string
	URL       string
	OllamaURL string
	Model     string
	Effort    string
	Timeout   time.Duration

	AllowInsecureHTTP bool
}

// ProviderEnv supplies environment and file access for API key lookup.
type ProviderEnv struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
}

// ResolvedProvider is the outcome of provider selection.
type ResolvedProvider struct {
	Client LLMClient
	Hosted bool
	Name   string
	Model  string
	Host   string
	Origin string
}

// ResolveAPIKey returns the hosted provider key from HOLT_LLM_API_KEY,
// HOLT_LLM_API_KEY_FILE, or the provider's standard variable.
func ResolveAPIKey(provider string, env ProviderEnv) (string, error) {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	readFile := env.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	if key := strings.TrimSpace(getenv("HOLT_LLM_API_KEY")); key != "" {
		return key, nil
	}
	if path := strings.TrimSpace(getenv("HOLT_LLM_API_KEY_FILE")); path != "" {
		data, err := readFile(path)
		if err != nil {
			return "", fmt.Errorf("read HOLT_LLM_API_KEY_FILE: %w", err)
		}
		key := strings.TrimSpace(string(data))
		if key == "" {
			return "", errors.New("HOLT_LLM_API_KEY_FILE is empty")
		}
		return key, nil
	}
	fallback := "OPENAI_API_KEY"
	if provider == ProviderAnthropic {
		fallback = "ANTHROPIC_API_KEY"
	}
	if key := strings.TrimSpace(getenv(fallback)); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("no API key for provider %s: set HOLT_LLM_API_KEY, HOLT_LLM_API_KEY_FILE, or %s", provider, fallback)
}

// NewProviderClient validates cfg and builds the LLM client. For ollama the
// client is nil when OllamaURL is empty.
func NewProviderClient(cfg ProviderConfig, env ProviderEnv) (ResolvedProvider, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = ProviderOllama
	}
	model := strings.TrimSpace(cfg.Model)
	effort := strings.ToLower(strings.TrimSpace(cfg.Effort))

	switch provider {
	case ProviderOllama:
		if effort != "" {
			return ResolvedProvider{}, errors.New("--llm-effort is only supported with the anthropic provider")
		}
		res := ResolvedProvider{Name: provider, Model: model}
		if res.Model == "" {
			res.Model = DefaultModel
		}
		if strings.TrimSpace(cfg.OllamaURL) != "" {
			res.Client = NewOllamaClient(cfg.OllamaURL, res.Model, cfg.Timeout)
		}
		return res, nil
	case ProviderAnthropic, ProviderOpenAI:
	default:
		return ResolvedProvider{}, fmt.Errorf("unknown llm provider %q (expected ollama, anthropic, or openai)", cfg.Provider)
	}

	if effort != "" {
		if provider != ProviderAnthropic {
			return ResolvedProvider{}, errors.New("--llm-effort is only supported with the anthropic provider")
		}
		if !validEfforts[effort] {
			return ResolvedProvider{}, fmt.Errorf("invalid llm effort %q (expected low, medium, high, xhigh, or max)", cfg.Effort)
		}
	}
	if model == "" {
		if provider == ProviderOpenAI {
			return ResolvedProvider{}, errors.New("--model is required with the openai provider")
		}
		model = DefaultAnthropicModel
	}
	base := strings.TrimSpace(cfg.URL)
	if base == "" {
		base = DefaultAnthropicBaseURL
		if provider == ProviderOpenAI {
			base = DefaultOpenAIBaseURL
		}
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ResolvedProvider{}, errors.New("invalid --llm-url: expected an http(s) URL")
	}
	if parsed.User != nil {
		return ResolvedProvider{}, errors.New("invalid --llm-url: credentials in the URL are not allowed")
	}
	if parsed.Scheme == "http" && !cfg.AllowInsecureHTTP && !isLoopbackHost(parsed.Hostname()) {
		return ResolvedProvider{}, fmt.Errorf("--llm-url must use https for host %s: plain http would send the API key and memory content unencrypted (pass --llm-allow-insecure-http to override)", parsed.Hostname())
	}
	key, err := ResolveAPIKey(provider, env)
	if err != nil {
		return ResolvedProvider{}, err
	}

	res := ResolvedProvider{Hosted: true, Name: provider, Model: model, Host: parsed.Host, Origin: parsed.Scheme + "://" + parsed.Host}
	if provider == ProviderAnthropic {
		res.Client = NewAnthropicClient(base, key, model, effort, cfg.Timeout)
	} else {
		res.Client = NewOpenAIClient(base, key, model, cfg.Timeout)
	}
	return res, nil
}
