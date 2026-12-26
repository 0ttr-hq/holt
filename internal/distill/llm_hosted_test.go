package distill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "sk-test-SECRET-123"

type captured struct {
	path    string
	headers http.Header
	body    map[string]any
}

func newCapture(t *testing.T, status int, resp string, cap *captured) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		cap.path = r.URL.Path
		cap.headers = r.Header.Clone()
		cap.body = map[string]any{}
		_ = json.Unmarshal(raw, &cap.body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}))
}

func noWait(ctx context.Context, d time.Duration) error { return nil }

func anthropicOK(text string) string {
	b, _ := json.Marshal(map[string]any{
		"content": []map[string]any{
			{"type": "thinking", "thinking": "hmm"},
			{"type": "text", "text": text},
			{"type": "mystery", "x": 1},
		},
		"stop_reason": "end_turn",
		"extra":       true,
	})
	return string(b)
}

func TestAnthropicRequestShape(t *testing.T) {
	var cap captured
	srv := newCapture(t, 200, anthropicOK("```json\n{\"a\":1}\n```"), &cap)
	defer srv.Close()

	c := NewAnthropicClient(srv.URL+"/", testKey, "m-1", "", time.Second)
	out, err := c.GenerateJSON(context.Background(), "sys", "usr")
	if err != nil {
		t.Fatal(err)
	}
	if out != `{"a":1}` {
		t.Fatalf("out=%q", out)
	}
	if cap.path != "/v1/messages" {
		t.Fatalf("path=%q", cap.path)
	}
	if cap.headers.Get("x-api-key") != testKey || cap.headers.Get("anthropic-version") != "2026-10-21" || cap.headers.Get("content-type") != "application/json" {
		t.Fatalf("headers=%v", cap.headers)
	}
	if cap.body["model"] != "m-1" || cap.body["max_tokens"] != float64(16000) || cap.body["system"] != "sys" {
		t.Fatalf("body=%v", cap.body)
	}
	msgs := cap.body["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" || msgs[0].(map[string]any)["content"] != "usr" {
		t.Fatalf("messages=%v", msgs)
	}
	for _, f := range []string{"temperature", "top_p", "top_k", "thinking", "output_config"} {
		if _, ok := cap.body[f]; ok {
			t.Fatalf("forbidden field %s present", f)
		}
	}
}

func TestAnthropicEffortSentWhenSet(t *testing.T) {
	var cap captured
	srv := newCapture(t, 200, anthropicOK(`{}`), &cap)
	defer srv.Close()
	c := NewAnthropicClient(srv.URL, testKey, "m", "high", time.Second)
	if _, err := c.GenerateJSON(context.Background(), "s", "u"); err != nil {
		t.Fatal(err)
	}
	oc, ok := cap.body["output_config"].(map[string]any)
	if !ok || oc["effort"] != "high" {
		t.Fatalf("output_config=%v", cap.body["output_config"])
	}
}

func TestAnthropicStopReasonsAndEmpty(t *testing.T) {
	cases := map[string]struct{ resp, want string }{
		"refusal":   {`{"content":[{"type":"text","text":"no"}],"stop_reason":"refusal"}`, "declined"},
		"truncated": {`{"content":[{"type":"text","text":"{"}],"stop_reason":"max_tokens"}`, "truncated"},
		"empty":     {`{"content":[{"type":"thinking","thinking":"x"}],"stop_reason":"end_turn"}`, "empty"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var cap captured
			srv := newCapture(t, 200, tc.resp, &cap)
			defer srv.Close()
			c := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
			_, err := c.GenerateJSON(context.Background(), "s", "u")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestAnthropicUnknownStopReasonTolerated(t *testing.T) {
	var cap captured
	srv := newCapture(t, 200, `{"content":[{"type":"text","text":"{\"k\":2}"}],"stop_reason":"pause_turn"}`, &cap)
	defer srv.Close()
	c := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
	out, err := c.GenerateJSON(context.Background(), "s", "u")
	if err != nil || out != `{"k":2}` {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestAnthropicErrorBodySurfacedWithoutKey(t *testing.T) {
	var cap captured
	body := fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","message":"bad key %s here"}}`, testKey)
	srv := newCapture(t, 400, body, &cap)
	defer srv.Close()
	c := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
	_, err := c.GenerateJSON(context.Background(), "s", "u")
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"400", "invalid_request_error", "bad key"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err %q missing %q", err, want)
		}
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("key leaked: %v", err)
	}
}

func TestAnthropicRetryAfter429(t *testing.T) {
	var calls int32
	var waits []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("retry-after", "3")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`)
			return
		}
		_, _ = io.WriteString(w, anthropicOK(`{"ok":true}`))
	}))
	defer srv.Close()
	c := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
	c.wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	out, err := c.GenerateJSON(context.Background(), "s", "u")
	if err != nil || out != `{"ok":true}` {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if calls != 2 || len(waits) != 1 || waits[0] != 3*time.Second {
		t.Fatalf("calls=%d waits=%v", calls, waits)
	}
}

func TestRetryGivesUpAndSkipsNonRetryable(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(529)
	}))
	defer srv.Close()
	c := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
	c.wait = noWait
	if _, err := c.GenerateJSON(context.Background(), "s", "u"); err == nil || !strings.Contains(err.Error(), "529") {
		t.Fatalf("err=%v", err)
	}
	if calls != 3 {
		t.Fatalf("calls=%d want 3", calls)
	}

	calls = 0
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(401)
	}))
	defer srv401.Close()
	c = NewAnthropicClient(srv401.URL, testKey, "m", "", time.Second)
	c.wait = noWait
	_, _ = c.GenerateJSON(context.Background(), "s", "u")
	if calls != 1 {
		t.Fatalf("401 calls=%d want 1", calls)
	}
}

func TestRetryStopsWhenContextDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	c := NewOpenAIClient(srv.URL, testKey, "m", time.Second)
	c.wait = func(ctx context.Context, d time.Duration) error { return context.Canceled }
	_, err := c.GenerateJSON(context.Background(), "s", "u")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestRetryAfterCapped(t *testing.T) {
	resp := &http.Response{Header: http.Header{"Retry-After": []string{"900"}}}
	if d := retryDelay(resp, 0); d != 30*time.Second {
		t.Fatalf("d=%v", d)
	}
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal?token=abc", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	own := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}

	a := NewAnthropicClient(srv.URL, testKey, "m", "", time.Second)
	a.Client = own
	o := NewOpenAIClient(srv.URL, testKey, "m", time.Second)
	o.Client = own
	for name, gen := range map[string]func() (string, error){
		"anthropic": func() (string, error) { return a.GenerateJSON(context.Background(), "s", "u") },
		"openai":    func() (string, error) { return o.GenerateJSON(context.Background(), "s", "u") },
	} {
		_, err := gen()
		if err == nil || !strings.Contains(err.Error(), "307") || strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "token=abc") {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	if leaked.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", leaked.Load())
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	at := func(d time.Duration) *http.Response {
		return &http.Response{Header: http.Header{"Retry-After": []string{time.Now().Add(d).UTC().Format(http.TimeFormat)}}}
	}
	if d := retryDelay(at(10*time.Second), 0); d <= 7*time.Second || d > 10*time.Second {
		t.Fatalf("d=%v", d)
	}
	if d := retryDelay(at(time.Hour), 0); d != 30*time.Second {
		t.Fatalf("capped d=%v", d)
	}
	if d := retryDelay(at(-time.Hour), 0); d != 0 {
		t.Fatalf("past d=%v", d)
	}
}

func TestConnectionErrorRedactsKey(t *testing.T) {
	c := NewAnthropicClient("http://127.0.0.1:1/"+testKey, testKey, "m", "", time.Second)
	c.wait = noWait
	_, err := c.GenerateJSON(context.Background(), "s", "u")
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("err=%v", err)
	}
}

func TestOpenAIRequestShapeAndExtraction(t *testing.T) {
	var cap captured
	srv := newCapture(t, 200, `{"choices":[{"message":{"content":"Here: {\"x\":1}"},"finish_reason":"stop"}]}`, &cap)
	defer srv.Close()
	c := NewOpenAIClient(srv.URL+"/v1/", testKey, "gpt-x", time.Second)
	out, err := c.GenerateJSON(context.Background(), "sys", "usr")
	if err != nil || out != `{"x":1}` {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if cap.path != "/v1/chat/completions" {
		t.Fatalf("path=%q", cap.path)
	}
	if cap.headers.Get("authorization") != "Bearer "+testKey || cap.headers.Get("content-type") != "application/json" {
		t.Fatalf("headers=%v", cap.headers)
	}
	if cap.body["model"] != "gpt-x" {
		t.Fatalf("body=%v", cap.body)
	}
	rf := cap.body["response_format"].(map[string]any)
	if rf["type"] != "json_object" {
		t.Fatalf("response_format=%v", rf)
	}
	msgs := cap.body["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != "sys" ||
		msgs[1].(map[string]any)["role"] != "user" || msgs[1].(map[string]any)["content"] != "usr" {
		t.Fatalf("messages=%v", msgs)
	}
}

func TestOpenAIErrorsAndTruncation(t *testing.T) {
	cases := map[string]struct {
		status int
		resp   string
		want   string
	}{
		"length":  {200, `{"choices":[{"message":{"content":"{"},"finish_reason":"length"}]}`, "truncated"},
		"empty":   {200, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`, "empty"},
		"nochoic": {200, `{"choices":[]}`, "no choices"},
		"apierr":  {400, fmt.Sprintf(`{"error":{"message":"oops %s","type":"invalid_request_error"}}`, testKey), "invalid_request_error"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var cap captured
			srv := newCapture(t, tc.status, tc.resp, &cap)
			defer srv.Close()
			c := NewOpenAIClient(srv.URL, testKey, "m", time.Second)
			_, err := c.GenerateJSON(context.Background(), "s", "u")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Fatalf("key leaked: %v", err)
			}
		})
	}
}

func TestOpenAIRetryAfter429(t *testing.T) {
	var calls int32
	var waits []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewOpenAIClient(srv.URL, testKey, "m", time.Second)
	c.wait = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	if _, err := c.GenerateJSON(context.Background(), "s", "u"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(waits) != 1 || waits[0] != 2*time.Second {
		t.Fatalf("calls=%d waits=%v", calls, waits)
	}
}

func envOf(m map[string]string) ProviderEnv {
	return ProviderEnv{
		Getenv: func(k string) string { return m[k] },
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := m["file:"+p]; ok {
				return []byte(v), nil
			}
			return nil, errors.New("not found")
		},
	}
}

func TestNewProviderClient(t *testing.T) {
	type tc struct {
		name    string
		cfg     ProviderConfig
		env     map[string]string
		wantErr string
		check   func(*testing.T, ResolvedProvider)
	}
	tests := []tc{
		{name: "ollama default", cfg: ProviderConfig{OllamaURL: "http://x"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Hosted || r.Client == nil || r.Model != DefaultModel {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "ollama no url", cfg: ProviderConfig{Provider: "ollama"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Client != nil {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "unknown", cfg: ProviderConfig{Provider: "bogus"}, wantErr: "unknown llm provider"},
		{name: "anthropic missing key", cfg: ProviderConfig{Provider: "anthropic"}, wantErr: "no API key"},
		{name: "anthropic fallback key", cfg: ProviderConfig{Provider: "anthropic"}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, check: func(t *testing.T, r ResolvedProvider) {
			if !r.Hosted || r.Model != DefaultAnthropicModel || r.Host != "api.anthropic.com" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "anthropic ignores openai key", cfg: ProviderConfig{Provider: "anthropic"}, env: map[string]string{"OPENAI_API_KEY": "k"}, wantErr: "no API key"},
		{name: "key file trimmed", cfg: ProviderConfig{Provider: "openai", Model: "m"}, env: map[string]string{"HOLT_LLM_API_KEY_FILE": "/k", "file:/k": " abc\n"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Client.(*OpenAIClient).APIKey != "abc" || r.Host != "api.openai.com" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "explicit key wins", cfg: ProviderConfig{Provider: "openai", Model: "m"}, env: map[string]string{"HOLT_LLM_API_KEY": "a", "OPENAI_API_KEY": "b"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Client.(*OpenAIClient).APIKey != "a" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "openai needs model", cfg: ProviderConfig{Provider: "openai"}, env: map[string]string{"OPENAI_API_KEY": "k"}, wantErr: "--model is required"},
		{name: "bad effort", cfg: ProviderConfig{Provider: "anthropic", Effort: "turbo"}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, wantErr: "invalid llm effort"},
		{name: "effort on openai", cfg: ProviderConfig{Provider: "openai", Model: "m", Effort: "low"}, env: map[string]string{"OPENAI_API_KEY": "k"}, wantErr: "only supported"},
		{name: "effort set", cfg: ProviderConfig{Provider: "anthropic", Effort: "XHigh", URL: "https://proxy.example/"}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Client.(*AnthropicClient).Effort != "xhigh" || r.Host != "proxy.example" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "http remote rejected", cfg: ProviderConfig{Provider: "anthropic", URL: "http://llm.example.com"}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, wantErr: "must use https"},
		{name: "http remote allowed", cfg: ProviderConfig{Provider: "anthropic", URL: "http://llm.example.com", AllowInsecureHTTP: true}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Origin != "http://llm.example.com" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "http localhost", cfg: ProviderConfig{Provider: "openai", Model: "m", URL: "http://localhost:8080/v1"}, env: map[string]string{"OPENAI_API_KEY": "k"}, check: func(t *testing.T, r ResolvedProvider) {
			if r.Origin != "http://localhost:8080" {
				t.Fatalf("%+v", r)
			}
		}},
		{name: "http 127.0.0.2", cfg: ProviderConfig{Provider: "openai", Model: "m", URL: "http://127.0.0.2:1"}, env: map[string]string{"OPENAI_API_KEY": "k"}},
		{name: "http ipv6 loopback", cfg: ProviderConfig{Provider: "openai", Model: "m", URL: "http://[::1]:1"}, env: map[string]string{"OPENAI_API_KEY": "k"}},
		{name: "http lookalike host", cfg: ProviderConfig{Provider: "openai", Model: "m", URL: "http://localhost.evil.com"}, env: map[string]string{"OPENAI_API_KEY": "k"}, wantErr: "must use https"},
		{name: "userinfo rejected", cfg: ProviderConfig{Provider: "openai", Model: "m", URL: "https://user:pw@api.example.com"}, env: map[string]string{"OPENAI_API_KEY": "k"}, wantErr: "credentials in the URL"},
		{name: "bad url", cfg: ProviderConfig{Provider: "anthropic", URL: "nope"}, env: map[string]string{"ANTHROPIC_API_KEY": "k"}, wantErr: "invalid --llm-url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewProviderClient(tt.cfg, envOf(tt.env))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err=%v want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

func TestErrorBodyKeyStraddlingCapIsRedacted(t *testing.T) {
	key := "sk-" + strings.Repeat("k", 77)
	for _, filler := range []int{450, 500, 509} {
		pad := strings.Repeat("f", filler)
		bodies := map[string]string{
			"anthropic-json": fmt.Sprintf(`{"type":"error","error":{"type":"invalid_request_error","message":"%s%s"}}`, pad, key),
			"anthropic-raw":  pad + key,
			"openai-json":    fmt.Sprintf(`{"error":{"message":"%s%s","type":"invalid_request_error"}}`, pad, key),
			"openai-raw":     pad + key,
		}
		for name, body := range bodies {
			var cap captured
			srv := newCapture(t, 400, body, &cap)
			var err error
			if strings.HasPrefix(name, "anthropic") {
				_, err = NewAnthropicClient(srv.URL, key, "m", "", time.Second).GenerateJSON(context.Background(), "s", "u")
			} else {
				_, err = NewOpenAIClient(srv.URL, key, "m", time.Second).GenerateJSON(context.Background(), "s", "u")
			}
			srv.Close()
			if err == nil {
				t.Fatalf("%s/%d: expected error", name, filler)
			}
			if strings.Contains(err.Error(), "kkkkkkkk") {
				t.Fatalf("%s/%d: part of key leaked: %v", name, filler, err)
			}
		}
	}
}

func TestRetryAfterHugeValueClamped(t *testing.T) {
	for _, v := range []string{"9223372037", "99999999999999"} {
		resp := &http.Response{Header: http.Header{"Retry-After": []string{v}}}
		if d := retryDelay(resp, 0); d != maxRetryAfter {
			t.Fatalf("%s: d=%v", v, d)
		}
	}
}
