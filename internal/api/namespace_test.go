package api

import (
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func extractIDs(t *testing.T, body map[string]any, key string) []string {
	t.Helper()
	rawList, ok := body[key].([]any)
	if !ok {
		t.Fatalf("expected %q list in body: %+v", key, body)
	}
	ids := make([]string, 0, len(rawList))
	for _, raw := range rawList {
		item := raw.(map[string]any)
		ids = append(ids, item["id"].(string))
	}
	slices.Sort(ids)
	return ids
}

func TestNamespaceIsolationHTTPAPI(t *testing.T) {
	env := newTestEnv(t, ":memory:", testToken)
	env.store.SetDedupThreshold(0)

	seeds := []map[string]any{
		{
			"id":      "http-team",
			"bucket":  "team",
			"scope":   "team",
			"title":   "Team deploy guide",
			"content": "Shared team deploy procedure for production services.",
		},
		{
			"id":      "http-global",
			"bucket":  "team",
			"scope":   "global",
			"title":   "Global deploy convention",
			"content": "Global deploy convention across engineering repos.",
		},
		{
			"id":      "http-curator",
			"bucket":  "team",
			"scope":   "profile:curator",
			"title":   "Curator deploy notes",
			"content": "Curator private deploy notes and reminders.",
		},
		{
			"id":      "http-operator",
			"bucket":  "team",
			"scope":   "profile:operator",
			"title":   "Operator deploy notes",
			"content": "Operator private deploy notes and reminders.",
		},
	}
	for _, m := range seeds {
		status, body, _ := env.doJSON(http.MethodPost, "/memories", m, testToken, true)
		if status != http.StatusCreated {
			t.Fatalf("seed %v status=%d body=%+v", m["id"], status, body)
		}
	}

	allIDs := []string{"http-curator", "http-global", "http-operator", "http-team"}
	curatorIDs := []string{"http-curator", "http-global", "http-team"}
	operatorIDs := []string{"http-global", "http-operator", "http-team"}

	endpoints := []struct {
		name      string
		basePath  string
		resultKey string
	}{
		{name: "search_recent", basePath: "/memories/search?bucket=team&limit=20", resultKey: "results"},
		{name: "search_ranked", basePath: "/memories/search?q=deploy&bucket=team&limit=20", resultKey: "results"},
		{name: "index_recent", basePath: "/memories/index?bucket=team&limit=20", resultKey: "items"},
		{name: "index_ranked", basePath: "/memories/index?q=deploy&bucket=team&limit=20", resultKey: "items"},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			check := func(desc, extraQuery string, headers map[string]string, want []string) {
				t.Helper()
				path := ep.basePath
				if extraQuery != "" {
					path += "&" + extraQuery
				}
				hdrs := map[string]string{"X-Holt-No-Track": "1"}
				for k, v := range headers {
					hdrs[k] = v
				}
				status, body, _ := env.doJSONWithHeaders(http.MethodGet, path, nil, hdrs)
				if status != http.StatusOK {
					t.Fatalf("%s GET %s status=%d body=%+v", desc, path, status, body)
				}
				got := extractIDs(t, body, ep.resultKey)
				if !slices.Equal(got, want) {
					t.Fatalf("%s got=%v, want=%v", desc, got, want)
				}
			}

			// Legacy query without profile returns all namespaces.
			check("legacy no profile", "", nil, allIDs)
			check("legacy X-Holt-Caller=mcp", "", map[string]string{"X-Holt-Caller": "mcp"}, allIDs)
			check("legacy X-Holt-Caller=cli", "", map[string]string{"X-Holt-Caller": "cli"}, allIDs)

			// Profile resolution via query param, X-Holt-Profile, and X-Holt-Caller: profile:<name>.
			check("query profile=curator", "profile=curator", nil, curatorIDs)
			check("query profile=profile:Curator", "profile="+url.QueryEscape("profile:Curator"), nil, curatorIDs)
			check("header X-Holt-Profile=curator", "", map[string]string{"X-Holt-Profile": "curator"}, curatorIDs)
			check("header X-Holt-Caller=profile:curator", "", map[string]string{"X-Holt-Caller": "profile:curator"}, curatorIDs)
			check("header X-Holt-Caller=PROFILE:Curator", "", map[string]string{"X-Holt-Caller": "PROFILE:Curator"}, curatorIDs)

			// Resolution precedence: query profile > X-Holt-Profile > X-Holt-Caller: profile:<name>.
			check("query profile overrides headers",
				"profile=operator",
				map[string]string{
					"X-Holt-Profile": "curator",
					"X-Holt-Caller":  "profile:curator",
				},
				operatorIDs,
			)
			check("X-Holt-Profile overrides X-Holt-Caller",
				"",
				map[string]string{
					"X-Holt-Profile": "operator",
					"X-Holt-Caller":  "profile:curator",
				},
				operatorIDs,
			)

			// Explicit cross-scope admin overrides return all namespaces even when profile is set.
			check("query all_scopes=true overrides profile",
				"profile=curator&all_scopes=true",
				nil,
				allIDs,
			)
			check("header X-Holt-All-Scopes=1 overrides X-Holt-Profile",
				"",
				map[string]string{
					"X-Holt-Profile":    "curator",
					"X-Holt-All-Scopes": "1",
				},
				allIDs,
			)
			check("query scope=* overrides X-Holt-Profile",
				"scope=*",
				map[string]string{"X-Holt-Profile": "curator"},
				allIDs,
			)

			// Explicit single and multi-scope filters.
			check("scope=team", "scope=team", map[string]string{"X-Holt-Profile": "curator"}, []string{"http-team"})
			check("scope=profile:curator", "scope="+url.QueryEscape("profile:curator"), nil, []string{"http-curator"})
			check("scope=team,profile:curator", "scope="+url.QueryEscape("team,profile:curator"), nil, []string{"http-curator", "http-team"})

			// Validation errors -> 400 Bad Request.
			badReqs := []struct {
				desc  string
				query string
				hdrs  map[string]string
			}{
				{desc: "invalid query profile", query: "profile=" + url.QueryEscape("profile:")},
				{desc: "invalid X-Holt-Profile", hdrs: map[string]string{"X-Holt-Profile": "profile:"}},
				{desc: "invalid X-Holt-Caller profile:", hdrs: map[string]string{"X-Holt-Caller": "profile:"}},
				{desc: "trailing comma scope", query: "scope=" + url.QueryEscape("team,")},
				{desc: "wildcard combined scope", query: "scope=" + url.QueryEscape("*,team")},
			}
			for _, bc := range badReqs {
				path := ep.basePath
				if bc.query != "" {
					path += "&" + bc.query
				}
				status, _, _ := env.doJSONWithHeaders(http.MethodGet, path, nil, bc.hdrs)
				if status != http.StatusBadRequest {
					t.Fatalf("%s (%s) status=%d, want 400", ep.name, bc.desc, status)
				}
			}
		})
	}
}

func TestUnseenNamespaceHTTPAndConcurrentWorkers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "api_concurrent.db")
	env := newTestEnv(t, dbPath, testToken)
	env.store.SetDedupThreshold(0)

	// Recalling from unseen project and profile namespaces returns HTTP 200 with empty lists.
	unseenReads := []struct {
		path string
		key  string
	}{
		{"/memories/search?bucket=team&scope=project:never-seen", "results"},
		{"/memories/search?q=deploy&bucket=team&scope=project:never-seen", "results"},
		{"/memories/search?q=deploy&bucket=team&profile=never-seen-worker", "results"},
		{"/memories/index?bucket=team&scope=profile:never-seen-worker", "items"},
		{"/memories/index?q=deploy&bucket=team&profile=never-seen-worker", "items"},
	}
	for _, tc := range unseenReads {
		status, body, _ := env.doJSONWithHeaders(http.MethodGet, tc.path, nil, nil)
		if status != http.StatusOK {
			t.Fatalf("GET %s status=%d want 200 body=%+v", tc.path, status, body)
		}
		if got := extractIDs(t, body, tc.key); len(got) != 0 {
			t.Fatalf("GET %s got %v, want empty list", tc.path, got)
		}
	}

	// Malformed write scopes return HTTP 400.
	for _, bad := range []map[string]any{
		{"bucket": "team", "scope": "*", "title": "Bad", "content": "Wildcard scope"},
		{"bucket": "team", "scope": "a,b", "title": "Bad", "content": "Comma scope"},
		{"bucket": "team", "scope": "profile:", "title": "Bad", "content": "Empty profile"},
		{"bucket": "team", "profile": "profile:", "title": "Bad", "content": "Empty profile field"},
	} {
		status, _, _ := env.doJSON(http.MethodPost, "/memories", bad, testToken, true)
		if status != http.StatusBadRequest {
			t.Fatalf("POST /memories(%+v) status=%d, want 400", bad, status)
		}
	}

	// POST /memories with profile field auto-creates profile:<name> namespace.
	status, created, _ := env.doJSON(http.MethodPost, "/memories", map[string]any{
		"bucket":  "team",
		"profile": "New-Agent",
		"title":   "Profile init",
		"content": "Auto-created profile namespace via API.",
	}, testToken, true)
	if status != http.StatusCreated || created["scope"] != "profile:new-agent" {
		t.Fatalf("POST /memories with profile got status=%d body=%+v", status, created)
	}

	// 40 parallel HTTP workers doing mixed unseen-namespace recall + auto-create writes + recall.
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

			workerScope := fmt.Sprintf("profile:http-worker-%02d", workerID)
			// 1. Recall from unseen worker namespace -> 200 empty.
			st, body, _ := env.doJSONWithHeaders(
				http.MethodGet,
				"/memories/search?q=checklist&bucket=team&scope="+url.QueryEscape(workerScope),
				nil,
				nil,
			)
			if st != http.StatusOK {
				recordErr(fmt.Errorf("worker %d unseen search status=%d body=%+v", workerID, st, body))
				return
			}

			// 2. Store into unseen worker namespace + shared race namespace.
			for _, sc := range []string{workerScope, "project:http-race"} {
				st, body, _ = env.doJSON(http.MethodPost, "/memories", map[string]any{
					"bucket":  "team",
					"scope":   sc,
					"title":   fmt.Sprintf("HTTP worker %d %s", workerID, sc),
					"content": fmt.Sprintf("Deploy checklist for worker %d in %s.", workerID, sc),
				}, testToken, true)
				if st != http.StatusCreated {
					recordErr(fmt.Errorf("worker %d upsert %s status=%d body=%+v", workerID, sc, st, body))
					return
				}
			}

			// 3. Recall newly stored memory.
			st, body, _ = env.doJSONWithHeaders(
				http.MethodGet,
				"/memories/search?q=checklist&bucket=team&scope="+url.QueryEscape(workerScope),
				nil,
				nil,
			)
			if st != http.StatusOK || body["count"] != float64(1) {
				recordErr(fmt.Errorf("worker %d recall status=%d body=%+v", workerID, st, body))
			}
		}(w)
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("40-worker HTTP test hit %d errors (first: %v)", len(errs), errs[0])
	}
}
