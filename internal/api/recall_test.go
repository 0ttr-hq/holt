package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

func postMemory(t *testing.T, env *testEnv, body map[string]any) (int, map[string]any) {
	t.Helper()
	if _, ok := body["bucket"]; !ok {
		body["bucket"] = "team"
	}
	if _, ok := body["scope"]; !ok {
		body["scope"] = "ops"
	}
	status, data, _ := env.doJSON(http.MethodPost, "/memories", body, testToken, true)
	return status, data
}

func searchMemories(t *testing.T, env *testEnv, params url.Values) (int, map[string]any) {
	t.Helper()
	status, data, _ := env.doJSON(http.MethodGet, "/memories/search?"+params.Encode(), nil, testToken, true)
	return status, data
}

func resultByID(t *testing.T, data map[string]any, id string) map[string]any {
	t.Helper()
	for _, item := range data["results"].([]any) {
		if r := item.(map[string]any); r["id"] == id {
			return r
		}
	}
	t.Fatalf("result %q not found in %+v", id, data["results"])
	return nil
}

func resultIDList(data map[string]any) []string {
	var ids []string
	for _, item := range data["results"].([]any) {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func seedReplicas(t *testing.T, env *testEnv) {
	t.Helper()
	for _, body := range []map[string]any{
		{"id": "old", "title": "Atlas scaling scaling", "content": "atlas.replicas = 3", "occurred_at": "2026-01-01"},
		{"id": "new", "title": "Capacity change", "content": "atlas.replicas = 9", "occurred_at": "2026-02-01T09:00:00Z"},
	} {
		if status, data := postMemory(t, env, body); status != http.StatusCreated {
			t.Fatalf("seed %v: %d %+v", body["id"], status, data)
		}
	}
}

func TestUpsertAcceptsOccurredAtAuthorityAndSupersedes(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)

	status, data := postMemory(t, env, map[string]any{
		"id": "runbook-v1", "title": "Deploy runbook", "content": "Run the deploy script by hand.",
		"occurred_at": "2026-01-10", "authority": "Verified",
	})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %+v", status, data)
	}
	status, data = postMemory(t, env, map[string]any{
		"id": "runbook-v2", "title": "Deploy runbook", "content": "Deployments run through the pipeline.",
		"occurred_at": "2026-03-01T08:30:00Z", "authority": "system", "supersedes": []string{"runbook-v1"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %+v", status, data)
	}

	_, found := searchMemories(t, env, url.Values{"q": {"deploy runbook"}, "superseded": {"include"}})
	v1 := resultByID(t, found, "runbook-v1")
	v2 := resultByID(t, found, "runbook-v2")
	if v1["superseded"] != true || v1["superseded_by"] != "runbook-v2" {
		t.Fatalf("runbook-v1 = %+v", v1)
	}
	if v2["authority"] != "system" || v2["occurred_at"] == "" || v2["occurred_at"] == nil {
		t.Fatalf("runbook-v2 = %+v", v2)
	}
}

func TestUpsertValidation(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"bad occurred_at", map[string]any{"occurred_at": "last tuesday"}, "occurred_at must be RFC3339"},
		{"blank occurred_at", map[string]any{"occurred_at": " "}, "occurred_at must be RFC3339"},
		{"bad calendar date", map[string]any{"occurred_at": "2026-02-31"}, "occurred_at must be RFC3339"},
		{"bad authority", map[string]any{"authority": "admin"}, "authority must be one of system, verified, user, inferred"},
		{"blank authority", map[string]any{"authority": ""}, "authority must be one of"},
		{"blank supersedes id", map[string]any{"supersedes": []string{"a", " "}}, "supersedes must contain non-empty"},
		{"self supersedes", map[string]any{"id": "same", "supersedes": []string{"same"}}, "own id"},
		{"too many supersedes", map[string]any{"supersedes": make([]string, 101)}, "at most 100"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"title": "Entry", "content": "Some content."}
			for k, v := range tc.body {
				body[k] = v
			}
			status, data := postMemory(t, env, body)
			msg, _ := data["error"].(string)
			if status != http.StatusBadRequest || !strings.Contains(msg, tc.want) {
				t.Fatalf("got %d %+v, want 400 containing %q", status, data, tc.want)
			}
		})
	}

	status, data := postMemory(t, env, map[string]any{
		"title": "Entry", "content": "Some content.", "supersedes": "not-an-array",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("string supersedes: %d %+v", status, data)
	}
}

func TestSearchNewFieldsAndSupersededModes(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	seedReplicas(t, env)

	status, data := searchMemories(t, env, url.Values{"q": {"scaling"}})
	if status != http.StatusOK || data["status"] != "ok" {
		t.Fatalf("default search: %d %+v", status, data)
	}
	if _, ok := data["estimated_tokens"].(float64); !ok {
		t.Fatalf("missing estimated_tokens: %+v", data)
	}
	if ids := resultIDList(data); len(ids) != 2 || ids[0] != "new" || ids[1] != "old" {
		t.Fatalf("demote order = %v, want new then old", ids)
	}
	old := resultByID(t, data, "old")
	if old["superseded"] != true || old["superseded_by"] != "new" {
		t.Fatalf("old = %+v", old)
	}

	_, data = searchMemories(t, env, url.Values{"q": {"scaling"}, "superseded": {"exclude"}})
	if ids := resultIDList(data); len(ids) != 1 || ids[0] != "new" {
		t.Fatalf("exclude = %v", ids)
	}

	_, data = searchMemories(t, env, url.Values{"q": {"scaling"}, "superseded": {"INCLUDE"}})
	if ids := resultIDList(data); len(ids) != 2 || ids[0] != "old" {
		t.Fatalf("include = %v, want old ranked first", ids)
	}
}

func TestSearchStaleClaims(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	seedReplicas(t, env)
	postMemory(t, env, map[string]any{
		"id": "mixed", "title": "Atlas notes", "occurred_at": "2026-01-15",
		"content": "atlas.replicas = 4\natlas.owner = harbor crew",
	})

	_, data := searchMemories(t, env, url.Values{"q": {"harbor crew"}})
	mixed := resultByID(t, data, "mixed")
	stale, ok := mixed["stale_claims"].([]any)
	if !ok || len(stale) != 1 {
		t.Fatalf("mixed = %+v", mixed)
	}
	claim := stale[0].(map[string]any)
	if claim["slot"] != "atlas.replicas" || claim["value"] != "4" || claim["current_value"] != "9" || claim["superseded_by"] != "new" {
		t.Fatalf("stale claim = %+v", claim)
	}
	resultByID(t, data, "new")
}

func TestSearchMaxTokens(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	filler := strings.Repeat("harbor ", 60)
	for _, id := range []string{"a", "b", "c"} {
		postMemory(t, env, map[string]any{"id": id, "title": "Entry " + id, "content": filler + id})
	}

	_, full := searchMemories(t, env, url.Values{"q": {"harbor"}})
	if len(resultIDList(full)) != 3 {
		t.Fatalf("unbudgeted = %v", resultIDList(full))
	}
	_, capped := searchMemories(t, env, url.Values{"q": {"harbor"}, "max_tokens": {"230"}})
	if got := len(resultIDList(capped)); got != 2 {
		t.Fatalf("budgeted results = %d, want 2", got)
	}
	if tokens := capped["estimated_tokens"].(float64); tokens > 230 || tokens == 0 {
		t.Fatalf("estimated_tokens = %v", tokens)
	}
	_, tiny := searchMemories(t, env, url.Values{"q": {"harbor"}, "max_tokens": {"1"}})
	if got := len(resultIDList(tiny)); got != 1 {
		t.Fatalf("first result must always be kept, got %d", got)
	}
}

func TestSearchAbstain(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	postMemory(t, env, map[string]any{"id": "ops", "title": "Relay hosts", "content": "The relay runs on db-01.example.internal."})

	_, data := searchMemories(t, env, url.Values{"q": {"relay on db-02.example.internal"}})
	if data["status"] != "weak" || len(resultIDList(data)) != 1 {
		t.Fatalf("default = %+v", data)
	}
	if reason, _ := data["reason"].(string); !strings.Contains(reason, "db-02.example.internal") {
		t.Fatalf("reason = %q", reason)
	}

	_, data = searchMemories(t, env, url.Values{"q": {"relay on db-02.example.internal"}, "abstain": {"strict"}})
	if data["status"] != "abstain" || data["count"] != float64(0) {
		t.Fatalf("strict = %+v", data)
	}
	if len(data["results"].([]any)) != 0 || data["estimated_tokens"] != float64(0) {
		t.Fatalf("abstain results = %+v", data)
	}

	_, data = searchMemories(t, env, url.Values{"q": {"relay on db-02.example.internal"}, "abstain": {"off"}})
	if data["status"] != "ok" || len(resultIDList(data)) != 1 {
		t.Fatalf("off = %+v", data)
	}
	_, data = searchMemories(t, env, url.Values{"q": {"relay on db-02.example.internal"}, "abstain": {"signal"}})
	if data["status"] != "weak" {
		t.Fatalf("explicit signal = %+v", data)
	}
}

func TestSearchConflict(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	postMemory(t, env, map[string]any{"id": "east", "title": "Relay capacity", "content": "relay.limit = 40", "occurred_at": "2026-01-05"})
	postMemory(t, env, map[string]any{"id": "west", "title": "Budget sheet", "content": "relay.limit = 60", "occurred_at": "2026-01-05"})

	_, data := searchMemories(t, env, url.Values{"q": {"capacity"}, "limit": {"1"}})
	if data["status"] != "conflict" {
		t.Fatalf("status = %+v", data)
	}
	conflicts := data["conflicts"].([]any)
	if len(conflicts) != 1 || conflicts[0].(map[string]any)["slot"] != "relay.limit" {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	values := conflicts[0].(map[string]any)["values"].([]any)
	if len(values) != 2 || values[0].(map[string]any)["memory_id"] != "east" || values[1].(map[string]any)["value"] != "60" {
		t.Fatalf("values = %+v", values)
	}
}

func TestSearchCausalChain(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	postMemory(t, env, map[string]any{"id": "cause", "title": "Cache stampede", "content": "Every key expired at once."})
	postMemory(t, env, map[string]any{"id": "incident", "title": "Checkout outage", "content": "Checkout outage caused by the cache stampede."})

	_, data := searchMemories(t, env, url.Values{"q": {"why was there a checkout outage"}})
	chain, ok := data["causal_chain"].([]any)
	if !ok || len(chain) < 2 {
		t.Fatalf("causal_chain = %+v", data)
	}
	if first := chain[0].(map[string]any); first["id"] != "cause" || first["relation"] != "causes" {
		t.Fatalf("chain = %+v", chain)
	}
}

func TestSearchValidation(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	cases := []struct {
		name   string
		params url.Values
		want   string
	}{
		{"max_tokens text", url.Values{"max_tokens": {"many"}}, "max_tokens must be a positive integer"},
		{"max_tokens zero", url.Values{"max_tokens": {"0"}}, "max_tokens must be a positive integer"},
		{"max_tokens negative", url.Values{"max_tokens": {"-5"}}, "max_tokens must be a positive integer"},
		{"superseded value", url.Values{"superseded": {"hide"}}, "superseded must be one of demote, exclude, include"},
		{"abstain value", url.Values{"abstain": {"always"}}, "abstain must be one of signal, strict, off"},
		{"abstain auto", url.Values{"abstain": {"auto"}}, "abstain must be one of signal, strict, off"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.params.Set("q", "anything")
			status, data := searchMemories(t, env, tc.params)
			if status != http.StatusBadRequest || data["error"] != tc.want {
				t.Fatalf("got %d %+v, want 400 %q", status, data, tc.want)
			}
		})
	}
}

func TestMemoryHistory(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	postMemory(t, env, map[string]any{"id": "policy", "title": "Retention", "content": "Logs are kept for 30 days."})
	postMemory(t, env, map[string]any{"id": "policy", "title": "Retention", "content": "Logs are kept for 90 days."})
	postMemory(t, env, map[string]any{"id": "quiet", "title": "Untouched", "content": "Nothing changed here."})

	status, data, _ := env.doJSON(http.MethodGet, "/memories/policy/history", nil, testToken, true)
	if status != http.StatusOK || data["memory_id"] != "policy" || data["count"] != float64(1) {
		t.Fatalf("history = %d %+v", status, data)
	}
	rev := data["revisions"].([]any)[0].(map[string]any)
	if rev["reason"] != "overwrite" || !strings.Contains(rev["content"].(string), "30 days") || rev["memory_id"] != "policy" {
		t.Fatalf("revision = %+v", rev)
	}

	postMemory(t, env, map[string]any{"id": "policy", "title": "Retention", "content": "Logs are kept for 180 days."})
	_, data, _ = env.doJSON(http.MethodGet, "/memories/policy/history?limit=1", nil, testToken, true)
	if data["count"] != float64(1) || !strings.Contains(data["revisions"].([]any)[0].(map[string]any)["content"].(string), "90 days") {
		t.Fatalf("limited history = %+v", data)
	}

	status, data, _ = env.doJSON(http.MethodGet, "/memories/quiet/history", nil, testToken, true)
	revisions, isList := data["revisions"].([]any)
	if status != http.StatusOK || data["count"] != float64(0) || !isList || len(revisions) != 0 {
		t.Fatalf("empty history = %d %+v", status, data)
	}

	status, data, _ = env.doJSON(http.MethodGet, "/memories/missing/history", nil, testToken, true)
	if status != http.StatusNotFound || data["error"] != "memory not found" {
		t.Fatalf("missing = %d %+v", status, data)
	}
}

func TestMemoryHistoryAuthMethodAndLimit(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	postMemory(t, env, map[string]any{"id": "policy", "title": "Retention", "content": "Logs are kept for 30 days."})

	if status, _, _ := env.doJSON(http.MethodGet, "/memories/policy/history", nil, "", false); status != http.StatusUnauthorized {
		t.Fatalf("no auth = %d", status)
	}
	if status, _, _ := env.doJSON(http.MethodGet, "/memories/policy/history", nil, "wrong", true); status != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", status)
	}
	if status, _, _ := env.doJSON(http.MethodPost, "/memories/policy/history", map[string]any{}, testToken, true); status != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d", status)
	}
	for _, limit := range []string{"0", "-1", "abc"} {
		status, data, _ := env.doJSON(http.MethodGet, "/memories/policy/history?limit="+limit, nil, testToken, true)
		if status != http.StatusBadRequest || data["error"] != "limit must be a positive integer" {
			t.Fatalf("limit=%s: %d %+v", limit, status, data)
		}
	}
	if status, _, _ := env.doJSON(http.MethodGet, "/memories/a/b/history", nil, testToken, true); status != http.StatusBadRequest {
		t.Fatalf("nested id = %d", status)
	}
}

func TestStatementLinksAreListedAndRejectedOverHTTP(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	for _, body := range []map[string]any{
		{"id": "old", "title": "Pottery", "content": "Pottery class meets in the annex on Wednesdays. Bring your own apron.", "occurred_at": "2026-01-10"},
		{"id": "new", "title": "Pottery room", "content": "The pottery class now meets in the main hall.", "occurred_at": "2026-02-10"},
	} {
		if status, data := postMemory(t, env, body); status != http.StatusCreated {
			t.Fatalf("seed %v: %d %+v", body["id"], status, data)
		}
	}
	_, before := searchMemories(t, env, url.Values{"q": {"where does the pottery class meet"}})
	for _, key := range []string{"outdated", "replaced_by", "outdated_statements"} {
		if _, has := resultByID(t, before, "old")[key]; has {
			t.Fatalf("result without links carries %q", key)
		}
	}
	out, err := env.store.AddStatementLink(context.Background(), store.LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"})
	if err != nil || out.Link.ID == 0 {
		t.Fatalf("link: %+v %v", out, err)
	}

	_, found := searchMemories(t, env, url.Values{"q": {"where does the pottery class meet"}})
	old := resultByID(t, found, "old")
	if old["outdated"] != "question" || old["replaced_by"] != "new" || old["superseded"] != nil || len(old["outdated_statements"].([]any)) != 1 {
		t.Fatalf("old = %+v", old)
	}
	if ids := resultIDList(found); ids[0] != "new" {
		t.Fatalf("order = %v", ids)
	}

	status, listed, _ := env.doJSON(http.MethodGet, "/memories/old/links", nil, testToken, true)
	if status != http.StatusOK || listed["count"] != float64(1) {
		t.Fatalf("list: %d %+v", status, listed)
	}
	if status, _, _ := env.doJSON(http.MethodGet, "/memories/old/links", nil, "", false); status != http.StatusUnauthorized {
		t.Fatalf("list without a token: %d", status)
	}
	if status, _, _ := env.doJSON(http.MethodDelete, "/memories/new/links/999", nil, testToken, true); status != http.StatusNotFound {
		t.Fatalf("reject unknown link: %d", status)
	}
	path := fmt.Sprintf("/memories/old/links/%d", out.Link.ID)
	if status, data, _ := env.doJSON(http.MethodDelete, path, nil, testToken, true); status != http.StatusOK {
		t.Fatalf("reject: %d %+v", status, data)
	}
	_, found = searchMemories(t, env, url.Values{"q": {"where does the pottery class meet"}})
	if old := resultByID(t, found, "old"); old["outdated"] != nil || old["outdated_statements"] != nil {
		t.Fatalf("a rejected link still marks: %+v", old)
	}
	if status, _, _ := env.doJSON(http.MethodGet, "/memories/old", nil, testToken, true); status != http.StatusOK {
		t.Fatalf("the memory itself was touched: %d", status)
	}
	for path, want := range map[string]int{
		"/memories/old/linksfoo":   http.StatusBadRequest,
		"/memories/old/links/1/x":  http.StatusBadRequest,
		"/memories/missing/links":  http.StatusNotFound,
		"/memories/missing/links/": http.StatusNotFound,
		"/memories/old/links/":     http.StatusOK,
	} {
		if status, _, _ := env.doJSON(http.MethodGet, path, nil, testToken, true); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
	}
}

func TestSearchExcludeReturnsReplacesOverHTTP(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	seedLedger := []map[string]any{
		{"id": "old", "title": "Ledger", "content": "ledger.port = 9100\nledger.owner = harbor crew", "occurred_at": "2026-01-10"},
		{"id": "new", "title": "Ledger move", "content": "ledger.port = 9200", "occurred_at": "2026-02-10"},
	}
	for _, body := range seedLedger {
		if status, data := postMemory(t, env, body); status != http.StatusCreated {
			t.Fatalf("seed %v: %d %+v", body["id"], status, data)
		}
	}
	for _, mode := range []string{"", "demote", "include"} {
		_, found := searchMemories(t, env, url.Values{"q": {"ledger port"}, "superseded": {mode}})
		if old := resultByID(t, found, "old"); old["outdated"] != "question" {
			t.Fatalf("mode %q: old = %+v", mode, old)
		}
		if _, has := resultByID(t, found, "new")["replaces"]; has {
			t.Fatalf("mode %q carries replaces", mode)
		}
	}
	_, found := searchMemories(t, env, url.Values{"q": {"ledger port"}, "superseded": {"exclude"}})
	if ids := resultIDList(found); len(ids) != 1 || ids[0] != "new" || found["count"] != float64(1) {
		t.Fatalf("exclude = %v, count %v", ids, found["count"])
	}
	got, _ := json.Marshal(resultByID(t, found, "new")["replaces"])
	if want := `[{"id":"old","occurred_at":"2026-01-10T00:00:00Z","outdated":"question","statements":["ledger.port = 9100"]}]`; string(got) != want {
		t.Fatalf("replaces = %s, want %s", got, want)
	}
}

func TestSearchReturnsTheCurrentMemoryInPlaceOfAReplacedOne(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	env.ollama.Close()
	for _, body := range []map[string]any{
		{"id": "old", "title": "Yard", "content": "harbor harbor crane limit is ten", "occurred_at": "2026-01-10"},
		{"id": "middle", "title": "Rule", "content": "Ask the foreman.", "occurred_at": "2026-02-10", "supersedes": []string{"old"}},
		{"id": "new", "title": "Lifts", "content": "Lifts are capped at twelve.", "occurred_at": "2026-03-10", "supersedes": []string{"middle"}},
		{"id": "weak", "title": "Walk", "content": "A long note on the yard that mentions the harbor once, near the end of it.", "occurred_at": "2026-01-05"},
	} {
		if status, data := postMemory(t, env, body); status != http.StatusCreated {
			t.Fatalf("seed %v: %d %+v", body["id"], status, data)
		}
	}
	for _, tc := range []struct {
		query, mode string
		want        []string
	}{
		{"crane", "exclude", []string{"new"}},
		{"crane", "demote", []string{"new", "old", "middle"}},
		{"harbor", "exclude", []string{"new", "weak"}},
		{"harbor", "", []string{"new", "weak", "old", "middle"}},
	} {
		status, found := searchMemories(t, env, url.Values{"q": {tc.query}, "superseded": {tc.mode}})
		if status != http.StatusOK || found["status"] != "ok" || found["count"] != float64(len(tc.want)) {
			t.Fatalf("%s %q: %d %+v", tc.query, tc.mode, status, found)
		}
		if ids := resultIDList(found); !slices.Equal(ids, tc.want) {
			t.Fatalf("%s %q: results = %v, want %v", tc.query, tc.mode, ids, tc.want)
		}
		if current := resultByID(t, found, "new"); current["superseded"] != nil || current["content"] != "Lifts are capped at twelve." {
			t.Fatalf("%s %q: new = %+v", tc.query, tc.mode, current)
		}
		if tc.mode == "exclude" {
			continue
		}
		if old := resultByID(t, found, "old"); old["superseded"] != true || old["superseded_by"] != "new" {
			t.Fatalf("%s %q: old = %+v", tc.query, tc.mode, old)
		}
	}
}
