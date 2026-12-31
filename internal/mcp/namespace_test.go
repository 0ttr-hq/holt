package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/0ttr-hq/holt/internal/api"
	"github.com/0ttr-hq/holt/internal/store"
)

func TestConfigFromEnvProfilePrecedence(t *testing.T) {
	t.Setenv("HOLT_PROFILE", "")
	t.Setenv("HOLT_MCP_PROFILE", "")

	var warnBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Default is empty.
	cfg := ConfigFromEnvWithLogger(logger)
	if cfg.Profile != "" {
		t.Fatalf("expected empty default Profile, got %q", cfg.Profile)
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("unexpected warnings for unset profile vars: %q", warnBuf.String())
	}

	// HOLT_MCP_PROFILE resolves when HOLT_PROFILE is unset.
	t.Setenv("HOLT_MCP_PROFILE", "operator")
	cfg = ConfigFromEnvWithLogger(logger)
	if cfg.Profile != "operator" {
		t.Fatalf("expected HOLT_MCP_PROFILE=operator, got %q", cfg.Profile)
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("unexpected warnings for HOLT_MCP_PROFILE: %q", warnBuf.String())
	}

	// Canonical HOLT_PROFILE takes precedence over HOLT_MCP_PROFILE.
	t.Setenv("HOLT_PROFILE", "  curator  ")
	cfg = ConfigFromEnvWithLogger(logger)
	if cfg.Profile != "curator" {
		t.Fatalf("expected HOLT_PROFILE=curator to override HOLT_MCP_PROFILE, got %q", cfg.Profile)
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("unexpected warnings for HOLT_PROFILE: %q", warnBuf.String())
	}
}

func TestNamespaceToolSchemas(t *testing.T) {
	byName := make(map[string]Tool)
	for _, tool := range Tools() {
		byName[tool.Name] = tool
	}

	for _, name := range []string{"memory_search", "memory_list", "memory_index"} {
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("missing tool %q", name)
		}
		props := tool.InputSchema["properties"].(map[string]any)

		profileProp, ok := props["profile"].(map[string]any)
		if !ok || profileProp["type"] != "string" {
			t.Fatalf("tool %s missing string profile property: %+v", name, props["profile"])
		}
		allScopesProp, ok := props["all_scopes"].(map[string]any)
		if !ok || allScopesProp["type"] != "boolean" {
			t.Fatalf("tool %s missing boolean all_scopes property: %+v", name, props["all_scopes"])
		}
		scopeProp, ok := props["scope"].(map[string]any)
		if !ok {
			t.Fatalf("tool %s missing scope property", name)
		}
		desc, _ := scopeProp["description"].(string)
		for _, token := range []string{"team", "profile:<name>", "comma-separated", "*"} {
			if !strings.Contains(desc, token) {
				t.Fatalf("tool %s scope description %q should mention %q", name, desc, token)
			}
		}
	}
}

func TestMCPProfileHeaderAndQueryForwarding(t *testing.T) {
	var (
		gotProfileHeader string
		gotQuery         string
		gotPath          string
	)
	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProfileHeader = r.Header.Get("X-Holt-Profile")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer mockAPI.Close()

	srv := NewServer(Config{
		BaseURL: mockAPI.URL,
		Token:   testToken,
		Harness: "mcp-test",
		Profile: "curator",
	})
	env := &mcpTestEnv{t: t}

	// memory_search sends X-Holt-Profile header and forwards profile & all_scopes params.
	res := env.callTool(srv, "memory_search", map[string]any{
		"query":      "deploy",
		"profile":    "operator",
		"all_scopes": true,
	})
	if isToolError(res) {
		t.Fatalf("memory_search failed: %s", resultText(t, res))
	}
	if gotPath != "/memories/search" || gotProfileHeader != "curator" {
		t.Fatalf("unexpected request: path=%q header=%q", gotPath, gotProfileHeader)
	}
	if !strings.Contains(gotQuery, "profile=operator") || !strings.Contains(gotQuery, "all_scopes=true") {
		t.Fatalf("expected profile=operator and all_scopes=true in query %q", gotQuery)
	}

	// memory_list forwards profile & all_scopes params and sends X-Holt-Profile.
	res = env.callTool(srv, "memory_list", map[string]any{
		"profile":    "curator",
		"all_scopes": true,
	})
	if isToolError(res) {
		t.Fatalf("memory_list failed: %s", resultText(t, res))
	}
	if gotPath != "/memories/search" || gotProfileHeader != "curator" {
		t.Fatalf("unexpected memory_list request: path=%q header=%q", gotPath, gotProfileHeader)
	}
	if !strings.Contains(gotQuery, "profile=curator") || !strings.Contains(gotQuery, "all_scopes=true") {
		t.Fatalf("expected profile=curator and all_scopes=true in query %q", gotQuery)
	}

	// memory_index forwards profile & all_scopes params and sends X-Holt-Profile.
	res = env.callTool(srv, "memory_index", map[string]any{
		"query":      "deploy",
		"profile":    "profile:curator",
		"all_scopes": true,
	})
	if isToolError(res) {
		t.Fatalf("memory_index failed: %s", resultText(t, res))
	}
	if gotPath != "/memories/index" || gotProfileHeader != "curator" {
		t.Fatalf("unexpected memory_index request: path=%q header=%q", gotPath, gotProfileHeader)
	}
	if !strings.Contains(gotQuery, "profile=profile%3Acurator") || !strings.Contains(gotQuery, "all_scopes=true") {
		t.Fatalf("expected profile and all_scopes=true in query %q", gotQuery)
	}

	// Without Config.Profile, X-Holt-Profile header is omitted.
	srvNoProfile := NewServer(Config{
		BaseURL: mockAPI.URL,
		Token:   testToken,
		Harness: "mcp-test",
	})
	res = env.callTool(srvNoProfile, "memory_list", map[string]any{})
	if isToolError(res) {
		t.Fatalf("memory_list without profile failed: %s", resultText(t, res))
	}
	if gotProfileHeader != "" {
		t.Fatalf("expected empty X-Holt-Profile header when Config.Profile is unset, got %q", gotProfileHeader)
	}
}

func TestMCPNamespaceIsolationEndToEnd(t *testing.T) {
	env := newMCPTestEnv(t)
	env.store.SetDedupThreshold(0)

	env.seed(store.UpsertInput{
		ID:      "mcp-team",
		Bucket:  "team",
		Scope:   "team",
		Title:   "Team rollout convention",
		Content: "Shared team rollout checklist.",
	})
	env.seed(store.UpsertInput{
		ID:      "mcp-curator",
		Bucket:  "team",
		Scope:   "profile:curator",
		Title:   "Curator rollout note",
		Content: "Curator private rollout checklist.",
	})
	env.seed(store.UpsertInput{
		ID:      "mcp-operator",
		Bucket:  "team",
		Scope:   "profile:operator",
		Title:   "Operator rollout note",
		Content: "Operator private rollout checklist.",
	})

	extract := func(tool string, res map[string]any, key string) []string {
		t.Helper()
		if isToolError(res) {
			t.Fatalf("%s returned tool error: %s", tool, resultText(t, res))
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
			t.Fatalf("unmarshal %s response: %v", tool, err)
		}
		rawItems := payload[key].([]any)
		ids := make([]string, 0, len(rawItems))
		for _, item := range rawItems {
			ids = append(ids, item.(map[string]any)["id"].(string))
		}
		slices.Sort(ids)
		return ids
	}

	curatorSrv := env.newServer(func(c *Config) {
		c.Profile = "curator"
	})

	// Default calls under Config.Profile="curator" exclude profile:operator across search, list, and index.
	wantCurator := []string{"mcp-curator", "mcp-team"}
	wantAll := []string{"mcp-curator", "mcp-operator", "mcp-team"}

	if got := extract("memory_search", env.callTool(curatorSrv, "memory_search", map[string]any{"query": "rollout"}), "results"); !slices.Equal(got, wantCurator) {
		t.Fatalf("memory_search with Config.Profile=curator got %v, want %v", got, wantCurator)
	}
	if got := extract("memory_list", env.callTool(curatorSrv, "memory_list", map[string]any{}), "results"); !slices.Equal(got, wantCurator) {
		t.Fatalf("memory_list with Config.Profile=curator got %v, want %v", got, wantCurator)
	}
	if got := extract("memory_index", env.callTool(curatorSrv, "memory_index", map[string]any{"query": "rollout"}), "items"); !slices.Equal(got, wantCurator) {
		t.Fatalf("memory_index with Config.Profile=curator got %v, want %v", got, wantCurator)
	}

	// all_scopes=true overrides Config.Profile="curator" across all three read tools.
	if got := extract("memory_search all_scopes", env.callTool(curatorSrv, "memory_search", map[string]any{"query": "rollout", "all_scopes": true}), "results"); !slices.Equal(got, wantAll) {
		t.Fatalf("memory_search all_scopes=true got %v, want %v", got, wantAll)
	}
	if got := extract("memory_list all_scopes", env.callTool(curatorSrv, "memory_list", map[string]any{"all_scopes": true}), "results"); !slices.Equal(got, wantAll) {
		t.Fatalf("memory_list all_scopes=true got %v, want %v", got, wantAll)
	}
	if got := extract("memory_index all_scopes", env.callTool(curatorSrv, "memory_index", map[string]any{"query": "rollout", "all_scopes": true}), "items"); !slices.Equal(got, wantAll) {
		t.Fatalf("memory_index all_scopes=true got %v, want %v", got, wantAll)
	}

	// scope="*" also returns all namespaces.
	if got := extract("memory_search scope=*", env.callTool(curatorSrv, "memory_search", map[string]any{"query": "rollout", "scope": "*"}), "results"); !slices.Equal(got, wantAll) {
		t.Fatalf("memory_search scope=* got %v, want %v", got, wantAll)
	}

	// Explicit profile arg overrides Config.Profile="curator" to query as operator.
	wantOperator := []string{"mcp-operator", "mcp-team"}
	if got := extract("memory_search profile=operator", env.callTool(curatorSrv, "memory_search", map[string]any{"query": "rollout", "profile": "operator"}), "results"); !slices.Equal(got, wantOperator) {
		t.Fatalf("memory_search profile=operator got %v, want %v", got, wantOperator)
	}
}

func TestMCPUnseenNamespaceRecallAutoCreateAnd40Workers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mcp_concurrent.db")
	st, err := store.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.SetDedupThreshold(0)
	apiSrv := httptest.NewServer(api.NewServer(st, testToken, nil))
	t.Cleanup(func() {
		apiSrv.Close()
		_ = st.Close()
	})

	env := &mcpTestEnv{t: t, store: st, apiSrv: apiSrv}
	srv := env.newServer(func(c *Config) {
		c.AllowWrite = true
		c.Harness = "mcp-worker"
	})

	// Unseen namespace recall across search, list, index, and fetch returns empty lists without error.
	for _, tc := range []struct {
		tool string
		args map[string]any
		key  string
	}{
		{"memory_search", map[string]any{"query": "deploy", "bucket": "team", "scope": "project:unseen"}, "results"},
		{"memory_search", map[string]any{"query": "deploy", "bucket": "team", "profile": "unseen-worker"}, "results"},
		{"memory_list", map[string]any{"bucket": "team", "scope": "profile:unseen-worker"}, "results"},
		{"memory_index", map[string]any{"bucket": "team", "scope": "project:unseen"}, "items"},
		{"memory_index", map[string]any{"query": "deploy", "bucket": "team", "profile": "unseen-worker"}, "items"},
		{"memory_fetch", map[string]any{"ids": []string{"nonexistent-id"}}, "memories"},
	} {
		res := env.callTool(srv, tc.tool, tc.args)
		if isToolError(res) {
			t.Fatalf("%s(%+v) returned unexpected tool error: %s", tc.tool, tc.args, resultText(t, res))
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(resultText(t, res)), &payload); err != nil {
			t.Fatalf("unmarshal %s payload: %v", tc.tool, err)
		}
		items, ok := payload[tc.key].([]any)
		if !ok || len(items) != 0 {
			t.Fatalf("%s(%+v) %q = %+v, want empty list", tc.tool, tc.args, tc.key, payload[tc.key])
		}
	}

	// memory_add with profile auto-creates profile:<name> namespace.
	addProf := env.callTool(srv, "memory_add", map[string]any{
		"bucket":         "team",
		"profile":        "Auto-Profile",
		"title":          "Profile memory",
		"content":        "Auto-created via MCP memory_add profile field.",
		"source_ref":     "ticket/1356",
		"author_profile": "auto-profile",
	})
	if isToolError(addProf) {
		t.Fatalf("memory_add with profile failed: %s", resultText(t, addProf))
	}
	var addProfPayload map[string]any
	if err := json.Unmarshal([]byte(resultText(t, addProf)), &addProfPayload); err != nil {
		t.Fatalf("unmarshal addProf: %v", err)
	}
	if addProfPayload["scope"] != "profile:auto-profile" {
		t.Fatalf("memory_add profile scope = %v, want profile:auto-profile", addProfPayload["scope"])
	}

	// 40 parallel MCP workers performing mixed unseen recall, store (auto-creating namespaces), and recall.
	const numWorkers = 40
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	recordErr := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	start := make(chan struct{})
	for w := range numWorkers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start

			workerScope := fmt.Sprintf("profile:mcp-worker-%02d", workerID)
			// 1. Unseen recall -> empty, not an error.
			res := env.callTool(srv, "memory_search", map[string]any{
				"query":  "runbook",
				"bucket": "team",
				"scope":  workerScope,
			})
			if isToolError(res) {
				recordErr(fmt.Errorf("worker %d unseen search: %s", workerID, resultText(t, res)))
				return
			}

			// 2. Store into unseen worker namespace + shared race namespace.
			var createdID string
			for _, sc := range []string{workerScope, "project:mcp-shared-race"} {
				addRes := env.callTool(srv, "memory_add", map[string]any{
					"bucket":         "team",
					"scope":          sc,
					"title":          fmt.Sprintf("MCP worker %d note", workerID),
					"content":        fmt.Sprintf("Runbook port is %d for worker %d in %s.", 7000+workerID, workerID, sc),
					"source_ref":     fmt.Sprintf("mcp/w%d", workerID),
					"author_profile": fmt.Sprintf("mcp-worker-%02d", workerID),
				})
				if isToolError(addRes) {
					recordErr(fmt.Errorf("worker %d add %s: %s", workerID, sc, resultText(t, addRes)))
					return
				}
				if sc == workerScope {
					var p map[string]any
					if err := json.Unmarshal([]byte(resultText(t, addRes)), &p); err == nil {
						createdID, _ = p["id"].(string)
					}
				}
			}

			// 3. Recall via search, list, index, and fetch.
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"memory_search", map[string]any{"query": "runbook", "bucket": "team", "scope": workerScope}},
				{"memory_list", map[string]any{"bucket": "team", "scope": workerScope}},
				{"memory_index", map[string]any{"query": "runbook", "bucket": "team", "scope": workerScope}},
				{"memory_fetch", map[string]any{"ids": []string{createdID}}},
			} {
				r := env.callTool(srv, call.tool, call.args)
				if isToolError(r) {
					recordErr(fmt.Errorf("worker %d %s: %s", workerID, call.tool, resultText(t, r)))
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("40-worker MCP test hit %d errors (first: %v)", len(errs), errs[0])
	}
}
