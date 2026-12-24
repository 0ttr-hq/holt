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
	"github.com/0ttr-hq/holt/internal/tenant"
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

func TestTenantSubcommandsCLI(t *testing.T) {
	tenantsDir := t.TempDir()

	// Create tenant via CLI (--json).
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"tenant", "create",
		"--tenants-dir", tenantsDir,
		"--id", "cli-acme",
		"--name", "CLI Acme",
		"--plan", "pro",
		"--max-memories", "250",
		"--rpm", "120",
		"--burst", "30",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("tenant create exit=%d want 0; stderr=%s", code, stderr.String())
	}

	var createResp struct {
		Tenant tenant.Tenant           `json:"tenant"`
		APIKey tenant.APIKeyWithSecret `json:"api_key"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &createResp); err != nil {
		t.Fatalf("decode tenant create JSON: %v; out=%s", err, stdout.String())
	}
	if createResp.Tenant.ID != "cli-acme" || createResp.Tenant.Plan != "pro" || !strings.HasPrefix(createResp.APIKey.Key, tenant.APIKeyPrefix) {
		t.Fatalf("unexpected create output: %+v", createResp)
	}

	// List tenants (text).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"tenant", "list", "--tenants-dir", tenantsDir}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "cli-acme") {
		t.Fatalf("tenant list failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}

	// Create second API key.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"tenant", "key-create",
		"--tenants-dir", tenantsDir,
		"--tenant", "cli-acme",
		"--name", "automation",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("tenant key-create exit=%d; stderr=%s", code, stderr.String())
	}
	var keyResp tenant.APIKeyWithSecret
	if err := json.Unmarshal(stdout.Bytes(), &keyResp); err != nil {
		t.Fatalf("decode key-create JSON: %v", err)
	}
	if keyResp.Name != "automation" || !strings.HasPrefix(keyResp.Key, tenant.APIKeyPrefix) {
		t.Fatalf("unexpected key-create resp: %+v", keyResp)
	}

	// Revoke API key.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"tenant", "key-revoke",
		"--tenants-dir", tenantsDir,
		"--tenant", "cli-acme",
		"--key-id", keyResp.ID,
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"revoked": true`) {
		t.Fatalf("tenant key-revoke failed: code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
}

func TestDistillMultiTenantCLI(t *testing.T) {
	tenantsDir := t.TempDir()
	mgr, err := tenant.Open(tenant.Config{TenantsDir: tenantsDir})
	if err != nil {
		t.Fatalf("tenant.Open: %v", err)
	}
	ctx := context.Background()
	for _, id := range []string{"t-one", "t-two"} {
		if _, err := mgr.CreateTenant(tenant.CreateTenantInput{ID: id, Name: id}); err != nil {
			t.Fatalf("CreateTenant %s: %v", id, err)
		}
		st, err := mgr.GetStore(id)
		if err != nil {
			t.Fatalf("GetStore %s: %v", id, err)
		}
		if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID:      "m-" + id,
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Note " + id,
			Content: "Operational detail for " + id,
		}); err != nil {
			t.Fatalf("UpsertMemory %s: %v", id, err)
		}
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}

	// Single tenant distill.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"distill",
		"--tenants-dir", tenantsDir,
		"--tenant", "t-one",
		"--ollama-url", "",
		"--dry-run",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("distill --tenant exit=%d; stderr=%s", code, stderr.String())
	}
	var oneSum distill.Summary
	if err := json.Unmarshal(stdout.Bytes(), &oneSum); err != nil {
		t.Fatalf("decode single tenant distill JSON: %v; out=%s", err, stdout.String())
	}
	if oneSum.Scanned != 1 || !oneSum.DryRun {
		t.Fatalf("unexpected single tenant distill summary: %+v", oneSum)
	}

	// All tenants distill.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"distill",
		"--tenants-dir", tenantsDir,
		"--all-tenants",
		"--ollama-url", "",
		"--dry-run",
		"--json",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("distill --all-tenants exit=%d; stderr=%s", code, stderr.String())
	}
	var allResp struct {
		Tenants []tenantDistillResult `json:"tenants"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &allResp); err != nil {
		t.Fatalf("decode all-tenants distill JSON: %v; out=%s", err, stdout.String())
	}
	if len(allResp.Tenants) != 2 {
		t.Fatalf("expected 2 tenant distill summaries, got %d: %+v", len(allResp.Tenants), allResp.Tenants)
	}

	// Mutual exclusion check (--tenant + --all-tenants -> exit 2).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"distill",
		"--tenants-dir", tenantsDir,
		"--tenant", "t-one",
		"--all-tenants",
		"--ollama-url", "",
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2 for mutually exclusive flags, got %d", code)
	}
}
