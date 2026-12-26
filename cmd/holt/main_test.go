package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/store"
)

func TestVersionSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code=%d want 0; stderr=%s", code, stderr.String())
	}
	if stdout.String() != "holt 1.0.0\n" {
		t.Fatalf("stdout=%q want %q", stdout.String(), "holt 1.0.0\n")
	}
}

func TestMCPSubcommandStdio(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	code := run([]string{"mcp", "-url", "http://127.0.0.1:8790", "-harness", "cli-test"}, strings.NewReader(in), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code=%d want 0; stderr=%s", code, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC replies, got %d: %s", len(lines), stdout.String())
	}

	var initReply map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &initReply); err != nil {
		t.Fatalf("decode init reply: %v", err)
	}
	info := initReply["result"].(map[string]any)["serverInfo"].(map[string]any)
	if info["name"] != "holt" || info["version"] != "1.0.0" {
		t.Fatalf("unexpected serverInfo: %+v", info)
	}
}

func TestUnknownSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"bogus"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit code=%d want 2", code)
	}
	if !strings.Contains(stderr.String(), "unknown subcommand") {
		t.Fatalf("expected unknown subcommand error, got %q", stderr.String())
	}
}

func TestDistillSubcommandCLI(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "distill-cli.db")

	st, err := store.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ctx := context.Background()
	for _, id := range []string{"c1", "c2"} {
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID:      id,
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Note " + id,
			Content: "Operational detail for " + id,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seeded db: %v", err)
	}

	mockOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings": [][]float64{{1.0, 0.0}},
			})
		case "/api/chat":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{
					"content": `{"merges":[],"contradictions":[],"rewrites":[],"insights":[]}`,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockOllama.Close()

	// Dry-run JSON mode with all ticket-specified flags.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"distill",
		"--db", dbPath,
		"--ollama-url", mockOllama.URL,
		"--model", "qwen3.5:9b",
		"--token", "test-tok",
		"--dry-run",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("distill --dry-run --json exit=%d want 0; stderr=%s", code, stderr.String())
	}

	var sum distill.Summary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatalf("decode distill JSON: %v; out=%s", err, stdout.String())
	}
	if !sum.DryRun || sum.Scanned != 2 {
		t.Fatalf("unexpected distill summary: %+v", sum)
	}

	// Text mode without dry-run.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"distill",
		"--db", dbPath,
		"--ollama-url", "",
		"--format", "text",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("distill text exit=%d want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Holt Distill Summary [applied]") {
		t.Fatalf("unexpected text summary: %s", stdout.String())
	}

	// Invalid format flag returns exit code 2.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"distill", "--db", ":memory:", "--format", "yaml"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2 for invalid format, got %d", code)
	}
}

func TestDistillHostedProviderFlags(t *testing.T) {
	t.Setenv("HOLT_LLM_API_KEY", "")
	t.Setenv("HOLT_LLM_API_KEY_FILE", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	var stdout, stderr bytes.Buffer
	base := []string{"distill", "--db", ":memory:", "--ollama-url", "", "--dry-run"}
	run2 := func(extra ...string) int {
		stdout.Reset()
		stderr.Reset()
		return run(append(append([]string{}, base...), extra...), strings.NewReader(""), &stdout, &stderr)
	}

	if code := run2("--llm-provider", "bogus"); code != 2 || !strings.Contains(stderr.String(), "unknown llm provider") {
		t.Fatalf("bogus: code=%d stderr=%s", code, stderr.String())
	}
	if code := run2("--llm-provider", "anthropic"); code != 2 || !strings.Contains(stderr.String(), "no API key") {
		t.Fatalf("missing key: code=%d stderr=%s", code, stderr.String())
	}

	t.Setenv("OPENAI_API_KEY", "sk-cli-secret")
	if code := run2("--llm-provider", "openai"); code != 2 || !strings.Contains(stderr.String(), "--model is required") {
		t.Fatalf("openai model: code=%d stderr=%s", code, stderr.String())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	code := run2("--llm-provider", "openai", "--model", "m", "--llm-url", srv.URL)
	if code != 0 {
		t.Fatalf("openai run: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "memory content will be sent to http://127.0.0.1:") || strings.Contains(stderr.String(), "sk-cli-secret") {
		t.Fatalf("stderr=%s", stderr.String())
	}

	if code := run2("--llm-provider", "openai", "--model", "m", "--llm-url", "http://llm.example.com/v1"); code != 2 || !strings.Contains(stderr.String(), "must use https") {
		t.Fatalf("http remote: code=%d stderr=%s", code, stderr.String())
	}
	if code := run2("--llm-provider", "openai", "--model", "m", "--llm-url", "https://user:pw@llm.example.com/v1"); code != 2 || strings.Contains(stderr.String(), "pw@") {
		t.Fatalf("userinfo: code=%d stderr=%s", code, stderr.String())
	}
	t.Setenv("HOLT_LLM_ALLOW_INSECURE_HTTP", "1")
	code = run2("--llm-provider", "openai", "--model", "m", "--llm-url", "http://127.0.0.1:1/secret/path")
	if code != 0 || strings.Contains(stderr.String(), "secret/path") {
		t.Fatalf("allow insecure: code=%d stderr=%s", code, stderr.String())
	}
}
