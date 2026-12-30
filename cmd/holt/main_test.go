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
