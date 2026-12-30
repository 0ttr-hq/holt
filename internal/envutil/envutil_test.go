package envutil

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
)

func unsetEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("os.Unsetenv(%q): %v", k, err)
		}
	}
}

func newTestLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
}

func countLines(s string) int {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func TestLegacyVarEmitsSingleStructuredWarningWithoutValue(t *testing.T) {
	unsetEnv(t, "HOLT_TOKEN", "MEMORY_SERVICE_TOKEN")
	const secret = "super-secret-sentinel-token-9f8e7d6c"
	t.Setenv("MEMORY_SERVICE_TOKEN", secret)

	var buf bytes.Buffer
	r := NewReader(newTestLogger(&buf))

	got := r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "")
	if got != secret {
		t.Fatalf("got %q, want %q", got, secret)
	}

	out := buf.String()
	if countLines(out) != 1 {
		t.Fatalf("expected 1 warning line, got %d: %q", countLines(out), out)
	}
	for _, want := range []string{
		"level=WARN",
		`msg="deprecated environment variable read"`,
		"legacy_var=MEMORY_SERVICE_TOKEN",
		"replacement_var=HOLT_TOKEN",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected log %q to contain %q", out, want)
		}
	}
	if strings.Contains(out, secret) {
		t.Fatalf("log output leaked secret env value: %q", out)
	}
}

func TestDeduplicatesRepeatedLegacyReads(t *testing.T) {
	unsetEnv(t, "HOLT_TOKEN", "MEMORY_SERVICE_TOKEN")
	const secret = "sentinel-repeat-token-xyz"
	t.Setenv("MEMORY_SERVICE_TOKEN", secret)

	var buf bytes.Buffer
	r := NewReader(newTestLogger(&buf))

	for i := 0; i < 5; i++ {
		if got := r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", ""); got != secret {
			t.Fatalf("read %d: got %q, want %q", i, got, secret)
		}
	}

	out := buf.String()
	if countLines(out) != 1 {
		t.Fatalf("expected exactly 1 warning after 5 reads, got %d: %q", countLines(out), out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("log output leaked secret value: %q", out)
	}
}

func TestCanonicalOnlyAndCanonicalPrecedenceEmitZeroWarnings(t *testing.T) {
	unsetEnv(t,
		"HOLT_HOST", "MEMORY_SERVICE_HOST",
		"HOLT_PORT", "MEMORY_SERVICE_PORT",
		"HOLT_EMBED_URL", "OLLAMA_EMBED_URL",
		"HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT",
		"HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE",
		"HOLT_MCP_HARNESS", "HOLT_CALLER", "MEMORY_MCP_HARNESS",
	)

	// Canonical only: zero warnings.
	t.Setenv("HOLT_HOST", "0.0.0.0")
	t.Setenv("HOLT_PORT", "9100")
	t.Setenv("HOLT_EMBED_URL", "")
	t.Setenv("HOLT_EMBED_TIMEOUT", "12.5")
	t.Setenv("HOLT_MCP_ALLOW_WRITE", "1")
	t.Setenv("HOLT_CALLER", "agent-a")

	var buf bytes.Buffer
	r := NewReader(newTestLogger(&buf))

	if got := r.NonBlank("HOLT_HOST", "MEMORY_SERVICE_HOST", "127.0.0.1"); got != "0.0.0.0" {
		t.Fatalf("host=%q want 0.0.0.0", got)
	}
	if got := r.Int("HOLT_PORT", "MEMORY_SERVICE_PORT", 8790); got != 9100 {
		t.Fatalf("port=%d want 9100", got)
	}
	if got := r.String("HOLT_EMBED_URL", "OLLAMA_EMBED_URL", "http://default"); got != "" {
		t.Fatalf("embedURL=%q want empty string", got)
	}
	if got := r.Float64("HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT", 5.0); got != 12.5 {
		t.Fatalf("timeout=%v want 12.5", got)
	}
	if got := r.Bool("HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE", false); !got {
		t.Fatalf("allowWrite=false want true")
	}
	if got := r.FirstNonBlank([]string{"HOLT_MCP_HARNESS", "HOLT_CALLER"}, "MEMORY_MCP_HARNESS", "mcp"); got != "agent-a" {
		t.Fatalf("harness=%q want agent-a", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 warnings when only canonical vars set, got: %q", buf.String())
	}

	// Both canonical and legacy set: canonical wins, zero warnings.
	t.Setenv("MEMORY_SERVICE_HOST", "10.0.0.1")
	t.Setenv("MEMORY_SERVICE_PORT", "9200")
	t.Setenv("OLLAMA_EMBED_URL", "http://legacy-ollama/api/embed")
	t.Setenv("OLLAMA_EMBED_TIMEOUT", "99.0")
	t.Setenv("MEMORY_MCP_ALLOW_WRITE", "0")
	t.Setenv("MEMORY_MCP_HARNESS", "legacy-harness")
	t.Setenv("HOLT_MCP_HARNESS", "canonical-harness")

	buf.Reset()
	r2 := NewReader(newTestLogger(&buf))

	if got := r2.NonBlank("HOLT_HOST", "MEMORY_SERVICE_HOST", "127.0.0.1"); got != "0.0.0.0" {
		t.Fatalf("host=%q want 0.0.0.0", got)
	}
	if got := r2.Int("HOLT_PORT", "MEMORY_SERVICE_PORT", 8790); got != 9100 {
		t.Fatalf("port=%d want 9100", got)
	}
	if got := r2.String("HOLT_EMBED_URL", "OLLAMA_EMBED_URL", "http://default"); got != "" {
		t.Fatalf("embedURL=%q want empty string from canonical HOLT_EMBED_URL", got)
	}
	if got := r2.Float64("HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT", 5.0); got != 12.5 {
		t.Fatalf("timeout=%v want 12.5", got)
	}
	if got := r2.Bool("HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE", false); !got {
		t.Fatalf("allowWrite=false want true")
	}
	if got := r2.FirstNonBlank([]string{"HOLT_MCP_HARNESS", "HOLT_CALLER"}, "MEMORY_MCP_HARNESS", "mcp"); got != "canonical-harness" {
		t.Fatalf("harness=%q want canonical-harness", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 warnings when both canonical and legacy set, got: %q", buf.String())
	}
}

func TestEmptyLegacyVarsBehavior(t *testing.T) {
	unsetEnv(t,
		"HOLT_TOKEN", "MEMORY_SERVICE_TOKEN",
		"HOLT_PORT", "MEMORY_SERVICE_PORT",
		"HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE",
		"HOLT_EMBED_URL", "OLLAMA_EMBED_URL",
	)

	// Empty non-blank legacy vars do not warn.
	t.Setenv("MEMORY_SERVICE_TOKEN", "")
	t.Setenv("MEMORY_SERVICE_PORT", "   ")
	t.Setenv("MEMORY_MCP_ALLOW_WRITE", "")

	var buf bytes.Buffer
	r := NewReader(newTestLogger(&buf))

	if got := r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "def"); got != "def" {
		t.Fatalf("token=%q want def", got)
	}
	if got := r.Int("HOLT_PORT", "MEMORY_SERVICE_PORT", 8790); got != 8790 {
		t.Fatalf("port=%d want 8790", got)
	}
	if got := r.Bool("HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE", false); got {
		t.Fatalf("allowWrite=true want false")
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 warnings for blank non-empty-only vars, got: %q", buf.String())
	}

	// Explicit empty string on String() (LookupEnv semantics) honors "" and warns.
	t.Setenv("OLLAMA_EMBED_URL", "")
	if got := r.String("HOLT_EMBED_URL", "OLLAMA_EMBED_URL", "http://default"); got != "" {
		t.Fatalf("embedURL=%q want empty string", got)
	}
	if countLines(buf.String()) != 1 || !strings.Contains(buf.String(), "legacy_var=OLLAMA_EMBED_URL") {
		t.Fatalf("expected 1 warning for explicit empty OLLAMA_EMBED_URL, got: %q", buf.String())
	}
}

func TestBufferedReaderFlushAndDedupAcrossFlush(t *testing.T) {
	unsetEnv(t, "HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "HOLT_TOKEN_FILE", "MEMORY_SERVICE_TOKEN_FILE")
	const tokVal = "buffered-secret-value-123"
	const fileVal = "/tmp/buffered-secret-path.tok"
	t.Setenv("MEMORY_SERVICE_TOKEN", tokVal)
	t.Setenv("MEMORY_SERVICE_TOKEN_FILE", fileVal)

	r := NewBufferedReader()
	_ = r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "")
	_ = r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "")

	var buf bytes.Buffer
	// Before Flush, nothing is logged.
	if buf.Len() != 0 {
		t.Fatalf("expected empty buffer before Flush")
	}

	r.Flush(newTestLogger(&buf))
	if countLines(buf.String()) != 1 {
		t.Fatalf("expected 1 buffered warning after Flush, got %d: %q", countLines(buf.String()), buf.String())
	}

	// Re-reading already-seen legacy var after Flush emits nothing.
	_ = r.NonBlank("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN", "")
	if countLines(buf.String()) != 1 {
		t.Fatalf("expected no duplicate warning after Flush, got %d: %q", countLines(buf.String()), buf.String())
	}

	// Reading a new legacy var after Flush emits immediately.
	_ = r.NonBlank("HOLT_TOKEN_FILE", "MEMORY_SERVICE_TOKEN_FILE", "")
	if countLines(buf.String()) != 2 {
		t.Fatalf("expected 2 warnings total, got %d: %q", countLines(buf.String()), buf.String())
	}
	if strings.Contains(buf.String(), tokVal) || strings.Contains(buf.String(), fileVal) {
		t.Fatalf("log output leaked env values: %q", buf.String())
	}
}

func TestConcurrentLegacyReadsEmitOnce(t *testing.T) {
	unsetEnv(t, "HOLT_HOST", "MEMORY_SERVICE_HOST")
	t.Setenv("MEMORY_SERVICE_HOST", "127.0.0.2")

	var buf bytes.Buffer
	var mu sync.Mutex
	handler := slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	r := NewReader(slog.New(handler))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.NonBlank("HOLT_HOST", "MEMORY_SERVICE_HOST", "127.0.0.1")
		}()
	}
	wg.Wait()

	if countLines(buf.String()) != 1 {
		t.Fatalf("expected exactly 1 warning under concurrency, got %d: %q", countLines(buf.String()), buf.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}
