package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/feedback"
	"github.com/0ttr-hq/holt/internal/store"
	"github.com/0ttr-hq/holt/internal/telemetry"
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

func TestServeRejectsInvalidRetrievalFlags(t *testing.T) {
	cases := [][]string{
		{"serve", "--rrf-k", "0"},
		{"serve", "--rrf-k", "-3"},
		{"serve", "--recency-half-life-days", "-1"},
		{"serve", "--dedup-threshold", "-0.1"},
		{"serve", "--dedup-threshold", "1.1"},
		{"serve", "--dedup-threshold", "NaN"},
		{"serve", "--dedup-threshold", "Inf"},
		{"serve", "--dedup-mode", "replace"},
		{"serve", "--downrank-weight", "0"},
		{"serve", "--downrank-weight", "-0.2"},
		{"serve", "--downrank-weight", "1"},
		{"serve", "--downrank-weight", "1.5"},
		{"serve", "--downrank-weight", "NaN"},
		{"serve", "--downrank-weight", "Inf"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := run(args, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("run(%v) exit=%d, want 2; stderr=%s", args, code, stderr.String())
		}
		if stderr.Len() == 0 {
			t.Fatalf("run(%v) expected error message on stderr", args)
		}
	}
}

func TestServeAcceptsDedupAndProvenanceFlags(t *testing.T) {
	// Pass an empty --db so store.Open fails cleanly with exit 1 after all flags
	// and validations pass (invalid flags would exit 2).
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"serve",
		"--db", "",
		"--dedup-threshold", "0.85",
		"--dedup-mode", "link",
		"--downrank-weight", "0.3",
		"--require-provenance",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 (store open failure after valid flags), got %d; stderr=%s", code, stderr.String())
	}

	// Verify HOLT_REQUIRE_PROVENANCE env helper parsing.
	t.Setenv("HOLT_REQUIRE_PROVENANCE", "1")
	if !envBoolOrDefault("HOLT_REQUIRE_PROVENANCE", false) {
		t.Fatalf("expected true for HOLT_REQUIRE_PROVENANCE=1")
	}
	t.Setenv("HOLT_REQUIRE_PROVENANCE", "TRUE")
	if !envBoolOrDefault("HOLT_REQUIRE_PROVENANCE", false) {
		t.Fatalf("expected true for HOLT_REQUIRE_PROVENANCE=TRUE")
	}
	t.Setenv("HOLT_REQUIRE_PROVENANCE", "0")
	if envBoolOrDefault("HOLT_REQUIRE_PROVENANCE", true) {
		t.Fatalf("expected false for HOLT_REQUIRE_PROVENANCE=0")
	}
}

var allHoltAndLegacyEnvVars = []string{
	"HOLT_HOST", "MEMORY_SERVICE_HOST",
	"HOLT_PORT", "MEMORY_SERVICE_PORT",
	"HOLT_DB", "MEMORY_SERVICE_DB",
	"HOLT_EMBED_URL", "OLLAMA_EMBED_URL",
	"HOLT_EMBED_MODEL", "OLLAMA_EMBED_MODEL",
	"HOLT_EMBED_TIMEOUT", "OLLAMA_EMBED_TIMEOUT",
	"HOLT_TOKEN", "MEMORY_SERVICE_TOKEN",
	"HOLT_TOKEN_FILE", "MEMORY_SERVICE_TOKEN_FILE",
	"HOLT_WEBHOOK_URL", "MEMORY_SERVICE_WEBHOOK_URL",
	"HOLT_OLLAMA_URL", "OLLAMA_URL",
	"HOLT_URL", "MEMORY_SERVICE_URL",
	"HOLT_MCP_ALLOW_WRITE", "MEMORY_MCP_ALLOW_WRITE",
	"HOLT_MCP_HARNESS", "HOLT_CALLER", "MEMORY_MCP_HARNESS",
	"HOLT_TELEMETRY", "HOLT_TELEMETRY_FILE", "DO_NOT_TRACK",
}

func clearAllEnvVars(t *testing.T) {
	t.Helper()
	for _, k := range allHoltAndLegacyEnvVars {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("os.Unsetenv(%q): %v", k, err)
		}
	}
}

func deprecationWarningLines(stderr string) []string {
	var lines []string
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, `msg="deprecated environment variable read"`) {
			lines = append(lines, line)
		}
	}
	return lines
}

func assertDeprecationPairs(t *testing.T, stderr string, wantPairs [][2]string) {
	t.Helper()
	lines := deprecationWarningLines(stderr)
	if len(lines) != len(wantPairs) {
		t.Fatalf("expected %d deprecation warnings, got %d:\n%s", len(wantPairs), len(lines), stderr)
	}
	for _, pair := range wantPairs {
		wantLegacy := "legacy_var=" + pair[0]
		wantReplacement := "replacement_var=" + pair[1]
		count := 0
		for _, line := range lines {
			var hasWarn, hasLegacy, hasReplacement bool
			for _, field := range strings.Fields(line) {
				switch field {
				case "level=WARN":
					hasWarn = true
				case wantLegacy:
					hasLegacy = true
				case wantReplacement:
					hasReplacement = true
				}
			}
			if hasWarn && hasLegacy && hasReplacement {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 WARN for %s -> %s, got %d in:\n%s", pair[0], pair[1], count, stderr)
		}
	}
}

func TestServeDeprecationTelemetry(t *testing.T) {
	t.Run("legacy vars warn once each without logging values", func(t *testing.T) {
		clearAllEnvVars(t)
		const (
			secretToken   = "sentinel-serve-secret-token-a1b2c3"
			secretWebhook = "https://user:pass-sentinel@hooks.example.test/secret"
		)
		t.Setenv("MEMORY_SERVICE_HOST", "127.0.0.2")
		t.Setenv("MEMORY_SERVICE_PORT", "9876")
		t.Setenv("MEMORY_SERVICE_DB", "/tmp/legacy-serve-db-path.db")
		t.Setenv("OLLAMA_EMBED_URL", "")
		t.Setenv("OLLAMA_EMBED_MODEL", "legacy-embed-model-x")
		t.Setenv("OLLAMA_EMBED_TIMEOUT", "7.5")
		t.Setenv("MEMORY_SERVICE_TOKEN", secretToken)
		t.Setenv("MEMORY_SERVICE_WEBHOOK_URL", secretWebhook)

		// Pass --db "" so store.Open fails cleanly after flags + resolveToken run.
		var stdout, stderr bytes.Buffer
		code := run([]string{"serve", "--db", "", "--token", ""}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit=%d want 1; stderr=%s", code, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", stdout.String())
		}

		assertDeprecationPairs(t, stderr.String(), [][2]string{
			{"MEMORY_SERVICE_HOST", "HOLT_HOST"},
			{"MEMORY_SERVICE_PORT", "HOLT_PORT"},
			{"MEMORY_SERVICE_DB", "HOLT_DB"},
			{"OLLAMA_EMBED_URL", "HOLT_EMBED_URL"},
			{"OLLAMA_EMBED_MODEL", "HOLT_EMBED_MODEL"},
			{"OLLAMA_EMBED_TIMEOUT", "HOLT_EMBED_TIMEOUT"},
			{"MEMORY_SERVICE_TOKEN", "HOLT_TOKEN"},
			{"MEMORY_SERVICE_WEBHOOK_URL", "HOLT_WEBHOOK_URL"},
		})

		for _, forbidden := range []string{
			secretToken,
			secretWebhook,
			"127.0.0.2",
			"9876",
			"/tmp/legacy-serve-db-path.db",
			"legacy-embed-model-x",
			"7.5",
		} {
			if strings.Contains(stderr.String(), forbidden) {
				t.Fatalf("stderr leaked legacy env value %q:\n%s", forbidden, stderr.String())
			}
		}
	})

	t.Run("legacy token file warns once without logging path or content", func(t *testing.T) {
		clearAllEnvVars(t)
		const secretContent = "sentinel-file-token-content-z9y8x7"
		tokPath := filepath.Join(t.TempDir(), "sentinel-secret-file.tok")
		if err := os.WriteFile(tokPath, []byte(secretContent+"\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		t.Setenv("MEMORY_SERVICE_TOKEN_FILE", tokPath)

		var stdout, stderr bytes.Buffer
		code := run([]string{"serve", "--db", ""}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit=%d want 1; stderr=%s", code, stderr.String())
		}

		assertDeprecationPairs(t, stderr.String(), [][2]string{
			{"MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE"},
		})
		if strings.Contains(stderr.String(), tokPath) || strings.Contains(stderr.String(), secretContent) {
			t.Fatalf("stderr leaked token file path or content:\n%s", stderr.String())
		}
	})

	t.Run("help flag suppresses deprecation warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		t.Setenv("MEMORY_SERVICE_HOST", "127.0.0.2")
		t.Setenv("MEMORY_SERVICE_TOKEN", "sentinel-help-token")

		var stdout, stderr bytes.Buffer
		code := run([]string{"serve", "--help"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if got := deprecationWarningLines(stderr.String()); len(got) != 0 {
			t.Fatalf("expected 0 deprecation warnings on --help, got:\n%s", stderr.String())
		}
	})

	t.Run("canonical HOLT_* vars emit zero deprecation warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		tokPath := filepath.Join(t.TempDir(), "canonical.tok")
		if err := os.WriteFile(tokPath, []byte("canonical-file-token\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		t.Setenv("HOLT_HOST", "127.0.0.1")
		t.Setenv("HOLT_PORT", "8791")
		t.Setenv("HOLT_DB", ":memory:")
		t.Setenv("HOLT_EMBED_URL", "")
		t.Setenv("HOLT_EMBED_MODEL", "nomic-embed-text")
		t.Setenv("HOLT_EMBED_TIMEOUT", "5.0")
		t.Setenv("HOLT_TOKEN_FILE", tokPath)
		t.Setenv("HOLT_WEBHOOK_URL", "https://hooks.example.test/ok")

		var stdout, stderr bytes.Buffer
		code := run([]string{"serve", "--db", ""}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit=%d want 1; stderr=%s", code, stderr.String())
		}
		if got := deprecationWarningLines(stderr.String()); len(got) != 0 {
			t.Fatalf("expected 0 deprecation warnings with HOLT_* vars, got:\n%s", stderr.String())
		}
	})
}

func TestDistillDeprecationTelemetry(t *testing.T) {
	seedDB := func(t *testing.T) string {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "distill-env.db")
		st, err := store.Open(dbPath, nil)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}
		return dbPath
	}

	t.Run("legacy vars warn once each on stderr with clean JSON stdout", func(t *testing.T) {
		clearAllEnvVars(t)
		dbPath := seedDB(t)
		const secretToken = "sentinel-distill-secret-token-7788"

		t.Setenv("OLLAMA_URL", "")
		t.Setenv("MEMORY_SERVICE_DB", dbPath)
		t.Setenv("MEMORY_SERVICE_TOKEN", secretToken)
		t.Setenv("OLLAMA_EMBED_MODEL", "legacy-distill-embed-model")
		t.Setenv("OLLAMA_EMBED_TIMEOUT", "8.5")

		var stdout, stderr bytes.Buffer
		code := run([]string{"distill", "--dry-run", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}

		var sum distill.Summary
		if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
			t.Fatalf("stdout must be clean JSON: %v; stdout=%q", err, stdout.String())
		}

		assertDeprecationPairs(t, stderr.String(), [][2]string{
			{"OLLAMA_URL", "HOLT_OLLAMA_URL"},
			{"OLLAMA_EMBED_MODEL", "HOLT_EMBED_MODEL"},
			{"MEMORY_SERVICE_DB", "HOLT_DB"},
			{"MEMORY_SERVICE_TOKEN", "HOLT_TOKEN"},
			{"OLLAMA_EMBED_TIMEOUT", "HOLT_EMBED_TIMEOUT"},
		})
		for _, forbidden := range []string{secretToken, dbPath, "legacy-distill-embed-model", "8.5"} {
			if strings.Contains(stderr.String(), forbidden) {
				t.Fatalf("stderr leaked legacy env value %q:\n%s", forbidden, stderr.String())
			}
		}
	})

	t.Run("legacy token file warns once in distill without leaking values", func(t *testing.T) {
		clearAllEnvVars(t)
		dbPath := seedDB(t)
		const secretContent = "sentinel-distill-file-token-4455"
		tokPath := filepath.Join(t.TempDir(), "distill-secret.tok")
		if err := os.WriteFile(tokPath, []byte(secretContent+"\n"), 0o600); err != nil {
			t.Fatalf("write token file: %v", err)
		}
		t.Setenv("HOLT_OLLAMA_URL", "")
		t.Setenv("HOLT_DB", dbPath)
		t.Setenv("MEMORY_SERVICE_TOKEN_FILE", tokPath)

		var stdout, stderr bytes.Buffer
		code := run([]string{"distill", "--dry-run", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		var sum distill.Summary
		if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
			t.Fatalf("stdout must be clean JSON: %v; stdout=%q", err, stdout.String())
		}
		assertDeprecationPairs(t, stderr.String(), [][2]string{
			{"MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE"},
		})
		if strings.Contains(stderr.String(), tokPath) || strings.Contains(stderr.String(), secretContent) {
			t.Fatalf("stderr leaked token file path or content:\n%s", stderr.String())
		}
	})

	t.Run("help flag suppresses deprecation warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		t.Setenv("OLLAMA_URL", "http://127.0.0.1:11434")
		t.Setenv("MEMORY_SERVICE_TOKEN", "sentinel-help-distill")

		var stdout, stderr bytes.Buffer
		code := run([]string{"distill", "--help"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if got := deprecationWarningLines(stderr.String()); len(got) != 0 {
			t.Fatalf("expected 0 deprecation warnings on --help, got:\n%s", stderr.String())
		}
	})

	t.Run("canonical HOLT_* vars emit zero warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		dbPath := seedDB(t)
		t.Setenv("HOLT_OLLAMA_URL", "")
		t.Setenv("HOLT_DB", dbPath)
		t.Setenv("HOLT_TOKEN", "canonical-distill-token")
		t.Setenv("HOLT_EMBED_MODEL", "nomic-embed-text")
		t.Setenv("HOLT_EMBED_TIMEOUT", "5.0")

		var stdout, stderr bytes.Buffer
		code := run([]string{"distill", "--dry-run", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		var sum distill.Summary
		if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
			t.Fatalf("stdout must be clean JSON: %v; stdout=%q", err, stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr with HOLT_* vars, got:\n%s", stderr.String())
		}
	})
}

func TestMCPDeprecationTelemetry(t *testing.T) {
	rpcInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
	}, "\n") + "\n"

	verifyJSONRPC := func(t *testing.T, stdout string) {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 JSON-RPC responses on stdout, got %d: %q", len(lines), stdout)
		}
		for i, line := range lines {
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("stdout line %d is not valid JSON-RPC: %v; line=%q", i, err, line)
			}
			if obj["jsonrpc"] != "2.0" {
				t.Fatalf("stdout line %d missing jsonrpc=2.0: %+v", i, obj)
			}
		}
	}

	t.Run("legacy vars warn once each on stderr with pure JSON-RPC stdout", func(t *testing.T) {
		clearAllEnvVars(t)
		const (
			secretToken   = "sentinel-mcp-secret-token-3344"
			secretURL     = "http://127.0.0.1:9123/secret-path"
			secretFile    = "/tmp/sentinel-mcp-token-file.tok"
			secretHarness = "sentinel-legacy-harness"
		)
		t.Setenv("MEMORY_SERVICE_URL", secretURL)
		t.Setenv("MEMORY_SERVICE_TOKEN", secretToken)
		t.Setenv("MEMORY_SERVICE_TOKEN_FILE", secretFile)
		t.Setenv("MEMORY_MCP_ALLOW_WRITE", "1")
		t.Setenv("MEMORY_MCP_HARNESS", secretHarness)

		var stdout, stderr bytes.Buffer
		code := run([]string{"mcp"}, strings.NewReader(rpcInput), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}

		verifyJSONRPC(t, stdout.String())

		assertDeprecationPairs(t, stderr.String(), [][2]string{
			{"MEMORY_SERVICE_URL", "HOLT_URL"},
			{"MEMORY_SERVICE_TOKEN", "HOLT_TOKEN"},
			{"MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE"},
			{"MEMORY_MCP_ALLOW_WRITE", "HOLT_MCP_ALLOW_WRITE"},
			{"MEMORY_MCP_HARNESS", "HOLT_MCP_HARNESS"},
		})
		for _, forbidden := range []string{secretToken, secretURL, secretFile, secretHarness} {
			if strings.Contains(stderr.String(), forbidden) {
				t.Fatalf("stderr leaked legacy env value %q:\n%s", forbidden, stderr.String())
			}
		}
	})

	t.Run("help flag suppresses deprecation warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		t.Setenv("MEMORY_SERVICE_URL", "http://127.0.0.1:9123")
		t.Setenv("MEMORY_SERVICE_TOKEN", "sentinel-help-mcp")
		t.Setenv("MEMORY_MCP_ALLOW_WRITE", "1")

		var stdout, stderr bytes.Buffer
		code := run([]string{"mcp", "--help"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if got := deprecationWarningLines(stderr.String()); len(got) != 0 {
			t.Fatalf("expected 0 deprecation warnings on --help, got:\n%s", stderr.String())
		}
	})

	t.Run("canonical HOLT_* vars emit zero warnings", func(t *testing.T) {
		clearAllEnvVars(t)
		t.Setenv("HOLT_URL", "http://127.0.0.1:8790")
		t.Setenv("HOLT_TOKEN", "canonical-mcp-token")
		t.Setenv("HOLT_TOKEN_FILE", "/tmp/canonical-mcp.tok")
		t.Setenv("HOLT_MCP_ALLOW_WRITE", "1")
		t.Setenv("HOLT_MCP_HARNESS", "canonical-harness")

		var stdout, stderr bytes.Buffer
		code := run([]string{"mcp"}, strings.NewReader(rpcInput), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}

		verifyJSONRPC(t, stdout.String())
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr with HOLT_* vars, got:\n%s", stderr.String())
		}
	})
}

func TestTelemetrySubcommandsAndCLIRecording(t *testing.T) {
	t.Run("status is disabled by default and creates no file", func(t *testing.T) {
		clearAllEnvVars(t)
		tFile := filepath.Join(t.TempDir(), "sub", "telemetry.json")

		var stdout, stderr bytes.Buffer
		code := run([]string{"telemetry", "status", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Telemetry: disabled") {
			t.Fatalf("unexpected status text: %q", stdout.String())
		}
		if _, err := os.Stat(tFile); !os.IsNotExist(err) {
			t.Fatalf("telemetry status must not create file, err=%v", err)
		}

		stdout.Reset()
		stderr.Reset()
		code = run([]string{"telemetry", "status", "--json", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("status --json exit=%d want 0; stderr=%s", code, stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("decode status JSON: %v; out=%q", err, stdout.String())
		}
		if payload["enabled"] != false || payload["do_not_track"] != false || payload["network_calls"] != false {
			t.Fatalf("unexpected status JSON: %+v", payload)
		}
	})

	t.Run("DO_NOT_TRACK overrides HOLT_TELEMETRY in status and CLI commands", func(t *testing.T) {
		clearAllEnvVars(t)
		tFile := filepath.Join(t.TempDir(), "dnt", "telemetry.json")
		t.Setenv("HOLT_TELEMETRY", "1")
		t.Setenv("DO_NOT_TRACK", "1")

		var stdout, stderr bytes.Buffer
		code := run([]string{"telemetry", "status", "--json", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit=%d want 0; stderr=%s", code, stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("decode status JSON: %v", err)
		}
		if payload["enabled"] != false || payload["do_not_track"] != true {
			t.Fatalf("expected enabled=false do_not_track=true, got %+v", payload)
		}

		// Running distill with --telemetry while DO_NOT_TRACK=1 must not create the file.
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"distill", "--db", ":memory:", "--ollama-url", "", "--dry-run", "--telemetry", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("distill exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if _, err := os.Stat(tFile); !os.IsNotExist(err) {
			t.Fatalf("DO_NOT_TRACK must prevent telemetry file creation, err=%v", err)
		}
	})

	t.Run("opt-in distill and mcp record counters and show/reset work", func(t *testing.T) {
		clearAllEnvVars(t)
		tFile := filepath.Join(t.TempDir(), "optin", "telemetry.json")

		// Distill with --telemetry records cmd.distill.
		var stdout, stderr bytes.Buffer
		code := run([]string{"distill", "--db", ":memory:", "--ollama-url", "", "--dry-run", "--telemetry", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("distill exit=%d want 0; stderr=%s", code, stderr.String())
		}

		// MCP with --telemetry records cmd.mcp and mcp.tool_call.
		in := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":""}}}`,
		}, "\n") + "\n"
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"mcp", "--telemetry", "--telemetry-file", tFile}, strings.NewReader(in), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("mcp exit=%d want 0; stderr=%s", code, stderr.String())
		}

		// holt telemetry show --json reports recorded counters.
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"telemetry", "show", "--json", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("telemetry show exit=%d want 0; stderr=%s", code, stderr.String())
		}
		var snap telemetry.Snapshot
		if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("decode show JSON: %v; out=%q", err, stdout.String())
		}
		if snap.Counters[telemetry.EventCmdDistill] != 1 ||
			snap.Counters[telemetry.EventCmdMCP] != 1 ||
			snap.Counters[telemetry.EventMCPToolCall] != 1 {
			t.Fatalf("unexpected telemetry counters: %+v", snap.Counters)
		}

		// holt telemetry reset deletes the file.
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"telemetry", "reset", "--telemetry-file", tFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("telemetry reset exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if _, err := os.Stat(tFile); !os.IsNotExist(err) {
			t.Fatalf("expected telemetry file removed after reset, err=%v", err)
		}
	})

	t.Run("unknown telemetry action exits 2", func(t *testing.T) {
		clearAllEnvVars(t)
		var stdout, stderr bytes.Buffer
		code := run([]string{"telemetry", "bogus"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit=%d want 2", code)
		}
	})
}

func TestFeedbackSubcommandCLI(t *testing.T) {
	t.Run("generates pre-filled GitHub URL, JSON schema, and zero PII", func(t *testing.T) {
		clearAllEnvVars(t)
		tmpDir := t.TempDir()
		secretDB := filepath.Join(tmpDir, "private-user-dir", "my-memories.db")
		if err := os.MkdirAll(filepath.Dir(secretDB), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(secretDB, []byte("secret-memory-entry-xyz"), 0o600); err != nil {
			t.Fatalf("write fake db: %v", err)
		}
		t.Setenv("HOLT_EMBED_URL", "http://secret-embed-host.local:11434/api/embed")
		t.Setenv("HOLT_TOKEN", "super-secret-bearer-token-999")

		var stdout, stderr bytes.Buffer
		code := run([]string{
			"feedback",
			"--kind", "bug",
			"--title", "Search returns stale entry",
			"--body", "Reproduced after restarting server.",
			"--db", secretDB,
			"--json",
		}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("feedback --json exit=%d want 0; stderr=%s", code, stderr.String())
		}

		var rep feedback.Report
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("decode feedback JSON: %v; out=%q", err, stdout.String())
		}
		if rep.Repo != "0ttr-hq/holt" || rep.Kind != "bug" || rep.Title != "Search returns stale entry" {
			t.Fatalf("unexpected report header: %+v", rep)
		}
		if !rep.Diagnostics.DBExists || rep.Diagnostics.DBSizeBytes != int64(len("secret-memory-entry-xyz")) {
			t.Fatalf("unexpected db diagnostics: %+v", rep.Diagnostics)
		}
		if !rep.Diagnostics.EmbeddingsConfigured || rep.Diagnostics.TelemetryEnabled {
			t.Fatalf("unexpected env diagnostics: %+v", rep.Diagnostics)
		}
		if rep.Diagnostics.TelemetryCounters != nil {
			t.Fatalf("expected telemetry_counters omitted by default, got %+v", rep.Diagnostics.TelemetryCounters)
		}
		parsed, err := url.Parse(rep.IssueURL)
		if err != nil {
			t.Fatalf("parse issue_url: %v", err)
		}
		if !strings.HasPrefix(rep.IssueURL, "https://github.com/0ttr-hq/holt/issues/new?") {
			t.Fatalf("unexpected issue_url: %q", rep.IssueURL)
		}
		if parsed.Query().Get("labels") != "bug" || parsed.Query().Get("title") != "Search returns stale entry" {
			t.Fatalf("unexpected query params: %v", parsed.Query())
		}

		rawOut := stdout.String()
		for _, forbidden := range []string{
			secretDB,
			"private-user-dir",
			"secret-memory-entry-xyz",
			"secret-embed-host.local",
			"super-secret-bearer-token-999",
		} {
			if strings.Contains(rawOut, forbidden) {
				t.Fatalf("feedback output leaked %q:\n%s", forbidden, rawOut)
			}
		}
	})

	t.Run("writes local report with --out and supports --include-telemetry", func(t *testing.T) {
		clearAllEnvVars(t)
		tmpDir := t.TempDir()
		tFile := filepath.Join(tmpDir, "telemetry.json")
		outFile := filepath.Join(tmpDir, "holt-report.md")

		rec := telemetry.New(telemetry.Config{
			Enabled:     true,
			FilePath:    tFile,
			HoltVersion: Version,
		})
		if err := rec.Record(telemetry.EventCmdServe); err != nil {
			t.Fatalf("seed telemetry: %v", err)
		}

		var stdout, stderr bytes.Buffer
		code := run([]string{
			"feedback",
			"--kind", "feature",
			"--title", "Add export command",
			"--db", ":memory:",
			"--include-telemetry",
			"--telemetry-file", tFile,
			"--out", outFile,
		}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("feedback --out exit=%d want 0; stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "https://github.com/0ttr-hq/holt/issues/new?") {
			t.Fatalf("text output missing GitHub issue URL:\n%s", stdout.String())
		}
		if !strings.Contains(stdout.String(), outFile) {
			t.Fatalf("text output missing saved file path:\n%s", stdout.String())
		}
		info, err := os.Stat(outFile)
		if err != nil {
			t.Fatalf("stat outFile: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("outFile mode=%o want 0600", perm)
		}
		rawReport, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read outFile: %v", err)
		}
		if !strings.Contains(string(rawReport), "cmd.serve: 1") {
			t.Fatalf("saved report missing included telemetry counter:\n%s", string(rawReport))
		}
	})

	t.Run("rejects invalid kind and format with exit code 2", func(t *testing.T) {
		clearAllEnvVars(t)
		for _, args := range [][]string{
			{"feedback", "--kind", "rant"},
			{"feedback", "--format", "xml"},
		} {
			var stdout, stderr bytes.Buffer
			code := run(args, strings.NewReader(""), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("run(%v) exit=%d want 2; stderr=%s", args, code, stderr.String())
			}
		}
	})
}

func TestServeWriteRateLimitFlagsAndEnv(t *testing.T) {
	t.Run("rejects invalid rate limit flags with exit code 2", func(t *testing.T) {
		cases := [][]string{
			{"serve", "--write-hourly-limit", "-1"},
			{"serve", "--write-burst-limit", "-5"},
			{"serve", "--write-burst-window", "0s"},
			{"serve", "--write-burst-window", "-10s"},
			{"serve", "--write-profile-hourly-limits", "alpha"},
			{"serve", "--write-profile-hourly-limits", "=10"},
			{"serve", "--write-profile-hourly-limits", "alpha=-1"},
			{"serve", "--write-profile-hourly-limits", "alpha=abc"},
			{"serve", "--write-profile-hourly-limits", "alpha=10,"},
			{"serve", "--write-profile-hourly-limits", "alpha=10,,beta=20"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := run(args, strings.NewReader(""), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("run(%v) exit=%d want 2; stderr=%s", args, code, stderr.String())
			}
			if stderr.Len() == 0 {
				t.Fatalf("run(%v) expected error message on stderr", args)
			}
		}
	})

	t.Run("rejects invalid rate limit env vars with exit code 2", func(t *testing.T) {
		envCases := []struct {
			key string
			val string
		}{
			{"HOLT_WRITE_HOURLY_LIMIT", "-2"},
			{"HOLT_WRITE_BURST_LIMIT", "-3"},
			{"HOLT_WRITE_BURST_WINDOW", "0s"},
			{"HOLT_WRITE_PROFILE_HOURLY_LIMITS", "broken"},
		}
		for _, tc := range envCases {
			t.Run(tc.key, func(t *testing.T) {
				t.Setenv(tc.key, tc.val)
				var stdout, stderr bytes.Buffer
				code := run([]string{"serve", "--db", ""}, strings.NewReader(""), &stdout, &stderr)
				if code != 2 {
					t.Fatalf("%s=%s exit=%d want 2; stderr=%s", tc.key, tc.val, code, stderr.String())
				}
			})
		}
	})

	t.Run("accepts valid rate limit flags and env vars", func(t *testing.T) {
		t.Setenv("HOLT_WRITE_HOURLY_LIMIT", "120")
		t.Setenv("HOLT_WRITE_PROFILE_HOURLY_LIMITS", "Planner=100, curator=60, vip=0")
		t.Setenv("HOLT_WRITE_BURST_LIMIT", "15")
		t.Setenv("HOLT_WRITE_BURST_WINDOW", "30s")

		var stdout, stderr bytes.Buffer
		// --db "" triggers exit 1 at store.Open after all flags pass validation.
		code := run([]string{"serve", "--db", ""}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit 1 after valid flags/env, got %d; stderr=%s", code, stderr.String())
		}
	})

	t.Run("parseProfileHourlyLimits normalizes and handles edge cases", func(t *testing.T) {
		empty, err := parseProfileHourlyLimits("   ")
		if err != nil || empty != nil {
			t.Fatalf("expected nil,nil for blank input, got %v %v", empty, err)
		}
		parsed, err := parseProfileHourlyLimits(" Planner = 100 , CURATOR=60, vip=0 ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if parsed["planner"] != 100 || parsed["curator"] != 60 || parsed["vip"] != 0 || len(parsed) != 3 {
			t.Fatalf("unexpected parsed map: %+v", parsed)
		}
	})
}

func TestMCPProfileFlagAndEnv(t *testing.T) {
	var gotProfileHeader string
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProfileHeader = r.Header.Get("X-Holt-Profile")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query":   "",
			"mode":    "recent",
			"count":   0,
			"results": []any{},
		})
	}))
	defer mockAPI.Close()

	callList := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_list","arguments":{}}}` + "\n"

	// HOLT_PROFILE env sets default X-Holt-Profile when -profile flag is omitted.
	t.Setenv("HOLT_PROFILE", "curator")
	t.Setenv("HOLT_MCP_PROFILE", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{"mcp", "-url", mockAPI.URL, "-token", "tok"}, strings.NewReader(callList), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt mcp with HOLT_PROFILE exit=%d want 0; stderr=%s", code, stderr.String())
	}
	if gotProfileHeader != "curator" {
		t.Fatalf("X-Holt-Profile=%q, want %q", gotProfileHeader, "curator")
	}

	// -profile CLI flag overrides HOLT_PROFILE env var.
	stdout.Reset()
	stderr.Reset()
	gotProfileHeader = ""
	code = run([]string{"mcp", "-url", mockAPI.URL, "-token", "tok", "-profile", "profile:operator"}, strings.NewReader(callList), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("holt mcp -profile exit=%d want 0; stderr=%s", code, stderr.String())
	}
	if gotProfileHeader != "profile:operator" {
		t.Fatalf("X-Holt-Profile=%q, want %q", gotProfileHeader, "profile:operator")
	}
}
