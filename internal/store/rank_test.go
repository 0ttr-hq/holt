package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/extract"
)

func TestPlainSearchKeepsFTSOrder(t *testing.T) {
	st := openTest(t, nil)
	for i := range 12 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("m%02d", i), Title: "entry",
			Content: strings.Repeat("harbor ", i%4+1) + strings.Repeat("filler ", i)})
	}
	want, err := queryIDs(context.Background(), st.DB(), `SELECT m.id FROM memories_fts
		JOIN memories m ON m.id = memories_fts.memory_id
		WHERE memories_fts MATCH 'harbor OR filler' ORDER BY bm25(memories_fts), m.updated_at DESC, m.id`)
	if err != nil {
		t.Fatal(err)
	}
	res := search(t, st, SearchParams{Query: "harbor filler", Limit: 20})
	wantIDs(t, res, want...)
	if !slices.Equal(res.Arms, []string{"fts"}) || res.Status != "ok" || res.Results[0].Score != 1 {
		t.Fatalf("arms %v, status %q, top score %v", res.Arms, res.Status, res.Results[0].Score)
	}

	raw, err := json.Marshal(res.Results[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"occurred_at", "authority", "superseded", "stale_claims"} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("plain result gained field %q: %s", field, raw)
		}
	}
}

func seedStale(t *testing.T) *Store {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Title: "Atlas scaling scaling", Content: "atlas.replicas = 3", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "mixed", Title: "Atlas scaling",
		Content: "atlas.replicas = 4\natlas.owner = harbor crew", OccurredAt: strPtr("2026-01-15")})
	put(t, st, UpsertInput{ID: "new", Title: "Capacity change", Content: "atlas.replicas = 9", OccurredAt: strPtr("2026-02-01")})
	return st
}

func TestStaleClaimIsReportedOnReturnedMemory(t *testing.T) {
	st := seedStale(t)
	res := search(t, st, SearchParams{Query: "harbor crew", Limit: 1})
	wantIDs(t, res, "mixed", "new")
	mixed := result(t, res, "mixed")
	want := []StaleClaim{{Slot: "atlas.replicas", Value: "4", CurrentValue: "9", SupersededBy: "new"}}
	if mixed.Superseded || !slices.Equal(mixed.StaleClaims, want) {
		t.Fatalf("mixed = superseded %v, stale %+v", mixed.Superseded, mixed.StaleClaims)
	}
}

func TestSupersededModes(t *testing.T) {
	st := seedStale(t)
	demoted := search(t, st, SearchParams{Query: "scaling"})
	wantIDs(t, demoted, "mixed", "new", "old")
	if old := result(t, demoted, "old"); !old.Superseded || old.SupersededBy != "new" {
		t.Fatalf("old = %+v", old)
	}
	wantIDs(t, search(t, st, SearchParams{Query: "scaling", Superseded: "exclude"}), "mixed", "new")
	if got := resultIDs(search(t, st, SearchParams{Query: "scaling", Superseded: "include"})); got[0] != "old" {
		t.Fatalf("include should rank normally, got %v", got)
	}
	if got := resultIDs(search(t, st, SearchParams{Superseded: "exclude"})); slices.Contains(got, "old") || len(got) != 2 {
		t.Fatalf("recent listing with exclude = %v", got)
	}
	put(t, st, UpsertInput{ID: "late", Content: "atlas.replicas = 2", OccurredAt: strPtr("2025-12-01")})
	if _, err := st.DB().Exec("UPDATE memories SET updated_at = '2099-01-01T00:00:00Z' WHERE id = 'late'"); err != nil {
		t.Fatal(err)
	}
	if got := resultIDs(search(t, st, SearchParams{})); slices.Contains(got[:2], "late") || slices.Contains(got[:2], "old") {
		t.Fatalf("recent listing should end with superseded memories, got %v", got)
	}
	var invalid *ValidationError
	if _, err := st.Search(context.Background(), SearchParams{Query: "x", Superseded: "hide"}); !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want ValidationError", err)
	}
}

func TestAbstention(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "relay", Title: "Relay hosts", Content: "The relay runs on db-01.example.internal."})
	put(t, st, UpsertInput{ID: "lapsed", Content: "Ticket OPS-77 is open.", ExpiresAt: strPtr("2020-01-01T00:00:00Z")})
	put(t, st, UpsertInput{ID: "mine", Bucket: "personal", Content: "Ticket OPS-88 is open."})

	for _, tc := range []struct {
		name   string
		params SearchParams
		status string
		term   string
	}{
		{"unknown identifier", SearchParams{Query: "which relay hosts run on db-02.example.internal"}, "weak", "db-02.example.internal"},
		{"expired memory does not count", SearchParams{Query: "relay ticket OPS-77"}, "weak", "ops-77"},
		{"other bucket does not count", SearchParams{Query: "relay ticket OPS-88", Bucket: "team"}, "weak", "ops-88"},
		{"explicit signal", SearchParams{Query: "which relay hosts run on db-02.example.internal", Abstain: "signal"}, "weak", "db-02.example.internal"},
		{"strict unknown identifier", SearchParams{Query: "which relay hosts run on db-02.example.internal", Abstain: "strict"}, "abstain", "db-02.example.internal"},
		{"strict expired memory", SearchParams{Query: "relay ticket OPS-77", Abstain: "strict"}, "abstain", "ops-77"},
		{"strict other bucket", SearchParams{Query: "relay ticket OPS-88", Bucket: "team", Abstain: "strict"}, "abstain", "ops-88"},
		{"nothing matches", SearchParams{Query: "zebra"}, "abstain", ""},
		{"strict nothing matches", SearchParams{Query: "zebra", Abstain: "strict"}, "abstain", ""},
		{"off", SearchParams{Query: "relay hosts on db-02.example.internal", Abstain: "off"}, "ok", ""},
		{"off with no match", SearchParams{Query: "zebra", Abstain: "off"}, "ok", ""},
		{"empty query", SearchParams{}, "ok", ""},
		{"known terms", SearchParams{Query: "what runs on db-01.example.internal"}, "ok", ""},
		{"dates are not lookups", SearchParams{Query: "relay changes on 2026-03-05", Now: fixedNow}, "ok", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := search(t, st, tc.params)
			if res.Status != tc.status || !strings.Contains(res.Reason, tc.term) {
				t.Fatalf("status %q reason %q, want %q naming %q", res.Status, res.Reason, tc.status, tc.term)
			}
			if tc.status == "abstain" && (res.Results == nil || res.Count != 0 || res.EstimatedTokens != 0 || res.Reason == "") {
				t.Fatalf("abstain response = %+v", res)
			}
			if tc.status == "weak" && (res.Count == 0 || len(res.Results) != res.Count || res.EstimatedTokens == 0 || res.Reason == "") {
				t.Fatalf("weak response = %+v", res)
			}
		})
	}

	var invalid *ValidationError
	if _, err := st.Search(context.Background(), SearchParams{Query: "relay", Abstain: "auto"}); !errors.As(err, &invalid) {
		t.Fatalf("auto err = %v, want ValidationError", err)
	}

	idx, err := st.Index(context.Background(), IndexParams{Query: "relay db-02.example.internal", Limit: 5})
	if err != nil || idx.Count == 0 {
		t.Fatalf("Index must not abstain: %+v, %v", idx, err)
	}
}

func TestUnrelatedMemoryNeverCausesAbstention(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "relay", Content: "The relay runs on db-01.example.internal and Atlas reads from it."})
	query := "does Atlas read from db-01.example.internal"
	for i := range 25 {
		if res := search(t, st, SearchParams{Query: query}); res.Status != "ok" || res.Results[0].ID != "relay" {
			t.Fatalf("after %d unrelated memories: status %q results %v", i, res.Status, resultIDs(res))
		}
		put(t, st, UpsertInput{ID: fmt.Sprintf("noise-%d", i), Content: fmt.Sprintf("Lunch menu item %d is soup.", i)})
	}
}

func TestGraphArmReachesLinkedMemories(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "symptom", Title: "Checkout failures", Content: "Orders were failing. Caused by the certificate lapse."})
	put(t, st, UpsertInput{ID: "cause", Title: "Certificate lapse", Content: "Nobody renewed it.", Tags: []string{"tls"}})
	put(t, st, UpsertInput{ID: "sibling", Title: "Renewal calendar", Content: "Reminders go out monthly.", Tags: []string{"tls"}})
	put(t, st, UpsertInput{ID: "unrelated", Title: "Lunch", Content: "Soup."})

	res := search(t, st, SearchParams{Query: "orders"})
	wantIDs(t, res, "symptom", "cause")
	if !slices.Equal(res.Arms, []string{"fts", "graph"}) {
		t.Fatalf("arms = %v", res.Arms)
	}
	wantIDs(t, search(t, st, SearchParams{Query: "nobody renewed"}), "cause", "symptom", "sibling")
}

func TestGraphArmMatchesQueryEntities(t *testing.T) {
	st := openTest(t, func(text string) []float64 { return []float64{0, 0} })
	put(t, st, UpsertInput{ID: "owner", Title: "Ownership", Content: "The team behind Borealis is on call."})
	if err := st.AddClaims(context.Background(), "owner", nil, "llm"); err != nil {
		t.Fatal(err)
	}
	res := search(t, st, SearchParams{Query: "who owns borealis"})
	if !slices.Contains(res.Arms, "graph") || res.Results[0].ID != "owner" {
		t.Fatalf("arms %v results %v", res.Arms, resultIDs(res))
	}
}

func TestCausalReferenceFindsTitleAmongManyMentions(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "cause", Title: "Queue rewrite", Content: "The relay queue moved to a ring buffer."})
	for i := range refCandidateLimit + 10 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("chatter-%03d", i), Title: fmt.Sprintf("Standup %d", i),
			Content: "We talked about the queue rewrite again."})
	}
	put(t, st, UpsertInput{ID: "incident", Title: "Relay outage", Content: "Outage caused by the queue rewrite."})
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'incident' AND dst_memory_id = 'cause'"); n != 1 {
		t.Fatal("reference did not resolve to the memory titled by it")
	}

	put(t, st, UpsertInput{ID: "fix", Title: "Cache stampedes", Content: "Jittered expiry."})
	put(t, st, UpsertInput{ID: "mention", Title: "Notes", Content: "A cache stampede is bad."})
	put(t, st, UpsertInput{ID: "checkout", Title: "Checkout", Content: "Slow checkout caused by a cache stampede."})
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'checkout' AND dst_memory_id = 'fix'"); n != 1 {
		t.Fatal("a title spelled differently lost to an exact mention in content")
	}
}

func TestCausalEdgesResolveInEitherWriteOrder(t *testing.T) {
	effect := UpsertInput{ID: "effect", Title: "Slow queries", Content: "Latency rose because of index bloat."}
	cause := UpsertInput{ID: "cause", Title: "Index bloat", Content: "Vacuum was disabled."}
	for _, order := range [][]UpsertInput{{effect, cause}, {cause, effect}} {
		st := openTest(t, nil)
		for _, in := range order {
			put(t, st, in)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM causal_edges
			WHERE src_memory_id = 'effect' AND dst_memory_id = 'cause' AND relation = 'causes'`); n != 1 {
			t.Fatalf("writing %s first left no edge", order[0].ID)
		}
	}
}

func TestTemporalArm(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "feb", Title: "Rollout", Content: "Phase one shipped.", OccurredAt: strPtr("2026-02-10")})
	put(t, st, UpsertInput{ID: "mar", Title: "Freeze", Content: "Changes paused.", OccurredAt: strPtr("2026-03-12")})
	put(t, st, UpsertInput{ID: "jan", Title: "Kickoff", Content: "Work began.", OccurredAt: strPtr("2026-01-10")})

	res := search(t, st, SearchParams{Query: "what happened last month", Now: fixedNow})
	wantIDs(t, res, "feb")
	if !slices.Equal(res.Arms, []string{"temporal"}) || result(t, res, "feb").OccurredAt != "2026-02-10T00:00:00Z" {
		t.Fatalf("arms %v, result %+v", res.Arms, res.Results[0])
	}
	wantIDs(t, search(t, st, SearchParams{Query: "events in January 2026", Now: fixedNow}), "jan")
}

func TestSalienceArm(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "rule", Title: "Deploys", Content: "Never deploy on release day. Do not skip the drain.", Tags: []string{"policy"}})
	put(t, st, UpsertInput{ID: "plain", Title: "Deploys", Content: "Deploys take ten minutes."})
	res := search(t, st, SearchParams{Query: "anything dangerous to watch for"})
	wantIDs(t, res, "rule")
	if !slices.Equal(res.Arms, []string{"salience"}) {
		t.Fatalf("arms = %v", res.Arms)
	}
}

func TestCausalChainIsChronological(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "z-fix", Title: "Pool resize", Content: "The limit was lifted.", OccurredAt: strPtr("2026-02-03")})
	put(t, st, UpsertInput{ID: "m-outage", Title: "Checkout outage", OccurredAt: strPtr("2026-02-02"),
		Content: "Checkout went down. Caused by connection exhaustion. Fixed by the pool resize."})
	put(t, st, UpsertInput{ID: "a-root", Title: "Connection exhaustion", Content: "Clients leaked sockets.", OccurredAt: strPtr("2026-02-01")})

	res := search(t, st, SearchParams{Query: "why did checkout go down", Limit: 1})
	want := []CausalLink{
		{"a-root", "Connection exhaustion", "causes"},
		{"m-outage", "Checkout outage", ""},
		{"z-fix", "Pool resize", "fixed_by"},
	}
	if !slices.Equal(res.CausalChain, want) {
		t.Fatalf("chain = %+v, want %+v", res.CausalChain, want)
	}
	for _, link := range want {
		result(t, res, link.ID)
	}
	if res := search(t, st, SearchParams{Query: "checkout"}); res.CausalChain != nil {
		t.Fatalf("chain returned without causal intent: %+v", res.CausalChain)
	}
}

func TestCausalChainIsBounded(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	for i := range 8 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("n%d", i), Title: fmt.Sprintf("Step %d", i), Content: "harbor"})
		if i > 0 {
			if err := st.AddCausalEdge(ctx, fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", i-1), "causes", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res := search(t, st, SearchParams{Query: "trace harbor"}); len(res.CausalChain) != 4 {
		t.Fatalf("chain length = %d, want 4", len(res.CausalChain))
	}
}

func TestAddCausalEdgeValidation(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "One."})
	put(t, st, UpsertInput{ID: "b", Bucket: "personal", Content: "Two."})
	var invalid *ValidationError
	if err := st.AddCausalEdge(ctx, "a", "b", "causes", ""); !errors.As(err, &invalid) {
		t.Fatalf("cross-bucket err = %v", err)
	}
	if err := st.AddCausalEdge(ctx, "a", "b", "likes", ""); !errors.As(err, &invalid) {
		t.Fatalf("relation err = %v", err)
	}
	if err := st.AddCausalEdge(ctx, "a", "missing", "causes", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	put(t, st, UpsertInput{ID: "c", Content: "Three."})
	if err := st.AddCausalEdge(ctx, "c", "a", "supersedes", "CALLER"); err != nil {
		t.Fatal(err)
	}
	if got := supersededBy(t, st, "a"); got != "" {
		t.Fatalf("informational edge superseded a memory by %q", got)
	}
}

func TestTokenBudget(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "head", Title: "harbor harbor harbor", Content: strings.Repeat("harbor ", 60), OccurredAt: strPtr("2026-01-01")})
	for i := range 9 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("m%d", i), Content: fmt.Sprintf("harbor.limit = %d %s", i, strings.Repeat("pad ", i*12))})
	}
	for budget := 1; budget < 500; budget += 7 {
		res := search(t, st, SearchParams{Query: "why harbor", MaxTokens: budget, Limit: 10})
		sum := 0
		for _, r := range res.Results {
			sum += extract.EstimateTokens(r.Title, r.Content)
		}
		if sum != res.EstimatedTokens {
			t.Fatalf("budget %d: estimated_tokens %d, actual %d", budget, res.EstimatedTokens, sum)
		}
		if res.Count == 0 || (res.Count > 1 && sum > budget) {
			t.Fatalf("budget %d: %d results cost %d", budget, res.Count, sum)
		}
	}
	if res := search(t, st, SearchParams{MaxTokens: 1}); res.Mode != "recent" || res.Count != 1 {
		t.Fatalf("recent listing ignored the budget: %d results", res.Count)
	}
}

func seedMixed(t *testing.T, st *Store) {
	for i := range 30 {
		put(t, st, UpsertInput{
			ID: fmt.Sprintf("m%02d", i), Title: fmt.Sprintf("Harbor note %d", i%5),
			Content: fmt.Sprintf("Never restart Harbor early, and do not skip the drain. harbor.limit = %d. Caused by harbor note %d.", i%3, (i+1)%5),
			Tags:    []string{fmt.Sprintf("group-%d", i%7)}, OccurredAt: strPtr("2026-02-0" + fmt.Sprint(i%4+1)),
		})
	}
}

func TestRepeatedSearchesAreIdentical(t *testing.T) {
	for _, emb := range []func(string) []float64{nil, constantVector} {
		st := openTest(t, emb)
		st.SetDedupThreshold(0)
		seedMixed(t, st)
		p := SearchParams{Query: "why avoid Harbor restarts in February 2026", Limit: 12, Now: fixedNow}
		first := search(t, st, p)
		if len(first.Arms) < 4 || first.Count < 12 {
			t.Fatalf("setup: arms %v count %d", first.Arms, first.Count)
		}
		for i := range 20 {
			if got := search(t, st, p); !reflect.DeepEqual(got, first) {
				t.Fatalf("run %d differs:\n%v\n%v", i, resultIDs(got), resultIDs(first))
			}
		}
	}
}

func TestBucketAndScopeIsolationAcrossArms(t *testing.T) {
	st := openTest(t, constantVector)
	st.SetDedupThreshold(0)
	seed := func(prefix, bucket, scope string) {
		put(t, st, UpsertInput{ID: prefix + "-incident", Bucket: bucket, Scope: scope, Title: "Harbor incident", OccurredAt: strPtr("2026-02-02"),
			Content: "Never retry Harbor by hand. Do not ignore alarms. harbor.limit = 5. Caused by valve wear.", Tags: []string{"critical"}})
		put(t, st, UpsertInput{ID: prefix + "-cause", Bucket: bucket, Scope: scope, Title: "Valve wear", OccurredAt: strPtr("2026-02-01"),
			Content: "Harbor parts age. harbor.limit = 6.", Tags: []string{"critical"}})
	}
	seed("team", "team", "ops")
	seed("mine", "personal", "ops")
	seed("dev", "team", "dev")

	query := "why avoid Harbor in February 2026"
	for _, p := range []SearchParams{
		{Query: query, Bucket: "team", Scope: "ops", Now: fixedNow},
		{Query: query, Bucket: "team", Scope: "ops", Now: fixedNow, Superseded: "include"},
		{Bucket: "team", Scope: "ops"},
	} {
		res := search(t, st, p)
		if p.Query != "" && !slices.Equal(res.Arms, []string{"fts", "vector", "graph", "temporal", "salience"}) {
			t.Fatalf("setup: arms = %v", res.Arms)
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if res.Count != 2 || strings.Contains(string(raw), "mine-") || strings.Contains(string(raw), "dev-") {
			t.Fatalf("leak through %+v: %s", p, raw)
		}
	}
	if res := search(t, st, SearchParams{Query: query, Bucket: "team", Now: fixedNow}); res.Count != 4 {
		t.Fatalf("team results = %v", resultIDs(res))
	}
	idx, err := st.Index(context.Background(), IndexParams{Query: query, Bucket: "team", Tag: "absent", Limit: 10})
	if err != nil || idx.Total != 0 {
		t.Fatalf("tag filter leaked %d items, %v", idx.Total, err)
	}
}

func TestMovingAMemoryDropsItsOldLinks(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Content: "atlas.replicas = 3", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "new", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-02-01"), Supersedes: []string{"old"}})
	put(t, st, UpsertInput{ID: "new", Bucket: "personal", Content: "atlas.replicas = 5"})
	if got := supersededBy(t, st, "old"); got != "" {
		t.Fatalf("superseded from another bucket by %q", got)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges"); n != 0 {
		t.Fatalf("%d edges cross buckets", n)
	}
}

func TestActivationFavorsRecentUse(t *testing.T) {
	now := fixedNow()
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	recent := activation([]string{at(time.Hour), at(2 * time.Hour)}, now)
	old := activation([]string{at(90 * 24 * time.Hour)}, now)
	if !(recent > old && old > 0 && recent < 1) || activation(nil, now) != 0 {
		t.Fatalf("recent %v, old %v", recent, old)
	}
}

func TestCausalReferenceIgnoresCrowdingFromOtherBucketsAndScopes(t *testing.T) {
	noise := map[string]UpsertInput{
		"bucket": {Bucket: "team", Scope: "global"},
		"scope":  {Bucket: "personal", Scope: "global-east"},
	}
	for name, n := range noise {
		t.Run(name, func(t *testing.T) {
			st := openTest(t, nil)
			put(t, st, UpsertInput{ID: "target", Bucket: "personal", Scope: "global", Title: "Redis outage", Content: "The primary ran out of memory."})
			for i := range refCandidateLimit + 6 {
				put(t, st, UpsertInput{ID: fmt.Sprintf("noise-%02d", i), Bucket: n.Bucket, Scope: n.Scope,
					Title: fmt.Sprintf("Redis outage %d", i), Content: "Another one."})
			}
			put(t, st, UpsertInput{ID: "incident", Bucket: "personal", Scope: "global", Title: "Checkout errors", Content: "Errors caused by the redis outage."})
			if got := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'incident' AND dst_memory_id = 'target'"); got != 1 {
				t.Fatalf("edges to target = %d, want 1", got)
			}
		})
	}
}

func TestCausalReferencePrefersFullTitleOverNewerPartialTitles(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "target", Title: "Redis cache outage", Content: "The primary ran out of memory."})
	for i := range refCandidateLimit + 6 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("n-%02d", i), Title: fmt.Sprintf("Redis cache sizing %d", i), Content: "Sizing notes."})
	}
	put(t, st, UpsertInput{ID: "incident", Title: "Checkout errors", Content: "Errors caused by the redis cache outage."})
	ids := make([]string, 0)
	rows, err := st.DB().Query("SELECT dst_memory_id FROM causal_edges WHERE src_memory_id = 'incident'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{"target"}) {
		t.Fatalf("edges to %v, want only target", ids)
	}
}
