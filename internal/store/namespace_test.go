package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestNormalizeProfileScope(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"curator", "profile:curator"},
		{"  Curator  ", "profile:curator"},
		{"profile:curator", "profile:curator"},
		{"profile:Curator", "profile:curator"},
		{"  PROFILE:Curator  ", "profile:curator"},
	}
	for _, tc := range valid {
		got, err := normalizeProfileScope(tc.in)
		if err != nil {
			t.Fatalf("normalizeProfileScope(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("normalizeProfileScope(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{"profile:", "PROFILE:", "  profile:  "}
	for _, raw := range invalid {
		_, err := normalizeProfileScope(raw)
		var valErr *ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("normalizeProfileScope(%q) err=%v, want *ValidationError", raw, err)
		}
	}
}

func TestParseScopeFilter(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		want      []string
		wantAll   bool
		wantError bool
	}{
		{name: "empty", raw: "", want: nil, wantAll: false},
		{name: "blank", raw: "   ", want: nil, wantAll: false},
		{name: "wildcard", raw: "*", want: nil, wantAll: true},
		{name: "wildcard with spaces", raw: " * ", want: nil, wantAll: true},
		{name: "single scope", raw: "team", want: []string{"team"}},
		{name: "single trimmed", raw: " profile:curator ", want: []string{"profile:curator"}},
		{name: "multi scope dedup preserves order", raw: "team, profile:curator , team, global", want: []string{"team", "profile:curator", "global"}},
		{name: "trailing comma", raw: "team,", wantError: true},
		{name: "leading comma", raw: ",team", wantError: true},
		{name: "only comma", raw: ",", wantError: true},
		{name: "blank middle segment", raw: "team, ,global", wantError: true},
		{name: "wildcard combined first", raw: "*,team", wantError: true},
		{name: "wildcard combined second", raw: "team,*", wantError: true},
		{name: "wildcard repeated", raw: "*,*", wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, all, err := parseScopeFilter(tc.raw)
			if tc.wantError {
				var valErr *ValidationError
				if !errors.As(err, &valErr) {
					t.Fatalf("parseScopeFilter(%q) err=%v, want *ValidationError", tc.raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseScopeFilter(%q) unexpected error: %v", tc.raw, err)
			}
			if all != tc.wantAll {
				t.Fatalf("parseScopeFilter(%q) all=%v, want %v", tc.raw, all, tc.wantAll)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("parseScopeFilter(%q) scopes=%v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestSearchFilterMatchesScope(t *testing.T) {
	// Precedence 1: allScopes wins over scopes and profileScope.
	fAll := searchFilter{
		allScopes:    true,
		scopes:       []string{"team"},
		profileScope: "profile:curator",
	}
	for _, sc := range []string{"team", "global", "profile:curator", "profile:operator"} {
		if !fAll.matchesScope(sc) {
			t.Fatalf("allScopes filter should match %q", sc)
		}
	}

	// Precedence 2: explicit scopes win over profileScope.
	fExplicit := searchFilter{
		scopes:       []string{"team", "profile:curator"},
		profileScope: "profile:operator",
	}
	if !fExplicit.matchesScope("team") || !fExplicit.matchesScope("profile:curator") {
		t.Fatalf("explicit scopes should match team and profile:curator")
	}
	if fExplicit.matchesScope("global") || fExplicit.matchesScope("profile:operator") {
		t.Fatalf("explicit scopes should exclude global and profile:operator")
	}

	// Precedence 3: profileScope includes shared non-profile scopes + own profile (case-insensitive), excludes other profile:* scopes.
	fProfile := searchFilter{
		profileScope: "profile:curator",
	}
	for _, wantMatch := range []string{"team", "global", "backend", "profile:curator", "profile:Curator", "PROFILE:CURATOR"} {
		if !fProfile.matchesScope(wantMatch) {
			t.Fatalf("profileScope filter should match %q", wantMatch)
		}
	}
	for _, wantExclude := range []string{"profile:operator", "profile:Operator", "profile:"} {
		if fProfile.matchesScope(wantExclude) {
			t.Fatalf("profileScope filter should exclude %q", wantExclude)
		}
	}

	// Precedence 4: empty filter matches everything.
	fEmpty := searchFilter{}
	for _, sc := range []string{"team", "global", "profile:curator", "profile:operator"} {
		if !fEmpty.matchesScope(sc) {
			t.Fatalf("empty filter should match %q", sc)
		}
	}
}

func seedNamespaceMemories(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	st.SetDedupThreshold(0)

	records := []UpsertInput{
		{
			ID:      "ns-team",
			Bucket:  "team",
			Scope:   "team",
			Title:   "Shared deploy runbook",
			Content: "Shared team deploy runbook checklist for rollout verification.",
			Tags:    []string{"runbook"},
		},
		{
			ID:      "ns-global",
			Bucket:  "team",
			Scope:   "global",
			Title:   "Global deploy convention",
			Content: "Global shared deploy convention across all repositories.",
			Tags:    []string{"runbook"},
		},
		{
			ID:      "ns-curator",
			Bucket:  "team",
			Scope:   "profile:curator",
			Title:   "Curator deploy scratch note",
			Content: "Curator private operational deploy note and scratch checklist.",
			Tags:    []string{"runbook"},
		},
		{
			ID:      "ns-curator-upper",
			Bucket:  "team",
			Scope:   "profile:Curator",
			Title:   "Curator mixed-case deploy note",
			Content: "Curator mixed-case profile deploy note for rollout.",
			Tags:    []string{"runbook"},
		},
		{
			ID:      "ns-operator",
			Bucket:  "team",
			Scope:   "profile:operator",
			Title:   "Operator private deploy note",
			Content: "Operator private operational deploy scratch note for rollout.",
			Tags:    []string{"runbook"},
		},
	}

	for _, rec := range records {
		if _, _, err := st.UpsertMemory(ctx, rec); err != nil {
			t.Fatalf("seed %s: %v", rec.ID, err)
		}
	}
}

func sortedIDsFromSearch(res SearchResponse) []string {
	ids := make([]string, 0, len(res.Results))
	for _, r := range res.Results {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

func sortedIDsFromIndex(res IndexResponse) []string {
	ids := make([]string, 0, len(res.Items))
	for _, item := range res.Items {
		ids = append(ids, item.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestNamespaceIsolationSearchAndIndex(t *testing.T) {
	ctx := context.Background()

	allIDs := []string{"ns-curator", "ns-curator-upper", "ns-global", "ns-operator", "ns-team"}
	curatorDefaultIDs := []string{"ns-curator", "ns-curator-upper", "ns-global", "ns-team"}

	modes := []struct {
		name      string
		query     string
		wantMode  string
		hybridVec bool
	}{
		{name: "recent", query: "", wantMode: "recent", hybridVec: false},
		{name: "fts5", query: "deploy", wantMode: "fts5_only", hybridVec: false},
		{name: "hybrid_fts_and_vec", query: "deploy", wantMode: "hybrid", hybridVec: true},
		// Purely semantic query with no FTS token match: verifies vecCache isolation
		// directly ensures profile:operator cannot leak via cosine similarity.
		{name: "hybrid_vector_only", query: "unmatchedsemanticphrase", wantMode: "hybrid", hybridVec: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			var emb mockEmbedder
			var st *Store
			var err error
			if mode.hybridVec {
				// Give every memory (especially profile:operator) identical high-similarity vectors.
				emb = mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
					return []float64{1, 0, 0, 0}, nil
				}}
				st, err = Open(":memory:", emb)
			} else {
				st, err = Open(":memory:", nil)
			}
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()
			seedNamespaceMemories(t, st)

			checkBoth := func(desc string, sp SearchParams, ip IndexParams, want []string) {
				t.Helper()
				sp.Query = mode.query
				sp.Bucket = "team"
				sp.Limit = 20
				sp.NoTrack = true

				sRes, err := st.Search(ctx, sp)
				if err != nil {
					t.Fatalf("%s Search error: %v", desc, err)
				}
				if sRes.Mode != mode.wantMode {
					t.Fatalf("%s Search mode=%q, want %q", desc, sRes.Mode, mode.wantMode)
				}
				gotS := sortedIDsFromSearch(sRes)
				if !slices.Equal(gotS, want) {
					t.Fatalf("%s Search IDs=%v, want %v", desc, gotS, want)
				}

				ip.Query = mode.query
				ip.Bucket = "team"
				ip.Limit = 20
				iRes, err := st.Index(ctx, ip)
				if err != nil {
					t.Fatalf("%s Index error: %v", desc, err)
				}
				if iRes.Mode != mode.wantMode {
					t.Fatalf("%s Index mode=%q, want %q", desc, iRes.Mode, mode.wantMode)
				}
				gotI := sortedIDsFromIndex(iRes)
				if !slices.Equal(gotI, want) {
					t.Fatalf("%s Index IDs=%v, want %v", desc, gotI, want)
				}
				if iRes.Total != len(want) {
					t.Fatalf("%s Index total=%d, want %d", desc, iRes.Total, len(want))
				}
			}

			// Default query from curator / profile:curator / profile:Curator excludes profile:operator.
			checkBoth("profile=curator",
				SearchParams{Profile: "curator"},
				IndexParams{Profile: "curator"},
				curatorDefaultIDs,
			)
			checkBoth("profile=profile:curator",
				SearchParams{Profile: "profile:curator"},
				IndexParams{Profile: "profile:curator"},
				curatorDefaultIDs,
			)
			checkBoth("profile=profile:Curator",
				SearchParams{Profile: "profile:Curator"},
				IndexParams{Profile: "profile:Curator"},
				curatorDefaultIDs,
			)

			// Explicit cross-scope admin queries return all namespaces even when Profile is set.
			checkBoth("AllScopes=true with profile",
				SearchParams{Profile: "curator", AllScopes: true},
				IndexParams{Profile: "curator", AllScopes: true},
				allIDs,
			)
			checkBoth("Scope=* with profile",
				SearchParams{Profile: "curator", Scope: "*"},
				IndexParams{Profile: "curator", Scope: "*"},
				allIDs,
			)

			// Explicit single and comma-separated scopes.
			checkBoth("Scope=team",
				SearchParams{Profile: "curator", Scope: "team"},
				IndexParams{Profile: "curator", Scope: "team"},
				[]string{"ns-team"},
			)
			checkBoth("Scope=profile:curator",
				SearchParams{Scope: "profile:curator"},
				IndexParams{Scope: "profile:curator"},
				[]string{"ns-curator"},
			)
			checkBoth("Scope=team,profile:curator overrides Profile=operator",
				SearchParams{Profile: "operator", Scope: "team, profile:curator, team"},
				IndexParams{Profile: "operator", Scope: "team, profile:curator, team"},
				[]string{"ns-curator", "ns-team"},
			)

			// Legacy query with no profile and no scope returns all namespaces.
			checkBoth("legacy no profile",
				SearchParams{},
				IndexParams{},
				allIDs,
			)
		})
	}
}

func TestNamespaceValidationErrors(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	badCases := []struct {
		name    string
		profile string
		scope   string
	}{
		{name: "empty profile name", profile: "profile:"},
		{name: "empty profile name upper", profile: "PROFILE:   "},
		{name: "trailing comma scope", scope: "team,"},
		{name: "leading comma scope", scope: ",team"},
		{name: "empty middle scope", scope: "team, ,global"},
		{name: "wildcard combined", scope: "*,team"},
		{name: "wildcard combined trailing", scope: "team,*"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.Search(ctx, SearchParams{
				Query:   "deploy",
				Profile: tc.profile,
				Scope:   tc.scope,
				Limit:   10,
			})
			var valErr *ValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("Search(%s) err=%v, want *ValidationError", tc.name, err)
			}

			_, err = st.Index(ctx, IndexParams{
				Query:   "deploy",
				Profile: tc.profile,
				Scope:   tc.scope,
				Limit:   10,
			})
			if !errors.As(err, &valErr) {
				t.Fatalf("Index(%s) err=%v, want *ValidationError", tc.name, err)
			}
		})
	}
}

func TestUnseenNamespaceRecallAndIdempotentAutoCreate(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1, 0, 0, 0}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	const (
		unseenProject = "project:unseen-alpha"
		unseenProfile = "profile:unseen-worker"
	)

	// Unseen namespaces report NamespaceExists=false and empty results across all read paths.
	for _, scope := range []string{unseenProject, unseenProfile} {
		exists, err := st.NamespaceExists(ctx, "team", scope)
		if err != nil || exists {
			t.Fatalf("NamespaceExists(%q) = (%v, %v), want (false, nil)", scope, exists, err)
		}

		for _, query := range []string{"", "deploy"} {
			sRes, err := st.Search(ctx, SearchParams{
				Query:   query,
				Bucket:  "team",
				Scope:   scope,
				Limit:   10,
				NoTrack: true,
			})
			if err != nil {
				t.Fatalf("Search(scope=%q, q=%q) error: %v", scope, query, err)
			}
			if sRes.Results == nil || len(sRes.Results) != 0 || sRes.Count != 0 {
				t.Fatalf("Search(scope=%q, q=%q) got %+v, want empty non-nil results", scope, query, sRes)
			}

			iRes, err := st.Index(ctx, IndexParams{
				Query:  query,
				Bucket: "team",
				Scope:  scope,
				Limit:  10,
			})
			if err != nil {
				t.Fatalf("Index(scope=%q, q=%q) error: %v", scope, query, err)
			}
			if iRes.Items == nil || len(iRes.Items) != 0 || iRes.Count != 0 || iRes.Total != 0 {
				t.Fatalf("Index(scope=%q, q=%q) got %+v, want empty non-nil items", scope, query, iRes)
			}
		}

		aRes, err := st.Analytics(ctx, AnalyticsParams{Bucket: "team", Scope: scope, Limit: 10})
		if err != nil {
			t.Fatalf("Analytics(scope=%q) error: %v", scope, err)
		}
		if aRes.TotalMemories != 0 || aRes.TotalAccesses != 0 {
			t.Fatalf("Analytics(scope=%q) got %+v, want zeros", scope, aRes)
		}

		// Read-only recall must NOT auto-create the namespace.
		existsAfterRead, err := st.NamespaceExists(ctx, "team", scope)
		if err != nil || existsAfterRead {
			t.Fatalf("NamespaceExists(%q) after read = (%v, %v), want (false, nil)", scope, existsAfterRead, err)
		}
	}

	// Profile-scoped recall on an empty DB with unseen profile returns empty list without error.
	profSearch, err := st.Search(ctx, SearchParams{
		Query:   "deploy",
		Bucket:  "team",
		Profile: "unseen-worker",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil || profSearch.Results == nil || len(profSearch.Results) != 0 {
		t.Fatalf("Search(profile=unseen-worker) got (%+v, %v), want empty list", profSearch, err)
	}

	// Malformed write scopes remain rejected with ValidationError.
	for _, badScope := range []string{"*", "a,b", "profile:", "PROFILE:   "} {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   badScope,
			Title:   "Bad scope",
			Content: "Should be rejected.",
		})
		var valErr *ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("UpsertMemory(scope=%q) err=%v, want *ValidationError", badScope, err)
		}
	}

	// Writing via Profile (with empty Scope) normalizes and auto-creates profile:<name>.
	profRec, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Profile: "Unseen-Worker",
		Title:   "Worker init",
		Content: "The deploy region is us-west-2.",
	})
	if err != nil || !created {
		t.Fatalf("UpsertMemory via Profile: created=%v err=%v", created, err)
	}
	if profRec.Scope != unseenProfile {
		t.Fatalf("UpsertMemory via Profile scope=%q, want %q", profRec.Scope, unseenProfile)
	}
	if exists, err := st.NamespaceExists(ctx, "team", unseenProfile); err != nil || !exists {
		t.Fatalf("NamespaceExists(%q) after write = (%v, %v), want (true, nil)", unseenProfile, exists, err)
	}

	// 40 concurrent goroutines racing to store into the same unseen project namespace
	// must idempotently create it once with zero errors.
	const racers = 40
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, _, err := st.UpsertMemory(ctx, UpsertInput{
				Bucket:  "team",
				Scope:   unseenProject,
				Title:   fmt.Sprintf("Race entry %d", idx),
				Content: fmt.Sprintf("Project alpha port is %d.", 9000+idx),
			})
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("concurrent namespace auto-create hit %d errors (first: %v)", len(errs), errs[0])
	}
	if exists, err := st.NamespaceExists(ctx, "team", unseenProject); err != nil || !exists {
		t.Fatalf("NamespaceExists(%q) = (%v, %v), want (true, nil)", unseenProject, exists, err)
	}

	sRes, err := st.Search(ctx, SearchParams{
		Query:   "Project alpha",
		Bucket:  "team",
		Scope:   unseenProject,
		Limit:   50,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search after concurrent auto-create: %v", err)
	}
	if sRes.Count != racers {
		t.Fatalf("Search(%q) count=%d, want %d", unseenProject, sRes.Count, racers)
	}
}
