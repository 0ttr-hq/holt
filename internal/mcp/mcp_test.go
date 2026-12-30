package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
)

const testToken = "test-mcp-token-98765"

type mockEmbedder struct {
	fn func(ctx context.Context, text string) ([]float64, error)
}

func (m mockEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	return m.fn(ctx, text)
}

type mcpTestEnv struct {
	t      *testing.T
	store  *store.Store
	apiSrv *httptest.Server
}

func newMCPTestEnv(t *testing.T) *mcpTestEnv {
	t.Helper()
	return newMCPTestEnvWithEmbedder(t, nil)
}

func newMCPTestEnvWithEmbedder(t *testing.T, emb embed.Embedder) *mcpTestEnv {
	t.Helper()

	st, err := store.Open(":memory:", emb)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	apiSrv := httptest.NewServer(api.NewServer(st, testToken, nil))
	t.Cleanup(func() {
		apiSrv.Close()
		_ = st.Close()
	})
	return &mcpTestEnv{
		t:      t,
		store:  st,
		apiSrv: apiSrv,
	}
}

func (e *mcpTestEnv) newServer(opts ...func(*Config)) *Server {
	cfg := Config{
		BaseURL: e.apiSrv.URL,
		Token:   testToken,
		Harness: "test-harness",
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	return NewServer(cfg)
}

func (e *mcpTestEnv) seed(in store.UpsertInput) store.UpsertResult {
	e.t.Helper()
	res, _, err := e.store.UpsertMemory(context.Background(), in)
	if err != nil {
		e.t.Fatalf("seed UpsertMemory: %v", err)
	}
	return res
}

func (e *mcpTestEnv) rpc(srv *Server, method string, params any, id any) *Response {
	e.t.Helper()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if id != nil {
		msg["id"] = id
	}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		e.t.Fatalf("marshal rpc: %v", err)
	}
	return srv.HandleLine(context.Background(), raw)
}

func (e *mcpTestEnv) callTool(srv *Server, name string, args map[string]any) map[string]any {
	e.t.Helper()
	resp := e.rpc(srv, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}, 1)
	if resp == nil {
		e.t.Fatalf("expected response for tool %s, got nil", name)
	}
	if resp.Error != nil {
		e.t.Fatalf("unexpected protocol error for tool %s: %+v", name, resp.Error)
	}
	return resp.Result.(map[string]any)
}

func resultText(t *testing.T, result map[string]any) string {
	t.Helper()
	switch content := result["content"].(type) {
	case []map[string]any:
		if len(content) != 1 || content[0]["type"] != "text" {
			t.Fatalf("unexpected content shape: %+v", result)
		}
		return content[0]["text"].(string)
	case []any:
		if len(content) != 1 {
			t.Fatalf("unexpected content shape: %+v", result)
		}
		item, ok := content[0].(map[string]any)
		if !ok || item["type"] != "text" {
			t.Fatalf("unexpected content shape: %+v", result)
		}
		return item["text"].(string)
	default:
		t.Fatalf("unexpected content type %T: %+v", result["content"], result)
		return ""
	}
}

func isToolError(result map[string]any) bool {
	v, ok := result["isError"].(bool)
	return ok && v
}

func TestConfigFromEnvPrecedence(t *testing.T) {
	keys := []string{
		"MEMORY_SERVICE_URL", "HOLT_URL",
		"MEMORY_SERVICE_TOKEN", "HOLT_TOKEN",
		"MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE",
		"MEMORY_MCP_ALLOW_WRITE", "HOLT_MCP_ALLOW_WRITE",
		"MEMORY_MCP_HARNESS", "HOLT_MCP_HARNESS", "HOLT_CALLER",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}

	// Defaults when empty, with zero deprecation warnings.
	var warnBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := ConfigFromEnvWithLogger(logger)
	if cfg.BaseURL != DefaultURL || cfg.Token != "" || cfg.TokenFile != "" || cfg.AllowWrite || cfg.Harness != DefaultHarness {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("expected 0 warnings when env vars blank, got: %q", warnBuf.String())
	}

	// Legacy MEMORY_SERVICE_* / MEMORY_MCP_* fallbacks work and emit structured warnings without values.
	const legacySecret = "legacy-mcp-secret-9911"
	t.Setenv("MEMORY_SERVICE_URL", "http://127.0.0.1:9002")
	t.Setenv("MEMORY_SERVICE_TOKEN", legacySecret)
	t.Setenv("MEMORY_SERVICE_TOKEN_FILE", "/tmp/legacy-mcp.tok")
	t.Setenv("MEMORY_MCP_ALLOW_WRITE", "1")
	t.Setenv("MEMORY_MCP_HARNESS", "legacy-caller")

	cfg = ConfigFromEnvWithLogger(logger)
	if cfg.BaseURL != "http://127.0.0.1:9002" || cfg.Token != legacySecret || cfg.TokenFile != "/tmp/legacy-mcp.tok" || !cfg.AllowWrite || cfg.Harness != "legacy-caller" {
		t.Fatalf("unexpected legacy fallback config: %+v", cfg)
	}
	warnOut := warnBuf.String()
	warnLines := strings.Split(strings.TrimSpace(warnOut), "\n")
	if len(warnLines) != 5 {
		t.Fatalf("expected 5 deprecation warnings, got %d:\n%s", len(warnLines), warnOut)
	}
	for _, pair := range [][2]string{
		{"MEMORY_SERVICE_URL", "HOLT_URL"},
		{"MEMORY_SERVICE_TOKEN", "HOLT_TOKEN"},
		{"MEMORY_SERVICE_TOKEN_FILE", "HOLT_TOKEN_FILE"},
		{"MEMORY_MCP_ALLOW_WRITE", "HOLT_MCP_ALLOW_WRITE"},
		{"MEMORY_MCP_HARNESS", "HOLT_MCP_HARNESS"},
	} {
		wantLegacy := "legacy_var=" + pair[0]
		wantReplacement := "replacement_var=" + pair[1]
		matched := 0
		for _, line := range warnLines {
			var hasLegacy, hasReplacement bool
			for _, field := range strings.Fields(line) {
				if field == wantLegacy {
					hasLegacy = true
				}
				if field == wantReplacement {
					hasReplacement = true
				}
			}
			if hasLegacy && hasReplacement {
				matched++
			}
		}
		if matched != 1 {
			t.Fatalf("expected 1 deprecation warning for %s -> %s, got %d in:\n%s", pair[0], pair[1], matched, warnOut)
		}
	}
	if strings.Contains(warnOut, legacySecret) || strings.Contains(warnOut, "/tmp/legacy-mcp.tok") || strings.Contains(warnOut, "legacy-caller") {
		t.Fatalf("deprecation warnings leaked env values: %q", warnOut)
	}

	// HOLT_CALLER overrides MEMORY_MCP_HARNESS without emitting a warning for harness.
	warnBuf.Reset()
	t.Setenv("HOLT_CALLER", "caller-agent")
	cfg = ConfigFromEnvWithLogger(logger)
	if cfg.Harness != "caller-agent" {
		t.Fatalf("expected HOLT_CALLER to override MEMORY_MCP_HARNESS, got %q", cfg.Harness)
	}
	if strings.Contains(warnBuf.String(), "MEMORY_MCP_HARNESS") {
		t.Fatalf("expected no MEMORY_MCP_HARNESS warning when HOLT_CALLER set, got: %q", warnBuf.String())
	}

	// Canonical HOLT_* override legacy vars and HOLT_CALLER, emitting zero warnings.
	warnBuf.Reset()
	t.Setenv("HOLT_URL", "http://127.0.0.1:9001")
	t.Setenv("HOLT_TOKEN", "canonical-tok")
	t.Setenv("HOLT_TOKEN_FILE", "/tmp/canonical.tok")
	t.Setenv("HOLT_MCP_ALLOW_WRITE", "0")
	t.Setenv("HOLT_MCP_HARNESS", "canonical-harness")

	cfg = ConfigFromEnvWithLogger(logger)
	if cfg.BaseURL != "http://127.0.0.1:9001" || cfg.Token != "canonical-tok" || cfg.TokenFile != "/tmp/canonical.tok" || cfg.AllowWrite || cfg.Harness != "canonical-harness" {
		t.Fatalf("unexpected canonical config: %+v", cfg)
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("expected 0 warnings when canonical HOLT_* vars are set, got: %q", warnBuf.String())
	}

	// HOLT_MCP_ALLOW_WRITE accepts "1" and case-insensitive "true" via ConfigFromEnv too.
	t.Setenv("HOLT_MCP_ALLOW_WRITE", "TRUE")
	if !ConfigFromEnv().AllowWrite {
		t.Fatalf("expected HOLT_MCP_ALLOW_WRITE=TRUE to enable write")
	}
	t.Setenv("HOLT_MCP_ALLOW_WRITE", "1")
	if !ConfigFromEnv().AllowWrite {
		t.Fatalf("expected HOLT_MCP_ALLOW_WRITE=1 to enable write")
	}
}

func TestProtocolMethodsAndErrors(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()

	// initialize
	initResp := env.rpc(srv, "initialize", map[string]any{}, 1)
	if initResp == nil || initResp.Error != nil {
		t.Fatalf("initialize failed: %+v", initResp)
	}
	initResult := initResp.Result.(map[string]any)
	if initResult["protocolVersion"] != ProtocolVersion {
		t.Fatalf("protocolVersion=%v want %s", initResult["protocolVersion"], ProtocolVersion)
	}
	serverInfo := initResult["serverInfo"].(map[string]any)
	if serverInfo["name"] != "holt" || serverInfo["version"] != "1.0.0" {
		t.Fatalf("unexpected serverInfo: %+v", serverInfo)
	}
	caps := initResult["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("missing tools capability: %+v", caps)
	}

	// ping
	pingResp := env.rpc(srv, "ping", nil, 2)
	if pingResp == nil || pingResp.Error != nil {
		t.Fatalf("ping failed: %+v", pingResp)
	}

	// tools/list exposes all 6 tools.
	listResp := env.rpc(srv, "tools/list", nil, 3)
	if listResp == nil || listResp.Error != nil {
		t.Fatalf("tools/list failed: %+v", listResp)
	}
	tools := listResp.Result.(map[string]any)["tools"].([]Tool)
	wantNames := map[string]bool{
		"memory_search":   false,
		"memory_list":     false,
		"memory_index":    false,
		"memory_fetch":    false,
		"memory_add":      false,
		"memory_downrank": false,
	}
	for _, tool := range tools {
		if _, ok := wantNames[tool.Name]; !ok {
			t.Fatalf("unexpected tool exposed: %s", tool.Name)
		}
		wantNames[tool.Name] = true
		if tool.InputSchema["type"] != "object" {
			t.Fatalf("tool %s schema must be object: %+v", tool.Name, tool.InputSchema)
		}
	}
	for name, seen := range wantNames {
		if !seen {
			t.Fatalf("missing expected tool: %s", name)
		}
	}

	// Notification without id is silently ignored.
	if notifResp := env.rpc(srv, "notifications/initialized", map[string]any{}, nil); notifResp != nil {
		t.Fatalf("expected nil response for notification, got %+v", notifResp)
	}

	// Invalid JSON -> -32700 with id: null.
	parseResp := srv.HandleLine(context.Background(), []byte("{not-json\n"))
	if parseResp == nil || parseResp.Error == nil || parseResp.Error.Code != -32700 {
		t.Fatalf("expected -32700 parse error, got %+v", parseResp)
	}
	if string(parseResp.ID) != "null" {
		t.Fatalf("expected id=null on parse error, got %s", string(parseResp.ID))
	}

	// Non-object JSON -> -32600.
	arrResp := srv.HandleLine(context.Background(), []byte("[1,2,3]\n"))
	if arrResp == nil || arrResp.Error == nil || arrResp.Error.Code != -32600 {
		t.Fatalf("expected -32600 invalid request, got %+v", arrResp)
	}

	// Unknown method -> -32601.
	unknownMethod := env.rpc(srv, "does/not/exist", nil, 4)
	if unknownMethod == nil || unknownMethod.Error == nil || unknownMethod.Error.Code != -32601 {
		t.Fatalf("expected -32601 method not found, got %+v", unknownMethod)
	}

	// Unknown tool -> -32602.
	unknownTool := env.rpc(srv, "tools/call", map[string]any{"name": "no_such_tool"}, 5)
	if unknownTool == nil || unknownTool.Error == nil || unknownTool.Error.Code != -32602 {
		t.Fatalf("expected -32602 unknown tool, got %+v", unknownTool)
	}

	// Non-object arguments -> -32602.
	badArgs := env.rpc(srv, "tools/call", map[string]any{"name": "memory_list", "arguments": "nope"}, 6)
	if badArgs == nil || badArgs.Error == nil || badArgs.Error.Code != -32602 {
		t.Fatalf("expected -32602 non-object arguments, got %+v", badArgs)
	}

	// Wrong-typed arguments -> -32602.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"memory_search", map[string]any{"query": "hi", "limit": "ten"}},
		{"memory_fetch", map[string]any{"ids": "not-an-array"}},
		{"memory_add", map[string]any{"bucket": "team", "title": "T", "content": "C", "tags": "bad"}},
		{"memory_index", map[string]any{"offset": "zero"}},
	} {
		resp := env.rpc(srv, "tools/call", map[string]any{"name": tc.name, "arguments": tc.args}, 7)
		if resp == nil || resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("expected -32602 for %s bad arg types, got %+v", tc.name, resp)
		}
	}

	// Missing params -> -32602.
	noParams := env.rpc(srv, "tools/call", nil, 8)
	if noParams == nil || noParams.Error == nil || noParams.Error.Code != -32602 {
		t.Fatalf("expected -32602 missing params, got %+v", noParams)
	}
}

func TestSearchListIndexFetchTools(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) {
		c.Harness = "claude-mcp"
	})

	longContent := strings.Repeat("Zebrafish gateway listens on port 9911. ", 15)
	env.seed(store.UpsertInput{
		ID: "mem-1", Bucket: "team", Scope: "infra",
		Title: "Zebrafish gateway", Content: longContent,
		Tags: []string{"gateway", "ports"}, SourceHarness: "seed",
	})
	env.seed(store.UpsertInput{
		ID: "mem-2", Bucket: "team", Scope: "infra",
		Title: "Backup schedule", Content: "Nightly snapshot backups run at 02:00 UTC.",
		Tags: []string{"backup", "ops"}, SourceHarness: "seed",
	})
	env.seed(store.UpsertInput{
		ID: "mem-3", Bucket: "personal", Scope: "notes",
		Title: "Personal shortcut", Content: "Use ctrl-p for quick open.",
		Tags: []string{"editor"}, SourceHarness: "seed",
	})

	// memory_search: finds stored fact and sends X-Holt-Caller.
	searchRes := env.callTool(srv, "memory_search", map[string]any{
		"query":  "zebrafish gateway",
		"bucket": "team",
		"scope":  "infra",
		"limit":  5,
	})
	if isToolError(searchRes) {
		t.Fatalf("memory_search failed: %s", resultText(t, searchRes))
	}
	var searchPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, searchRes)), &searchPayload); err != nil {
		t.Fatalf("decode search payload: %v", err)
	}
	if searchPayload["count"] != float64(1) {
		t.Fatalf("expected 1 search hit, got %+v", searchPayload)
	}

	// Verify X-Holt-Caller was recorded in analytics access_log.
	analytics, err := env.store.Analytics(context.Background(), store.AnalyticsParams{Limit: 10})
	if err != nil {
		t.Fatalf("Analytics: %v", err)
	}
	foundCaller := false
	for _, entry := range analytics.RecentAccesses {
		if entry.MemoryID == "mem-1" && entry.Action == "search" && entry.Caller == "claude-mcp" {
			foundCaller = true
			break
		}
	}
	if !foundCaller {
		t.Fatalf("expected X-Holt-Caller=claude-mcp in access_log, got %+v", analytics.RecentAccesses)
	}

	// memory_search: blank query -> isError.
	blankSearch := env.callTool(srv, "memory_search", map[string]any{"query": "   "})
	if !isToolError(blankSearch) {
		t.Fatalf("expected isError for blank query, got %+v", blankSearch)
	}

	// memory_search: out-of-range limit -> isError.
	badLimit := env.callTool(srv, "memory_search", map[string]any{"query": "zebrafish", "limit": 101})
	if !isToolError(badLimit) {
		t.Fatalf("expected isError for limit=101, got %+v", badLimit)
	}

	// memory_list: bucket and scope filter.
	listRes := env.callTool(srv, "memory_list", map[string]any{
		"bucket": "personal",
		"scope":  "notes",
		"limit":  10,
	})
	if isToolError(listRes) {
		t.Fatalf("memory_list failed: %s", resultText(t, listRes))
	}
	var listPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, listRes)), &listPayload); err != nil {
		t.Fatalf("decode list payload: %v", err)
	}
	if listPayload["count"] != float64(1) {
		t.Fatalf("expected 1 personal item, got %+v", listPayload)
	}
	firstList := listPayload["results"].([]any)[0].(map[string]any)
	if firstList["id"] != "mem-3" {
		t.Fatalf("expected mem-3, got %+v", firstList)
	}

	// memory_index (phase 1): lightweight summaries without content, filtered by tag + pagination.
	idxRes := env.callTool(srv, "memory_index", map[string]any{
		"bucket": "team",
		"tag":    "gateway",
		"limit":  10,
		"offset": 0,
	})
	if isToolError(idxRes) {
		t.Fatalf("memory_index failed: %s", resultText(t, idxRes))
	}
	var idxPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, idxRes)), &idxPayload); err != nil {
		t.Fatalf("decode index payload: %v", err)
	}
	if idxPayload["total"] != float64(1) || idxPayload["count"] != float64(1) {
		t.Fatalf("unexpected memory_index payload: %+v", idxPayload)
	}
	idxItem := idxPayload["items"].([]any)[0].(map[string]any)
	if _, hasContent := idxItem["content"]; hasContent {
		t.Fatalf("memory_index item must not include full content: %+v", idxItem)
	}
	idxSummary := idxItem["summary"].(string)
	if utf8.RuneCountInString(idxSummary) > store.IndexSummaryMaxRunes {
		t.Fatalf("expected summary <= %d runes, got %d: %q", store.IndexSummaryMaxRunes, utf8.RuneCountInString(idxSummary), idxSummary)
	}
	if strings.ContainsAny(idxSummary, "\n\r\t") {
		t.Fatalf("expected single-line summary, got %q", idxSummary)
	}
	idxParts := strings.Split(idxSummary, " | ")
	if len(idxParts) != 4 || idxParts[0] != "mem-1" || idxParts[2] != "domain:infra" || idxParts[3] != "Zebrafish gateway" {
		t.Fatalf("unexpected standardized index summary: %q", idxSummary)
	}
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(idxParts[1]) {
		t.Fatalf("unexpected date field in summary: %q", idxParts[1])
	}

	// memory_index with query and pagination offset.
	idxQuery := env.callTool(srv, "memory_index", map[string]any{
		"query":  "snapshot",
		"limit":  1,
		"offset": 0,
	})
	if isToolError(idxQuery) {
		t.Fatalf("memory_index with query failed: %s", resultText(t, idxQuery))
	}
	var idxQueryPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, idxQuery)), &idxQueryPayload); err != nil {
		t.Fatalf("decode index query payload: %v", err)
	}
	if idxQueryPayload["count"] != float64(1) || idxQueryPayload["items"].([]any)[0].(map[string]any)["id"] != "mem-2" {
		t.Fatalf("unexpected index query payload: %+v", idxQueryPayload)
	}

	// memory_index invalid offset / limit -> isError.
	if !isToolError(env.callTool(srv, "memory_index", map[string]any{"offset": -1})) {
		t.Fatalf("expected isError for negative offset")
	}
	if !isToolError(env.callTool(srv, "memory_index", map[string]any{"limit": 201})) {
		t.Fatalf("expected isError for limit=201")
	}

	// memory_fetch (phase 2): returns full records and missing IDs.
	fetchRes := env.callTool(srv, "memory_fetch", map[string]any{
		"ids": []string{"mem-1", "missing-99"},
	})
	if isToolError(fetchRes) {
		t.Fatalf("memory_fetch failed: %s", resultText(t, fetchRes))
	}
	var fetchPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, fetchRes)), &fetchPayload); err != nil {
		t.Fatalf("decode fetch payload: %v", err)
	}
	if fetchPayload["count"] != float64(1) {
		t.Fatalf("unexpected fetch payload: %+v", fetchPayload)
	}
	mem1 := fetchPayload["memories"].([]any)[0].(map[string]any)
	if mem1["content"] != strings.TrimSpace(longContent) {
		t.Fatalf("expected full content from memory_fetch")
	}
	missing := fetchPayload["missing"].([]any)
	if len(missing) != 1 || missing[0] != "missing-99" {
		t.Fatalf("unexpected missing list: %+v", missing)
	}

	// memory_fetch empty ids -> isError.
	if !isToolError(env.callTool(srv, "memory_fetch", map[string]any{"ids": []string{}})) {
		t.Fatalf("expected isError for empty ids")
	}
}

func TestMemoryAddWriteGatingAndUpsert(t *testing.T) {
	env := newMCPTestEnv(t)

	// Read-only by default.
	roSrv := env.newServer(func(c *Config) {
		c.AllowWrite = false
	})
	denied := env.callTool(roSrv, "memory_add", map[string]any{
		"bucket": "team", "title": "Denied", "content": "Should not persist",
	})
	if !isToolError(denied) || !strings.Contains(resultText(t, denied), "read-only") {
		t.Fatalf("expected read-only denial, got %+v", denied)
	}
	count, err := env.store.Count(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("expected 0 memories after denied write, got count=%d err=%v", count, err)
	}

	// Enabled write creates memory with default scope=global and source_harness=Harness.
	rwSrv := env.newServer(func(c *Config) {
		c.AllowWrite = true
		c.Harness = "cursor-mcp"
	})
	added := env.callTool(rwSrv, "memory_add", map[string]any{
		"id":             "custom-1",
		"bucket":         "team",
		"title":          "Runbook",
		"content":        "Restart carefully.",
		"tags":           []string{"ops"},
		"source_ref":     "docs/runbook.md",
		"author_profile": "alice",
	})
	if isToolError(added) {
		t.Fatalf("memory_add failed: %s", resultText(t, added))
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(resultText(t, added)), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created["id"] != "custom-1" || created["scope"] != "global" || created["source_harness"] != "cursor-mcp" || created["occurrence_count"] != float64(1) {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Upsert same id increments occurrence_count.
	updatedRes := env.callTool(rwSrv, "memory_add", map[string]any{
		"id":             "custom-1",
		"bucket":         "team",
		"scope":          "ops",
		"title":          "Runbook v2",
		"content":        "Restart gracefully.",
		"tags":           []string{"ops", "v2"},
		"source_ref":     "docs/runbook.md",
		"author_profile": "alice",
	})
	if isToolError(updatedRes) {
		t.Fatalf("memory_add update failed: %s", resultText(t, updatedRes))
	}
	var updated map[string]any
	if err := json.Unmarshal([]byte(resultText(t, updatedRes)), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated["occurrence_count"] != float64(2) || updated["scope"] != "ops" {
		t.Fatalf("unexpected updated record: %+v", updated)
	}
}

func TestAuthTokenFileAndUnreachableErrors(t *testing.T) {
	env := newMCPTestEnv(t)

	// Wrong token -> 401 isError.
	wrongSrv := env.newServer(func(c *Config) {
		c.Token = "wrong-token"
	})
	res := env.callTool(wrongSrv, "memory_search", map[string]any{"query": "test"})
	if !isToolError(res) || !strings.Contains(resultText(t, res), "401") {
		t.Fatalf("expected 401 isError, got %+v", res)
	}

	// Missing token -> isError.
	noTokSrv := env.newServer(func(c *Config) {
		c.Token = ""
		c.TokenFile = ""
	})
	res = env.callTool(noTokSrv, "memory_list", map[string]any{})
	if !isToolError(res) {
		t.Fatalf("expected missing token isError, got %+v", res)
	}

	// Token file: valid token succeeds.
	tokPath := filepath.Join(t.TempDir(), "holt.tok")
	if err := os.WriteFile(tokPath, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	fileSrv := env.newServer(func(c *Config) {
		c.Token = ""
		c.TokenFile = tokPath
	})
	res = env.callTool(fileSrv, "memory_list", map[string]any{})
	if isToolError(res) {
		t.Fatalf("expected token file call to succeed, got %s", resultText(t, res))
	}

	// Token file: missing file -> isError.
	badFileSrv := env.newServer(func(c *Config) {
		c.Token = ""
		c.TokenFile = filepath.Join(t.TempDir(), "does-not-exist.tok")
	})
	res = env.callTool(badFileSrv, "memory_list", map[string]any{})
	if !isToolError(res) || !strings.Contains(resultText(t, res), "token file") {
		t.Fatalf("expected unreadable token file isError, got %+v", res)
	}

	// Unreachable server -> isError.
	closedSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := closedSrv.URL
	closedSrv.Close()

	deadMCP := NewServer(Config{
		BaseURL: deadURL,
		Token:   testToken,
		Harness: "test",
	})
	res = env.callTool(deadMCP, "memory_list", map[string]any{})
	if !isToolError(res) || !strings.Contains(resultText(t, res), "unreachable") {
		t.Fatalf("expected unreachable isError, got %+v", res)
	}
}

func TestServeLoopAndLargePayload(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	largeContent := strings.Repeat("a", 130*1024)
	addMsg, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "memory_add",
			"arguments": map[string]any{
				"bucket":         "team",
				"title":          "Large record",
				"content":        largeContent,
				"source_ref":     "docs/large.md",
				"author_profile": "tester",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal large add: %v", err)
	}

	// Omit trailing newline on final request to verify EOF handling.
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		"",
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`not valid json`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		string(addMsg),
	}, "\n")

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 responses, got %d: %s", len(lines), out.String())
	}

	var r0, r1, r2, r3, r4 map[string]any
	for i, dst := range []*map[string]any{&r0, &r1, &r2, &r3, &r4} {
		if err := json.Unmarshal([]byte(lines[i]), dst); err != nil {
			t.Fatalf("decode reply %d: %v", i, err)
		}
	}
	if r0["id"] != float64(1) {
		t.Fatalf("unexpected reply 0: %+v", r0)
	}
	if r1["error"].(map[string]any)["code"] != float64(-32700) {
		t.Fatalf("expected -32700 on reply 1, got %+v", r1)
	}
	if r2["id"] != float64(2) {
		t.Fatalf("unexpected reply 2: %+v", r2)
	}
	tools := r3["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(Tools()) {
		t.Fatalf("expected %d tools, got %d", len(Tools()), len(tools))
	}
	r4Res := r4["result"].(map[string]any)
	if isToolError(r4Res) {
		t.Fatalf("large memory_add failed: %+v", r4Res)
	}
	var addedPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r4Res)), &addedPayload); err != nil {
		t.Fatalf("decode large payload: %v", err)
	}
	if len(addedPayload["content"].(string)) != len(largeContent) {
		t.Fatalf("content length mismatch: got %d want %d", len(addedPayload["content"].(string)), len(largeContent))
	}

	// Ensure Serve handles empty reader cleanly.
	if err := srv.Serve(context.Background(), strings.NewReader(""), io.Discard); err != nil {
		t.Fatalf("Serve empty reader: %v", err)
	}
}

func TestMemoryAddWithTTL(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	// Verify ttl_seconds is exposed in memory_add schema.
	var foundTTLSchema bool
	for _, tool := range Tools() {
		if tool.Name == "memory_add" {
			props := tool.InputSchema["properties"].(map[string]any)
			if _, ok := props["ttl_seconds"]; ok {
				foundTTLSchema = true
			}
		}
	}
	if !foundTTLSchema {
		t.Fatalf("expected ttl_seconds property in memory_add schema")
	}

	const ttlSeconds = 3600
	before := time.Now().UTC().Truncate(time.Second)
	res := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "ops",
		"title":          "Short-lived alert",
		"content":        "Maintenance window active.",
		"ttl_seconds":    ttlSeconds,
		"source_ref":     "alerts/maint-1",
		"author_profile": "ops-bot",
	})
	after := time.Now().UTC().Add(time.Second)

	if isToolError(res) {
		t.Fatalf("memory_add with ttl_seconds failed: %s", resultText(t, res))
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
		t.Fatalf("decode memory_add response: %v", err)
	}
	rawExpiresAt, ok := payload["expires_at"].(string)
	if !ok || rawExpiresAt == "" {
		t.Fatalf("expected non-empty expires_at string, got %+v", payload["expires_at"])
	}
	parsed, err := time.Parse(time.RFC3339, rawExpiresAt)
	if err != nil {
		t.Fatalf("parse expires_at %q: %v", rawExpiresAt, err)
	}

	minExpected := before.Add(ttlSeconds * time.Second)
	maxExpected := after.Add(ttlSeconds * time.Second)
	if parsed.Before(minExpected) || parsed.After(maxExpected) {
		t.Fatalf("expires_at %s outside expected range [%s, %s]", parsed, minExpected, maxExpected)
	}
}

func TestMemorySearchRRFRRecencyAndMentions(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()

	// Verify schema exposes rrf_k and recency_half_life_days on memory_search.
	var hasRRFK, hasRecency bool
	for _, tool := range Tools() {
		if tool.Name == "memory_search" {
			props := tool.InputSchema["properties"].(map[string]any)
			_, hasRRFK = props["rrf_k"]
			_, hasRecency = props["recency_half_life_days"]
		}
	}
	if !hasRRFK || !hasRecency {
		t.Fatalf("expected rrf_k and recency_half_life_days in memory_search schema (hasRRFK=%v hasRecency=%v)", hasRRFK, hasRecency)
	}

	env.seed(store.UpsertInput{
		ID:      "mcp-ment-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Holt release",
		Content: "Ping @alice about 0ttr-hq/holt.",
		Tags:    []string{"release"},
	})

	res := env.callTool(srv, "memory_search", map[string]any{
		"query":                  "0ttr-hq/holt",
		"bucket":                 "team",
		"rrf_k":                  10,
		"recency_half_life_days": 30,
	})
	if isToolError(res) {
		t.Fatalf("memory_search with rrf_k/recency failed: %s", resultText(t, res))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
		t.Fatalf("decode search payload: %v", err)
	}
	if payload["count"] != float64(1) {
		t.Fatalf("expected 1 hit, got %+v", payload)
	}
	first := payload["results"].([]any)[0].(map[string]any)
	if _, ok := first["mentions"].([]any); !ok {
		t.Fatalf("expected mentions in memory_search result, got %+v", first)
	}

	// Out-of-range values return isError.
	if !isToolError(env.callTool(srv, "memory_search", map[string]any{"query": "holt", "rrf_k": 0})) {
		t.Fatalf("expected isError for rrf_k=0")
	}
	if !isToolError(env.callTool(srv, "memory_search", map[string]any{"query": "holt", "recency_half_life_days": -1})) {
		t.Fatalf("expected isError for recency_half_life_days=-1")
	}
}

func TestMemoryAddProvenanceValidationAndFetch(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	// Verify schema exposes provenance and dedup properties and required fields.
	var addTool *Tool
	for _, tool := range Tools() {
		if tool.Name == "memory_add" {
			tCopy := tool
			addTool = &tCopy
			break
		}
	}
	if addTool == nil {
		t.Fatalf("memory_add tool missing")
	}
	props := addTool.InputSchema["properties"].(map[string]any)
	for _, key := range []string{"source_ref", "author_profile", "verified_at", "dedup_threshold", "dedup_mode"} {
		if _, ok := props[key]; !ok {
			t.Fatalf("expected %q in memory_add schema properties", key)
		}
	}
	reqFields := addTool.InputSchema["required"].([]string)
	reqSet := make(map[string]bool, len(reqFields))
	for _, f := range reqFields {
		reqSet[f] = true
	}
	for _, want := range []string{"bucket", "title", "content", "source_ref", "author_profile"} {
		if !reqSet[want] {
			t.Fatalf("expected %q in memory_add required fields, got %v", want, reqFields)
		}
	}

	// Missing source_ref -> isError.
	missingRef := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"title":          "No ref",
		"content":        "Missing source_ref.",
		"author_profile": "alice",
	})
	if !isToolError(missingRef) || !strings.Contains(resultText(t, missingRef), "source_ref") {
		t.Fatalf("expected source_ref error, got %+v", missingRef)
	}

	// Missing author_profile -> isError.
	missingAuthor := env.callTool(srv, "memory_add", map[string]any{
		"bucket":     "team",
		"title":      "No author",
		"content":    "Missing author_profile.",
		"source_ref": "docs/spec.md",
	})
	if !isToolError(missingAuthor) || !strings.Contains(resultText(t, missingAuthor), "author_profile") {
		t.Fatalf("expected author_profile error, got %+v", missingAuthor)
	}

	// Invalid verified_at -> isError.
	badVerified := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"title":          "Bad verified",
		"content":        "Invalid timestamp.",
		"source_ref":     "docs/spec.md",
		"author_profile": "alice",
		"verified_at":    "not-a-timestamp",
	})
	if !isToolError(badVerified) || !strings.Contains(resultText(t, badVerified), "verified_at") {
		t.Fatalf("expected verified_at error, got %+v", badVerified)
	}

	// Explicit verified_at (with non-UTC offset) normalizes to UTC RFC3339 and returns on memory_fetch.
	explicitRes := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "docs",
		"title":          "Explicit provenance",
		"content":        "Stored with explicit verified_at.",
		"source_ref":     "docs/spec.md#v1",
		"author_profile": "alice",
		"verified_at":    "2026-02-20T15:00:00.500+02:00",
	})
	if isToolError(explicitRes) {
		t.Fatalf("explicit memory_add failed: %s", resultText(t, explicitRes))
	}
	var explicitPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, explicitRes)), &explicitPayload); err != nil {
		t.Fatalf("decode explicitPayload: %v", err)
	}
	explicitID := explicitPayload["id"].(string)

	// Omitted verified_at defaults to current UTC RFC3339.
	before := time.Now().UTC().Truncate(time.Second)
	defaultRes := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "docs",
		"title":          "Default verified_at",
		"content":        "Stored with auto-populated verified_at.",
		"source_ref":     "ticket/42",
		"author_profile": "bob",
	})
	after := time.Now().UTC().Add(time.Second)
	if isToolError(defaultRes) {
		t.Fatalf("default memory_add failed: %s", resultText(t, defaultRes))
	}
	var defaultPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, defaultRes)), &defaultPayload); err != nil {
		t.Fatalf("decode defaultPayload: %v", err)
	}
	defaultID := defaultPayload["id"].(string)

	// memory_fetch returns all three provenance fields for both records.
	fetchRes := env.callTool(srv, "memory_fetch", map[string]any{
		"ids": []string{explicitID, defaultID},
	})
	if isToolError(fetchRes) {
		t.Fatalf("memory_fetch failed: %s", resultText(t, fetchRes))
	}
	var fetchPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, fetchRes)), &fetchPayload); err != nil {
		t.Fatalf("decode fetchPayload: %v", err)
	}
	mems := fetchPayload["memories"].([]any)
	if len(mems) != 2 {
		t.Fatalf("expected 2 fetched memories, got %d", len(mems))
	}

	m0 := mems[0].(map[string]any)
	if m0["source_ref"] != "docs/spec.md#v1" || m0["author_profile"] != "alice" || m0["verified_at"] != "2026-02-20T13:00:00Z" {
		t.Fatalf("unexpected explicit provenance on memory_fetch: %+v", m0)
	}

	m1 := mems[1].(map[string]any)
	if m1["source_ref"] != "ticket/42" || m1["author_profile"] != "bob" {
		t.Fatalf("unexpected default provenance on memory_fetch: %+v", m1)
	}
	parsedVerified, err := time.Parse(time.RFC3339, m1["verified_at"].(string))
	if err != nil {
		t.Fatalf("parse default verified_at: %v", err)
	}
	if parsedVerified.Before(before) || parsedVerified.After(after) {
		t.Fatalf("default verified_at %s outside [%s, %s]", parsedVerified, before, after)
	}
}

func TestMemoryAddDedupMergeLinkAndThreshold(t *testing.T) {
	vectors := map[string][]float64{
		"Primary note":        {1.0, 0.0, 0.0},
		"Near duplicate":      {0.96, math.Sqrt(1 - 0.96*0.96), 0.0},
		"Link duplicate":      {0.98, math.Sqrt(1 - 0.98*0.98), 0.0},
		"Custom thresh match": {0.82, math.Sqrt(1 - 0.82*0.82), 0.0},
		"Distinct topic":      {0.0, 0.0, 1.0},
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for prefix, vec := range vectors {
			if strings.HasPrefix(text, prefix) {
				return vec, nil
			}
		}
		return []float64{0.0, 0.0, 1.0}, nil
	}}

	env := newMCPTestEnvWithEmbedder(t, emb)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	// 1. Seed primary memory.
	r1 := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "backend",
		"title":          "Primary note",
		"content":        "Server uses SQLite WAL mode.",
		"source_ref":     "docs/db.md",
		"author_profile": "alice",
	})
	if isToolError(r1) {
		t.Fatalf("seed primary failed: %s", resultText(t, r1))
	}
	var p1 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r1)), &p1); err != nil {
		t.Fatalf("decode p1: %v", err)
	}
	primaryID := p1["id"].(string)

	// 2. Near-duplicate merges into primary by default (cosine 0.96 > 0.92).
	r2 := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "backend",
		"title":          "Near duplicate",
		"content":        "Server uses SQLite WAL mode with busy_timeout.",
		"source_ref":     "docs/db.md",
		"author_profile": "bob",
	})
	if isToolError(r2) {
		t.Fatalf("near duplicate merge failed: %s", resultText(t, r2))
	}
	var p2 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r2)), &p2); err != nil {
		t.Fatalf("decode p2: %v", err)
	}
	if p2["id"] != primaryID || p2["deduplicated"] != true || p2["occurrence_count"] != float64(2) {
		t.Fatalf("expected merge into %q, got %+v", primaryID, p2)
	}

	// 3. Link mode creates a new memory with related_id pointing to primary.
	r3 := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "backend",
		"title":          "Link duplicate",
		"content":        "SQLite WAL concurrency configuration.",
		"source_ref":     "docs/ops.md",
		"author_profile": "carol",
		"dedup_mode":     "link",
	})
	if isToolError(r3) {
		t.Fatalf("link duplicate failed: %s", resultText(t, r3))
	}
	var p3 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r3)), &p3); err != nil {
		t.Fatalf("decode p3: %v", err)
	}
	if p3["id"] == primaryID || p3["deduplicated"] != true || p3["related_id"] != primaryID {
		t.Fatalf("expected new linked record referencing %q, got %+v", primaryID, p3)
	}

	// 4. Custom lower dedup_threshold (0.80) matches cosine=0.82.
	r4 := env.callTool(srv, "memory_add", map[string]any{
		"bucket":          "team",
		"scope":           "backend",
		"title":           "Custom thresh match",
		"content":         "Lower threshold catches moderately similar memory.",
		"source_ref":      "docs/tuning.md",
		"author_profile":  "dave",
		"dedup_threshold": 0.80,
		"dedup_mode":      "link",
	})
	if isToolError(r4) {
		t.Fatalf("custom threshold failed: %s", resultText(t, r4))
	}
	var p4 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r4)), &p4); err != nil {
		t.Fatalf("decode p4: %v", err)
	}
	if p4["deduplicated"] != true || p4["related_id"] == nil {
		t.Fatalf("expected custom dedup_threshold=0.80 to trigger link, got %+v", p4)
	}

	// 5. Distinct vector below threshold creates an independent memory.
	r5 := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"scope":          "backend",
		"title":          "Distinct topic",
		"content":        "Completely orthogonal topic.",
		"source_ref":     "docs/other.md",
		"author_profile": "eve",
	})
	if isToolError(r5) {
		t.Fatalf("distinct topic failed: %s", resultText(t, r5))
	}
	var p5 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, r5)), &p5); err != nil {
		t.Fatalf("decode p5: %v", err)
	}
	if p5["deduplicated"] == true || p5["related_id"] != nil {
		t.Fatalf("expected distinct record without dedup, got %+v", p5)
	}

	// 6. Invalid dedup_threshold and dedup_mode return tool errors.
	if !isToolError(env.callTool(srv, "memory_add", map[string]any{
		"bucket": "team", "title": "Bad th", "content": "C",
		"source_ref": "s", "author_profile": "a", "dedup_threshold": 1.2,
	})) {
		t.Fatalf("expected isError for dedup_threshold=1.2")
	}
	if !isToolError(env.callTool(srv, "memory_add", map[string]any{
		"bucket": "team", "title": "Bad th neg", "content": "C",
		"source_ref": "s", "author_profile": "a", "dedup_threshold": -0.5,
	})) {
		t.Fatalf("expected isError for dedup_threshold=-0.5")
	}
	if !isToolError(env.callTool(srv, "memory_add", map[string]any{
		"bucket": "team", "title": "Bad mode", "content": "C",
		"source_ref": "s", "author_profile": "a", "dedup_mode": "invalid",
	})) {
		t.Fatalf("expected isError for dedup_mode=invalid")
	}
}

func TestMCPBiTemporalTiersAndSupersede(t *testing.T) {
	env := newMCPTestEnv(t)
	env.store.SetDedupThreshold(0)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	// Verify schemas expose the new fields.
	toolByName := make(map[string]Tool)
	for _, tool := range Tools() {
		toolByName[tool.Name] = tool
	}
	for _, prop := range []string{"tier", "valid_at", "invalid_at", "supersedes_id"} {
		props := toolByName["memory_add"].InputSchema["properties"].(map[string]any)
		if _, ok := props[prop]; !ok {
			t.Fatalf("expected %q in memory_add schema", prop)
		}
	}
	for _, toolName := range []string{"memory_search", "memory_index"} {
		props := toolByName[toolName].InputSchema["properties"].(map[string]any)
		for _, prop := range []string{"tier", "as_of", "include_invalid", "include_archived"} {
			if _, ok := props[prop]; !ok {
				t.Fatalf("expected %q in %s schema", prop, toolName)
			}
		}
	}

	t1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	env.store.SetNowFunc(func() time.Time { return t1 })
	add1 := env.callTool(srv, "memory_add", map[string]any{
		"id":             "mcp-bt-1",
		"bucket":         "team",
		"scope":          "infra",
		"tier":           "operational",
		"title":          "DNS provider v1",
		"content":        "DNS is hosted on ProviderAlpha.",
		"valid_at":       t1.Format(time.RFC3339),
		"source_ref":     "docs/dns.md",
		"author_profile": "alice",
	})
	if isToolError(add1) {
		t.Fatalf("memory_add v1 failed: %s", resultText(t, add1))
	}
	var p1 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, add1)), &p1); err != nil {
		t.Fatalf("decode p1: %v", err)
	}
	if p1["tier"] != "operational" || p1["valid_at"] != t1.Format(time.RFC3339) {
		t.Fatalf("unexpected v1 payload: %+v", p1)
	}

	// Supersede v1 via memory_add supersedes_id.
	env.store.SetNowFunc(func() time.Time { return t2 })
	add2 := env.callTool(srv, "memory_add", map[string]any{
		"id":             "mcp-bt-2",
		"bucket":         "team",
		"scope":          "infra",
		"tier":           "world-fact",
		"title":          "DNS provider v2",
		"content":        "DNS migrated to ProviderBeta.",
		"supersedes_id":  "mcp-bt-1",
		"source_ref":     "docs/dns.md",
		"author_profile": "bob",
	})
	if isToolError(add2) {
		t.Fatalf("memory_add v2 failed: %s", resultText(t, add2))
	}
	var p2 map[string]any
	if err := json.Unmarshal([]byte(resultText(t, add2)), &p2); err != nil {
		t.Fatalf("decode p2: %v", err)
	}
	if p2["tier"] != "world-fact" || p2["related_id"] != "mcp-bt-1" {
		t.Fatalf("unexpected v2 payload: %+v", p2)
	}

	// Default memory_search returns only mcp-bt-2.
	searchDef := env.callTool(srv, "memory_search", map[string]any{
		"query":  "DNS",
		"bucket": "team",
	})
	if isToolError(searchDef) {
		t.Fatalf("memory_search default failed: %s", resultText(t, searchDef))
	}
	var sDef map[string]any
	if err := json.Unmarshal([]byte(resultText(t, searchDef)), &sDef); err != nil {
		t.Fatalf("decode sDef: %v", err)
	}
	if sDef["count"] != float64(1) || sDef["results"].([]any)[0].(map[string]any)["id"] != "mcp-bt-2" {
		t.Fatalf("expected only mcp-bt-2 in default search, got %+v", sDef)
	}

	// Point-in-time memory_search as_of before t2 returns mcp-bt-1.
	searchHist := env.callTool(srv, "memory_search", map[string]any{
		"query":  "DNS",
		"bucket": "team",
		"tier":   "operational",
		"as_of":  "2026-03-01T00:00:00Z",
	})
	if isToolError(searchHist) {
		t.Fatalf("memory_search as_of failed: %s", resultText(t, searchHist))
	}
	var sHist map[string]any
	if err := json.Unmarshal([]byte(resultText(t, searchHist)), &sHist); err != nil {
		t.Fatalf("decode sHist: %v", err)
	}
	if sHist["count"] != float64(1) || sHist["results"].([]any)[0].(map[string]any)["id"] != "mcp-bt-1" {
		t.Fatalf("expected mcp-bt-1 at as_of 2026-03-01, got %+v", sHist)
	}

	// memory_index with include_invalid=true returns both records.
	idxAll := env.callTool(srv, "memory_index", map[string]any{
		"query":           "DNS",
		"bucket":          "team",
		"include_invalid": true,
	})
	if isToolError(idxAll) {
		t.Fatalf("memory_index include_invalid failed: %s", resultText(t, idxAll))
	}
	var iAll map[string]any
	if err := json.Unmarshal([]byte(resultText(t, idxAll)), &iAll); err != nil {
		t.Fatalf("decode iAll: %v", err)
	}
	if iAll["count"] != float64(2) {
		t.Fatalf("expected 2 index items with include_invalid=true, got %+v", iAll)
	}

	// Invalid tier / timestamps on memory_add return tool errors.
	if !isToolError(env.callTool(srv, "memory_add", map[string]any{
		"bucket": "team", "title": "Bad tier", "content": "C",
		"tier": "invalid", "source_ref": "s", "author_profile": "a",
	})) {
		t.Fatalf("expected isError for invalid tier")
	}
	if !isToolError(env.callTool(srv, "memory_add", map[string]any{
		"bucket": "team", "title": "Bad valid_at", "content": "C",
		"valid_at": "not-a-ts", "source_ref": "s", "author_profile": "a",
	})) {
		t.Fatalf("expected isError for invalid valid_at")
	}
}

func TestMemoryAddProtectionAndForce(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
	})

	// Verify memory_add schema exposes pinned, locked_until, correction_lock, and force.
	for _, tool := range Tools() {
		if tool.Name != "memory_add" {
			continue
		}
		props := tool.InputSchema["properties"].(map[string]any)
		for _, prop := range []string{"pinned", "locked_until", "correction_lock", "force"} {
			if _, ok := props[prop]; !ok {
				t.Fatalf("expected %q property in memory_add schema", prop)
			}
		}
	}

	day0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	env.store.SetNowFunc(func() time.Time { return day0 })

	// Create pinned + correction-locked memory via MCP.
	createRes := env.callTool(srv, "memory_add", map[string]any{
		"id":              "mcp-prot-1",
		"bucket":          "team",
		"scope":           "ops",
		"title":           "Pinned MCP record",
		"content":         "Critical operational rule.",
		"source_ref":      "docs/ops.md",
		"author_profile":  "alice",
		"pinned":          true,
		"correction_lock": true,
	})
	if isToolError(createRes) {
		t.Fatalf("memory_add pinned failed: %s", resultText(t, createRes))
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(resultText(t, createRes)), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	wantLock := day0.Add(store.DefaultCorrectionLockDuration).Format(time.RFC3339)
	if created["pinned"] != true || created["locked_until"] != wantLock {
		t.Fatalf("expected pinned=true and locked_until=%q, got %+v", wantLock, created)
	}

	// Non-forced overwrite returns a tool error (409 Conflict).
	conflictRes := env.callTool(srv, "memory_add", map[string]any{
		"id":             "mcp-prot-1",
		"bucket":         "team",
		"scope":          "ops",
		"title":          "Unauthorized overwrite",
		"content":        "Should be rejected.",
		"source_ref":     "docs/ops.md",
		"author_profile": "alice",
	})
	if !isToolError(conflictRes) || !strings.Contains(resultText(t, conflictRes), "409") {
		t.Fatalf("expected 409 tool error on non-forced overwrite, got %+v", conflictRes)
	}

	// Forced overwrite succeeds and can update locked_until and unpin.
	explicitLock := day0.Add(14 * 24 * time.Hour).Format(time.RFC3339)
	forcedRes := env.callTool(srv, "memory_add", map[string]any{
		"id":             "mcp-prot-1",
		"bucket":         "team",
		"scope":          "ops",
		"title":          "Forced MCP update",
		"content":        "Updated with explicit force.",
		"source_ref":     "docs/ops.md",
		"author_profile": "alice",
		"pinned":         false,
		"locked_until":   explicitLock,
		"force":          true,
	})
	if isToolError(forcedRes) {
		t.Fatalf("forced memory_add failed: %s", resultText(t, forcedRes))
	}
	var updated map[string]any
	if err := json.Unmarshal([]byte(resultText(t, forcedRes)), &updated); err != nil {
		t.Fatalf("decode forced response: %v", err)
	}
	if updated["title"] != "Forced MCP update" || updated["locked_until"] != explicitLock {
		t.Fatalf("unexpected forced update payload: %+v", updated)
	}
	if _, hasPinned := updated["pinned"]; hasPinned {
		t.Fatalf("expected pinned omitted when false, got %+v", updated)
	}
}

func TestMCPDomainDownrankAndQueryForwarding(t *testing.T) {
	vecs := map[string][]float64{
		"deploy checklist": {1.0, 0.0, 0.0},
		"Target Note":      {0.99, 0.14, 0.0},
		"Ops Note 1":       {0.95, 0.31, 0.0},
		"Ops Note 2":       {0.92, 0.39, 0.0},
		"Ops Note 3":       {0.89, 0.45, 0.0},
		"Ops Note 4":       {0.85, 0.52, 0.0},
		"Ops Note 5":       {0.80, 0.60, 0.0},
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if v, ok := vecs[text]; ok {
			return v, nil
		}
		if idx := strings.Index(text, "\n\n"); idx > 0 {
			if v, ok := vecs[text[:idx]]; ok {
				return v, nil
			}
		}
		return []float64{0.5, 0.5, 0.5}, nil
	}}

	env := newMCPTestEnvWithEmbedder(t, emb)
	env.store.SetDedupThreshold(0)

	// Verify schemas expose domain and downrank_weight on memory_search & memory_index,
	// and memory_downrank has required id/domain plus optional weight/reason.
	byName := make(map[string]Tool)
	for _, tool := range Tools() {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"memory_search", "memory_index"} {
		props := byName[name].InputSchema["properties"].(map[string]any)
		for _, prop := range []string{"domain", "downrank_weight"} {
			if _, ok := props[prop]; !ok {
				t.Fatalf("expected %q in %s schema", prop, name)
			}
		}
	}
	drProps := byName["memory_downrank"].InputSchema["properties"].(map[string]any)
	for _, prop := range []string{"id", "domain", "weight", "reason"} {
		if _, ok := drProps[prop]; !ok {
			t.Fatalf("expected %q in memory_downrank schema", prop)
		}
	}

	env.seed(store.UpsertInput{
		ID:      "mcp-target",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Target Note",
		Content: "deploy checklist deploy checklist deploy checklist primary reference.",
		Tags:    []string{"domain:brand"},
	})
	for i := 1; i <= 5; i++ {
		env.seed(store.UpsertInput{
			ID:      "mcp-ops-" + string(rune('0'+i)),
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Note " + string(rune('0'+i)),
			Content: "Production deploy checklist for ops service.",
			Tags:    []string{"domain:ops"},
		})
	}

	// Read-only MCP server blocks memory_downrank.
	roSrv := env.newServer(func(c *Config) { c.AllowWrite = false })
	denied := env.callTool(roSrv, "memory_downrank", map[string]any{
		"id":     "mcp-target",
		"domain": "domain:ops",
	})
	if !isToolError(denied) || !strings.Contains(resultText(t, denied), "read-only") {
		t.Fatalf("expected read-only error for memory_downrank, got %+v", denied)
	}

	// Write-enabled MCP server executes memory_downrank.
	rwSrv := env.newServer(func(c *Config) { c.AllowWrite = true })
	drRes := env.callTool(rwSrv, "memory_downrank", map[string]any{
		"id":     "mcp-target",
		"domain": "domain:ops",
		"weight": 0.2,
		"reason": "brand checklist is noisy in ops",
	})
	if isToolError(drRes) {
		t.Fatalf("memory_downrank failed: %s", resultText(t, drRes))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(resultText(t, drRes)), &rec); err != nil {
		t.Fatalf("decode memory_downrank response: %v", err)
	}
	if rec["memory_id"] != "mcp-target" || rec["domain"] != "domain:ops" || rec["count"] != float64(1) || rec["weight"] != float64(0.2) {
		t.Fatalf("unexpected memory_downrank record: %+v", rec)
	}

	// memory_search forwards domain=domain:ops and drops mcp-target below top-5.
	opsSearch := env.callTool(roSrv, "memory_search", map[string]any{
		"query":  "deploy checklist",
		"bucket": "team",
		"domain": "domain:ops",
		"limit":  10,
	})
	if isToolError(opsSearch) {
		t.Fatalf("memory_search ops failed: %s", resultText(t, opsSearch))
	}
	var opsPayload struct {
		Results []struct {
			ID    string  `json:"id"`
			Score float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(resultText(t, opsSearch)), &opsPayload); err != nil {
		t.Fatalf("decode ops search: %v", err)
	}
	targetIdx := -1
	var opsScore float64
	for i, r := range opsPayload.Results {
		if r.ID == "mcp-target" {
			targetIdx = i
			opsScore = r.Score
			break
		}
	}
	if targetIdx < 5 {
		t.Fatalf("expected mcp-target below top-5 in MCP domain:ops search, got index %d", targetIdx)
	}

	// memory_search forwards downrank_weight override (0.95 keeps score much higher than 0.2).
	overrideSearch := env.callTool(roSrv, "memory_search", map[string]any{
		"query":           "deploy checklist",
		"bucket":          "team",
		"domain":          "domain:ops",
		"downrank_weight": 0.95,
		"limit":           10,
	})
	if isToolError(overrideSearch) {
		t.Fatalf("memory_search override failed: %s", resultText(t, overrideSearch))
	}
	var overridePayload struct {
		Results []struct {
			ID    string  `json:"id"`
			Score float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(resultText(t, overrideSearch)), &overridePayload); err != nil {
		t.Fatalf("decode override search: %v", err)
	}
	var overrideScore float64
	for _, r := range overridePayload.Results {
		if r.ID == "mcp-target" {
			overrideScore = r.Score
			break
		}
	}
	if overrideScore <= opsScore*3 {
		t.Fatalf("expected downrank_weight=0.95 score (%.6f) to be significantly higher than weight=0.2 score (%.6f)", overrideScore, opsScore)
	}

	// memory_index forwards domain and downrank_weight.
	idxRes := env.callTool(roSrv, "memory_index", map[string]any{
		"query":  "deploy checklist",
		"bucket": "team",
		"domain": "domain:ops",
		"limit":  10,
	})
	if isToolError(idxRes) {
		t.Fatalf("memory_index ops failed: %s", resultText(t, idxRes))
	}
	var idxPayload struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(resultText(t, idxRes)), &idxPayload); err != nil {
		t.Fatalf("decode index: %v", err)
	}
	idxPos := -1
	for i, it := range idxPayload.Items {
		if it.ID == "mcp-target" {
			idxPos = i
			break
		}
	}
	if idxPos < 5 {
		t.Fatalf("expected mcp-target below top-5 in MCP memory_index domain:ops, got index %d", idxPos)
	}

	// Invalid downrank_weight / weight arguments return tool errors.
	if !isToolError(env.callTool(roSrv, "memory_search", map[string]any{
		"query":           "deploy checklist",
		"domain":          "domain:ops",
		"downrank_weight": 1.0,
	})) {
		t.Fatalf("expected tool error for downrank_weight=1.0 on memory_search")
	}
	if !isToolError(env.callTool(rwSrv, "memory_downrank", map[string]any{
		"id":     "mcp-target",
		"domain": "domain:ops",
		"weight": 0.0,
	})) {
		t.Fatalf("expected tool error for weight=0.0 on memory_downrank")
	}
}

func TestMemoryIndexStandardizedSummary20Records(t *testing.T) {
	env := newMCPTestEnv(t)
	env.store.SetDedupThreshold(0)
	srv := env.newServer()

	// Seed 20 diverse records across dates, domains, scopes, buckets, unicode,
	// pipes, multiline titles, and very long titles. All share the keyword
	// "atlasindex" in content so both recent mode and query mode return all 20.
	baseTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	records := []store.UpsertInput{
		{ID: "idx-01", Bucket: "team", Scope: "ops", Title: "Deploy pipeline overview", Content: "atlasindex deployment notes", Tags: []string{"domain:ops", "ci"}},
		{ID: "idx-02", Bucket: "team", Scope: "backend", Title: "Multiple domain tags pick first", Content: "atlasindex multi-domain", Tags: []string{"misc", "domain:infra", "domain:ops"}},
		{ID: "idx-03", Bucket: "team", Scope: "Backend Services", Title: "Scope fallback slug", Content: "atlasindex scope slug", Tags: []string{"api"}},
		{ID: "idx-04", Bucket: "personal", Scope: "global", Title: "Personal global scope", Content: "atlasindex personal note", Tags: []string{"prefs"}},
		{ID: "idx-05", Bucket: "team", Scope: "analytics", Title: strings.Repeat("Long headline segment ", 20), Content: "atlasindex long title", Tags: []string{"domain:data"}},
		{ID: "idx-06", Bucket: "team", Scope: "i18n", Title: strings.Repeat("日本語テスト🚀", 40), Content: "atlasindex unicode CJK emoji", Tags: []string{"domain:i18n"}},
		{ID: "idx-07", Bucket: "team", Scope: "ops", Title: "Pipe | separated | title\nwith\tnewlines\r\nand tabs", Content: "atlasindex sanitized title", Tags: []string{"domain:ops"}},
		{ID: "idx-08", Bucket: "team", Scope: "sec", Title: "Rotate TLS certificates", Content: "atlasindex security certs", Tags: []string{"domain:security"}},
		{ID: "idx-09", Bucket: "personal", Scope: "notes", Title: "Vim keybindings", Content: "atlasindex editor setup", Tags: []string{"editor"}},
		{ID: "idx-10", Bucket: "team", Scope: "frontend", Title: "Design tokens v3", Content: "atlasindex design system", Tags: []string{"domain:ui"}},
		{ID: "idx-11", Bucket: "team", Scope: "data-eng", Title: "Warehouse partitioning", Content: "atlasindex warehouse", Tags: []string{"sql"}},
		{ID: "idx-12", Bucket: "team", Scope: "qa", Title: "Flaky test triage | queue", Content: "atlasindex qa process", Tags: []string{"domain:qa"}},
		{ID: "idx-13", Bucket: "personal", Scope: "reading", Title: "Distributed consensus paper", Content: "atlasindex raft notes", Tags: []string{"domain:research"}},
		{ID: "idx-14", Bucket: "team", Scope: "billing", Title: "Invoice reconciliation\nchecklist", Content: "atlasindex billing flow", Tags: []string{"finance"}},
		{ID: "idx-15", Bucket: "team", Scope: "mobile", Title: "iOS release checklist 📱", Content: "atlasindex mobile release", Tags: []string{"domain:mobile"}},
		{ID: "idx-16", Bucket: "team", Scope: "platform", Title: "SQLite busy timeout tuning", Content: "atlasindex sqlite tuning", Tags: []string{"domain:storage"}},
		{ID: "idx-17", Bucket: "personal", Scope: "career", Title: "Quarterly review goals", Content: "atlasindex goals", Tags: []string{"planning"}},
		{ID: "idx-18", Bucket: "team", Scope: "support", Title: "Escalation matrix | tier-2", Content: "atlasindex support triage", Tags: []string{"domain:support"}},
		{ID: "idx-19", Bucket: "team", Scope: "ml", Title: strings.Repeat("Embedding benchmark detail ", 15), Content: "atlasindex embedding eval", Tags: []string{"domain:ml"}},
		{ID: "idx-20", Bucket: "team", Scope: "sre", Title: "On-call handoff\ttemplate", Content: "atlasindex oncall handoff", Tags: []string{"domain:sre"}},
	}
	if len(records) != 20 {
		t.Fatalf("expected 20 seed records, got %d", len(records))
	}

	for i, rec := range records {
		ts := baseTime.AddDate(0, 0, i)
		env.store.SetNowFunc(func() time.Time { return ts })
		env.seed(rec)
	}

	headlineRE := regexp.MustCompile(`^[^\s|]+ \| \d{4}-\d{2}-\d{2} \| domain:[^\s|]+ \| .+$`)

	verifyIndexCall := func(modeName string, args map[string]any) map[string]string {
		t.Helper()
		res := env.callTool(srv, "memory_index", args)
		if isToolError(res) {
			t.Fatalf("%s memory_index failed: %s", modeName, resultText(t, res))
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
			t.Fatalf("%s decode memory_index payload: %v", modeName, err)
		}
		if payload["count"] != float64(20) || payload["total"] != float64(20) {
			t.Fatalf("%s expected count=20 total=20, got count=%v total=%v", modeName, payload["count"], payload["total"])
		}
		items := payload["items"].([]any)
		if len(items) != 20 {
			t.Fatalf("%s expected 20 items, got %d", modeName, len(items))
		}

		summariesByID := make(map[string]string, len(items))
		for i, rawItem := range items {
			item := rawItem.(map[string]any)
			id := item["id"].(string)
			summary := item["summary"].(string)
			if utf8.RuneCountInString(summary) > store.IndexSummaryMaxRunes {
				t.Fatalf("%s item %d (%s): summary exceeds %d runes (%d): %q", modeName, i, id, store.IndexSummaryMaxRunes, utf8.RuneCountInString(summary), summary)
			}
			if strings.ContainsAny(summary, "\n\r\t") {
				t.Fatalf("%s item %d (%s): summary is not single-line: %q", modeName, i, id, summary)
			}
			if !headlineRE.MatchString(summary) {
				t.Fatalf("%s item %d (%s): summary does not match headline pattern: %q", modeName, i, id, summary)
			}
			parts := strings.Split(summary, " | ")
			if len(parts) != 4 {
				t.Fatalf("%s item %d (%s): expected 4 parts, got %d: %q", modeName, i, id, len(parts), summary)
			}
			if parts[0] != id {
				t.Fatalf("%s item %d (%s): field 0 = %q, want %q", modeName, i, id, parts[0], id)
			}
			summariesByID[id] = summary
		}
		for i := 1; i <= 20; i++ {
			wantID := fmt.Sprintf("idx-%02d", i)
			if _, ok := summariesByID[wantID]; !ok {
				t.Fatalf("%s missing expected record %s", modeName, wantID)
			}
		}
		return summariesByID
	}

	recentSummaries := verifyIndexCall("recent", map[string]any{
		"limit":  50,
		"offset": 0,
	})
	querySummaries := verifyIndexCall("query", map[string]any{
		"query":  "atlasindex",
		"limit":  50,
		"offset": 0,
	})

	// Spot-check deterministic formatting parity between recent and query modes.
	for id, recentSum := range recentSummaries {
		if querySummaries[id] != recentSum {
			t.Fatalf("summary mismatch for %s: recent=%q query=%q", id, recentSum, querySummaries[id])
		}
	}
	if got := recentSummaries["idx-01"]; got != "idx-01 | 2026-01-01 | domain:ops | Deploy pipeline overview" {
		t.Fatalf("unexpected idx-01 summary: %q", got)
	}
	if got := recentSummaries["idx-02"]; got != "idx-02 | 2026-01-02 | domain:infra | Multiple domain tags pick first" {
		t.Fatalf("unexpected idx-02 summary: %q", got)
	}
	if got := recentSummaries["idx-03"]; got != "idx-03 | 2026-01-03 | domain:backend-services | Scope fallback slug" {
		t.Fatalf("unexpected idx-03 summary: %q", got)
	}
	if got := recentSummaries["idx-07"]; got != "idx-07 | 2026-01-07 | domain:ops | Pipe - separated - title with newlines and tabs" {
		t.Fatalf("unexpected idx-07 summary: %q", got)
	}
	if !strings.HasSuffix(recentSummaries["idx-05"], "...") {
		t.Fatalf("expected idx-05 long title to be truncated with '...': %q", recentSummaries["idx-05"])
	}
	if !strings.HasSuffix(recentSummaries["idx-06"], "...") {
		t.Fatalf("expected idx-06 long unicode title to be truncated with '...': %q", recentSummaries["idx-06"])
	}
}
