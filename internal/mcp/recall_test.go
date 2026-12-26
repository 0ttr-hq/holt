package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

func strp(s string) *string { return &s }

func decodeResult(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	if isToolError(res) {
		t.Fatalf("tool error: %s", resultText(t, res))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func notesOf(v any) []string {
	var out []string
	items, _ := v.([]any)
	for _, n := range items {
		out = append(out, n.(string))
	}
	return out
}

func toolProps(t *testing.T, name string) map[string]any {
	t.Helper()
	for _, tool := range Tools() {
		if tool.Name == name {
			return tool.InputSchema["properties"].(map[string]any)
		}
	}
	t.Fatalf("tool %s not found", name)
	return nil
}

func TestNewArgumentsAreInSchemas(t *testing.T) {
	for tool, props := range map[string][]string{
		"memory_search":  {"max_tokens", "superseded", "abstain"},
		"memory_add":     {"occurred_at", "authority", "supersedes"},
		"memory_history": {"id", "limit"},
	} {
		got := toolProps(t, tool)
		for _, p := range props {
			if _, ok := got[p]; !ok {
				t.Errorf("%s schema lacks %s", tool, p)
			}
		}
	}
}

func TestSearchAbstainOutput(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{Bucket: "team", Scope: "ops", Title: "Relay hosts", Content: "The relay runs on db-01.example.internal."})

	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "relay on db-02.example.internal"}))
	if out["status"] != "weak" || len(out["results"].([]any)) != 1 {
		t.Fatalf("default = %+v", out)
	}
	notes := notesOf(out["notes"])
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "WEAK EVIDENCE: no stored memory strongly matches this query") {
		t.Fatalf("notes = %v", notes)
	}

	out = decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "relay on db-02.example.internal", "abstain": "strict"}))
	if out["status"] != "abstain" {
		t.Fatalf("status = %v", out["status"])
	}
	notes = notesOf(out["notes"])
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "ABSTAIN: no supporting memories") || !strings.Contains(notes[0], "db-02.example.internal") {
		t.Fatalf("notes = %v", notes)
	}

	out = decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "relay on db-02.example.internal", "abstain": "off"}))
	if out["status"] != "ok" || out["notes"] != nil || len(out["results"].([]any)) != 1 {
		t.Fatalf("abstain off = %+v", out)
	}
}

func TestSearchConflictOutput(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{ID: "east", Bucket: "team", Scope: "ops", Title: "Relay capacity", Content: "relay.limit = 40", OccurredAt: strp("2026-01-05")})
	env.seed(store.UpsertInput{ID: "west", Bucket: "team", Scope: "ops", Title: "Budget sheet", Content: "relay.limit = 60", OccurredAt: strp("2026-01-05")})

	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "capacity"}))
	if out["status"] != "conflict" {
		t.Fatalf("status = %v", out["status"])
	}
	text := strings.Join(notesOf(out["notes"]), "\n")
	for _, want := range []string{"CONFLICT", "relay.limit", "\"40\" (memory east)", "\"60\" (memory west)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("notes lack %q:\n%s", want, text)
		}
	}
}

func TestSearchSupersededOutput(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{ID: "old", Bucket: "team", Scope: "ops", Title: "Atlas scaling scaling", Content: "atlas.replicas = 3", OccurredAt: strp("2026-01-01")})
	env.seed(store.UpsertInput{ID: "mixed", Bucket: "team", Scope: "ops", Title: "Atlas notes", Content: "atlas.replicas = 4\natlas.owner = harbor crew", OccurredAt: strp("2026-01-15")})
	env.seed(store.UpsertInput{ID: "new", Bucket: "team", Scope: "ops", Title: "Capacity change", Content: "atlas.replicas = 9", OccurredAt: strp("2026-02-01")})

	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "scaling"}))
	if out["notes"] != nil {
		t.Fatalf("plain superseded results must not add top-level notes: %v", out["notes"])
	}
	byID := map[string]map[string]any{}
	for _, r := range out["results"].([]any) {
		item := r.(map[string]any)
		byID[item["id"].(string)] = item
	}
	if got := notesOf(byID["old"]["notes"]); len(got) < 1 || got[0] != "SUPERSEDED by memory new" {
		t.Fatalf("old notes = %v", got)
	}
	if byID["new"]["notes"] != nil {
		t.Fatalf("current memory marked: %v", byID["new"]["notes"])
	}

	out = decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "harbor crew"}))
	var mixed map[string]any
	for _, r := range out["results"].([]any) {
		if item := r.(map[string]any); item["id"] == "mixed" {
			mixed = item
		}
	}
	got := notesOf(mixed["notes"])
	if len(got) != 1 || got[0] != "STALE CLAIM \"atlas.replicas\" = \"4\"; current value is \"9\" (memory new)" {
		t.Fatalf("mixed notes = %v", got)
	}

	out = decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "scaling", "superseded": "exclude"}))
	for _, r := range out["results"].([]any) {
		if r.(map[string]any)["id"] == "old" {
			t.Fatalf("exclude returned old")
		}
	}
}

func TestSearchMaxTokensForwarded(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	for _, id := range []string{"a", "b", "c"} {
		env.seed(store.UpsertInput{ID: id, Bucket: "team", Scope: "ops", Title: "Entry " + id, Content: strings.Repeat("harbor ", 60) + id})
	}
	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "harbor", "max_tokens": 230}))
	if got := len(out["results"].([]any)); got != 2 {
		t.Fatalf("results = %d, want 2", got)
	}
	if out["estimated_tokens"].(float64) > 230 {
		t.Fatalf("estimated_tokens = %v", out["estimated_tokens"])
	}
}

func TestSearchNewArgumentValidation(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"query": "x", "max_tokens": 0}, "max_tokens must be a positive integer"},
		{map[string]any{"query": "x", "superseded": "hide"}, "superseded must be one of"},
		{map[string]any{"query": "x", "abstain": "always"}, "abstain must be one of"},
		{map[string]any{"query": "x", "abstain": "auto"}, "abstain must be one of"},
	} {
		res := env.callTool(srv, "memory_search", tc.args)
		if !isToolError(res) || !strings.Contains(resultText(t, res), tc.want) {
			t.Fatalf("args %v: %v", tc.args, res)
		}
	}
}

func TestMemoryAddNewArguments(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer(func(c *Config) { c.AllowWrite = true })
	env.seed(store.UpsertInput{ID: "v1", Bucket: "team", Scope: "ops", Title: "Deploy runbook", Content: "Run the deploy script by hand."})

	added := decodeResult(t, env.callTool(srv, "memory_add", map[string]any{
		"id": "v2", "bucket": "team", "scope": "ops", "title": "Deploy runbook",
		"content":     "Deployments run through the pipeline.",
		"occurred_at": "2026-03-01", "authority": "system", "supersedes": []string{"v1"},
	}))
	if added["id"] != "v2" {
		t.Fatalf("added = %+v", added)
	}
	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "deploy runbook"}))
	results := out["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["id"] != "v2" {
		t.Fatalf("results = %+v", results)
	}
	top := results[0].(map[string]any)
	if top["authority"] != "system" || !strings.HasPrefix(top["occurred_at"].(string), "2026-03-01") {
		t.Fatalf("top = %+v", top)
	}
	if got := notesOf(results[1].(map[string]any)["notes"]); len(got) != 1 || got[0] != "SUPERSEDED by memory v2" {
		t.Fatalf("v1 notes = %v", got)
	}

	for _, tc := range []struct {
		field string
		value any
		want  string
	}{
		{"occurred_at", "last tuesday", "occurred_at must be RFC3339"},
		{"authority", "admin", "authority must be one of"},
		{"supersedes", []string{"v2", " "}, "supersedes must contain non-empty"},
	} {
		args := map[string]any{"bucket": "team", "title": "T", "content": "C", tc.field: tc.value}
		res := env.callTool(srv, "memory_add", args)
		text := resultText(t, res)
		if !isToolError(res) || !strings.Contains(text, "service returned 400") || !strings.Contains(text, tc.want) {
			t.Fatalf("%s: %v", tc.field, text)
		}
	}
}

func TestMemoryHistoryTool(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{ID: "policy", Bucket: "team", Scope: "ops", Title: "Retention", Content: "Logs are kept for 30 days."})
	env.seed(store.UpsertInput{ID: "policy", Bucket: "team", Scope: "ops", Title: "Retention", Content: "Logs are kept for 90 days."})

	out := decodeResult(t, env.callTool(srv, "memory_history", map[string]any{"id": "policy"}))
	if out["memory_id"] != "policy" || out["count"] != float64(1) {
		t.Fatalf("history = %+v", out)
	}
	rev := out["revisions"].([]any)[0].(map[string]any)
	if rev["reason"] != "overwrite" || !strings.Contains(rev["content"].(string), "30 days") {
		t.Fatalf("revision = %+v", rev)
	}
	decodeResult(t, env.callTool(srv, "memory_history", map[string]any{"id": "policy", "limit": 5}))

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "id is required"},
		{map[string]any{"id": "policy", "limit": 0}, "limit must be between 1 and 500"},
		{map[string]any{"id": "missing"}, "service returned 404"},
	} {
		res := env.callTool(srv, "memory_history", tc.args)
		if !isToolError(res) || !strings.Contains(resultText(t, res), tc.want) {
			t.Fatalf("args %v: %v", tc.args, resultText(t, res))
		}
	}
}

func TestSearchOutdatedStatementOutput(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{ID: "old", Bucket: "team", Scope: "ops", Title: "Pottery", OccurredAt: strp("2026-01-10"),
		Content: "Pottery class meets in the annex on Wednesdays. Bring your own apron."})
	env.seed(store.UpsertInput{ID: "new", Bucket: "team", Scope: "ops", Title: "Pottery room", OccurredAt: strp("2026-02-10"),
		Content: "The pottery class now meets in the main hall."})
	notesFor := func(query, id string) string {
		out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": query}))
		for _, r := range out["results"].([]any) {
			if item := r.(map[string]any); item["id"] == id {
				return strings.Join(notesOf(item["notes"]), "\n")
			}
		}
		t.Fatalf("%s missing for %q", id, query)
		return ""
	}
	if got := notesFor("where does the pottery class meet", "old"); got != "" {
		t.Fatalf("notes before any link: %s", got)
	}
	if _, err := env.store.AddStatementLink(context.Background(), store.LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"}); err != nil {
		t.Fatal(err)
	}

	got := notesFor("where does the pottery class meet", "old")
	for _, want := range []string{"OUTDATED FOR THIS QUESTION: memory new replaces",
		"OUTDATED STATEMENT \"Pottery class meets in the annex\": replaced by \"pottery class now meets in the main hall\" (memory new, 2026-02-10)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("notes lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "SUPERSEDED") {
		t.Fatalf("a partly outdated memory is called superseded:\n%s", got)
	}
	got = notesFor("should I bring an apron to pottery class", "old")
	if strings.Contains(got, "OUTDATED FOR THIS QUESTION") || !strings.Contains(got, "OUTDATED STATEMENT") {
		t.Fatalf("notes for a question about the part that holds:\n%s", got)
	}
	if got := notesFor("where does the pottery class meet", "new"); got != "" {
		t.Fatalf("the current memory carries notes: %s", got)
	}
}

func TestSearchStatementConflictOutput(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	env.seed(store.UpsertInput{ID: "a", Bucket: "team", Scope: "ops", Title: "Choir", OccurredAt: strp("2026-04-02"), Content: "Choir rehearsal starts at seven."})
	env.seed(store.UpsertInput{ID: "b", Bucket: "team", Scope: "ops", Title: "Choir times", OccurredAt: strp("2026-04-02"), Content: "Choir rehearsal starts at half past six."})
	if _, err := env.store.AddStatementLink(context.Background(), store.LinkInput{EarlierID: "a", LaterID: "b",
		EarlierQuote: "Choir rehearsal starts at seven", LaterQuote: "Choir rehearsal starts at half past six"}); err != nil {
		t.Fatal(err)
	}
	out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": "when does choir rehearsal start"}))
	text := strings.Join(notesOf(out["notes"]), "\n")
	for _, want := range []string{"CONFLICT between statements:", "\"Choir rehearsal starts at seven\" (memory a)", "(memory b)"} {
		if out["status"] != "conflict" || !strings.Contains(text, want) {
			t.Fatalf("status %v, notes lack %q:\n%s", out["status"], want, text)
		}
	}
}

func TestSearchExcludeNamesLeftOutMemories(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	add := func(id, title, on, content string) {
		in := store.UpsertInput{ID: id, Bucket: "team", Scope: "ops", Title: title, Content: content}
		if on != "" {
			in.OccurredAt = strp(on)
		}
		env.seed(in)
	}
	add("old", "Pottery", "2026-01-10", "Pottery class meets in the annex on Wednesdays. Bring your own apron.")
	add("flyer", "Pottery flyer", "2026-01-12", "Pottery class is in the annex.")
	add("new", "Pottery room", "2026-02-10", "The pottery class now meets in the main hall, by the \"blue\" door.")
	add("later", "Pottery fees", "2026-03-10", "Pottery class fees are paid by card.")
	add("ledger", "Ledger", "", "ledger.port = 9100\nledger.owner = harbor crew")
	add("moved", "Ledger move", "2099-02-10", "ledger.port = 9200")
	for _, l := range [][4]string{
		{"old", "new", "Pottery class meets in the annex", "pottery class now meets in the main hall"},
		{"flyer", "new", "Pottery class is in the annex", "pottery class now meets in the main hall"},
		{"new", "later", "by the \"blue\" door", "fees are paid by card"},
	} {
		out, err := env.store.AddStatementLink(context.Background(), store.LinkInput{EarlierID: l[0], LaterID: l[1], EarlierQuote: l[2], LaterQuote: l[3]})
		if err != nil || out.Link.State != store.LinkActive {
			t.Fatalf("link %v: %+v %v", l, out, err)
		}
	}
	run := func(query, mode string) map[string]any {
		return decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": query, "superseded": mode}))
	}
	byID := func(out map[string]any) map[string]map[string]any {
		found := make(map[string]map[string]any)
		for _, r := range out["results"].([]any) {
			item := r.(map[string]any)
			found[item["id"].(string)] = item
		}
		return found
	}

	const query = "is the pottery class in the annex"
	demoted, excluded := byID(run(query, "demote")), byID(run(query, "exclude"))
	notes := notesOf(excluded["new"]["notes"])
	if len(notes) != 3 || !strings.HasPrefix(notes[0], "OUTDATED STATEMENT ") {
		t.Fatalf("notes = %q, want the result's own note, then 2 more", notes)
	}
	want := []string{
		`REPLACES memory flyer (2026-01-12), left out because every statement of it is replaced. It said: "Pottery class is in the annex"`,
		`REPLACES memory old (2026-01-10), left out as outdated for this question; its other statements may still hold. It said: "Pottery class meets in the annex"`,
	}
	if got := slices.Sorted(slices.Values(notes[1:])); !slices.Equal(got, want) {
		t.Fatalf("notes = %q, want %q", got, want)
	}

	got := notesOf(byID(run("ledger port", "exclude"))["moved"]["notes"])
	if want := []string{`REPLACES memory ledger, left out as outdated for this question; its other statements may still hold. It said: "ledger.port = 9100"`}; !slices.Equal(got, want) {
		t.Fatalf("undated note = %q, want %q", got, want)
	}

	for _, gone := range []string{"old", "flyer"} {
		if demoted[gone] == nil || excluded[gone] != nil {
			t.Fatalf("%s: demote %v, exclude %v", gone, demoted[gone], excluded[gone])
		}
		delete(demoted, gone)
	}
	for _, r := range excluded {
		delete(r, "replaces")
		kept := slices.DeleteFunc(notesOf(r["notes"]), func(n string) bool { return strings.HasPrefix(n, "REPLACES memory ") })
		delete(r, "notes")
		if len(kept) > 0 {
			items := make([]any, len(kept))
			for i, n := range kept {
				items[i] = n
			}
			r["notes"] = items
		}
	}
	if !reflect.DeepEqual(excluded, demoted) {
		t.Fatalf("stripped exclude = %v\nwant %v", excluded, demoted)
	}
}

func TestSearchToolReturnsTheCurrentMemoryInPlaceOfAReplacedOne(t *testing.T) {
	env := newMCPTestEnv(t)
	srv := env.newServer()
	add := func(id, on, content string, supersedes ...string) {
		env.seed(store.UpsertInput{ID: id, Bucket: "team", Scope: "ops", Title: id, Content: content, OccurredAt: strp(on), Supersedes: supersedes})
	}
	add("old", "2026-01-10", "harbor harbor crane limit is ten")
	add("middle", "2026-02-10", "Ask the foreman.", "old")
	add("new", "2026-03-10", "Lifts are capped at twelve.", "middle")
	add("weak", "2026-01-05", "A long note on the yard that mentions the harbor once, near the end of it.")

	for _, tc := range []struct {
		query, mode string
		want        []string
	}{
		{"crane", "exclude", []string{"new"}},
		{"crane", "demote", []string{"new", "old", "middle"}},
		{"harbor", "exclude", []string{"new", "weak"}},
		{"harbor", "demote", []string{"new", "weak", "old", "middle"}},
	} {
		out := decodeResult(t, env.callTool(srv, "memory_search", map[string]any{"query": tc.query, "superseded": tc.mode}))
		var ids []string
		for _, r := range out["results"].([]any) {
			item := r.(map[string]any)
			ids = append(ids, item["id"].(string))
			switch item["id"] {
			case "new":
				if item["superseded"] != nil || item["notes"] != nil {
					t.Fatalf("%s %s: new = %+v", tc.query, tc.mode, item)
				}
			case "old":
				if item["superseded"] != true || item["superseded_by"] != "new" || !slices.Equal(notesOf(item["notes"]), []string{"SUPERSEDED by memory new"}) {
					t.Fatalf("%s %s: old = %+v", tc.query, tc.mode, item)
				}
			}
		}
		if out["status"] != "ok" || !slices.Equal(ids, tc.want) {
			t.Fatalf("%s %s: status %v, results = %v, want %v", tc.query, tc.mode, out["status"], ids, tc.want)
		}
	}
}
