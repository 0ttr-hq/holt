package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/vector"
)

// evalVector generates deterministic 8-dimensional embeddings covering distinct
// topic clusters so retrieval evaluation tests are fully reproducible offline.
func evalVector(text string) []float64 {
	lower := strings.ToLower(text)
	vec := []float64{0.02, 0.02, 0.02, 0.02, 0.02, 0.02, 0.02, 0.02}
	clusters := [][]string{
		{"embed", "nomic", "ollama", "vector", "cosine"},
		{"deploy", "release", "canary", "rollback", "pipeline"},
		{"postgres", "failover", "replica", "pgpool", "wal"},
		{"billing", "invoice", "stripe", "webhook", "payment"},
		{"auth", "jwt", "token", "oauth", "session"},
		{"incident", "outage", "latency", "postmortem", "spring"},
		{"kubernetes", "helm", "ingress", "pod", "cluster"},
		{"backup", "snapshot", "archive", "retention", "restore"},
	}
	for idx, words := range clusters {
		for _, w := range words {
			if strings.Contains(lower, w) {
				vec[idx] += 1.0
			}
		}
	}
	return vec
}

// v1LinearSearch reproduces Holt's v1 baseline retrieval behavior:
// 0.5*normalized_bm25 + 0.5*cosine_similarity, without temporal windowing,
// without entity graph traversal, and without excluding superseded memories.
func v1LinearSearch(ctx context.Context, s *Store, query, bucket string, limit int) ([]string, error) {
	queryVec, err := s.embedder.Embed(ctx, query)
	if err != nil {
		return nil, err
	}

	ftsQuery := BuildFTSQuery(query)
	ftsScores := make(map[string]float64)
	vecScores := make(map[string]float64)
	allIDs := make(map[string]string) // id -> updated_at

	s.mu.RLock()
	defer s.mu.RUnlock()

	if ftsQuery != "" {
		rows, err := s.db.QueryContext(
			ctx,
			`SELECT m.id, m.updated_at, bm25(memories_fts)
			 FROM memories_fts
			 JOIN memories m ON m.id = memories_fts.memory_id
			 WHERE memories_fts MATCH ? AND m.bucket = ?
			 ORDER BY bm25(memories_fts) ASC
			 LIMIT 50`,
			ftsQuery, bucket,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				id, updatedAt string
				bm25Rank      float64
			)
			if err := rows.Scan(&id, &updatedAt, &bm25Rank); err != nil {
				_ = rows.Close()
				return nil, err
			}
			raw := -bm25Rank
			if raw < 0 {
				raw = 0
			}
			ftsScores[id] = raw / (1.0 + raw)
			allIDs[id] = updatedAt
		}
		_ = rows.Close()
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, updated_at, embedding_json FROM memories WHERE bucket = ? AND embedding_json IS NOT NULL`,
		bucket,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			id, updatedAt string
			embJSON       sql.NullString
		)
		if err := rows.Scan(&id, &updatedAt, &embJSON); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !embJSON.Valid || embJSON.String == "" {
			continue
		}
		var vec []float64
		if err := json.Unmarshal([]byte(embJSON.String), &vec); err != nil {
			continue
		}
		sim := vector.CosineSimilarity(queryVec, vec)
		if sim > 0 {
			vecScores[id] = sim
			allIDs[id] = updatedAt
		}
	}
	_ = rows.Close()

	type item struct {
		id        string
		score     float64
		updatedAt string
	}
	ranked := make([]item, 0, len(allIDs))
	for id, upd := range allIDs {
		score := 0.5*ftsScores[id] + 0.5*vecScores[id]
		if score > 0 {
			ranked = append(ranked, item{id: id, score: score, updatedAt: upd})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].updatedAt != ranked[j].updatedAt {
			return ranked[i].updatedAt > ranked[j].updatedAt
		}
		return ranked[i].id < ranked[j].id
	})

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]string, len(ranked))
	for i, r := range ranked {
		out[i] = r.id
	}
	return out, nil
}

func TestRetrievalEvalV2BeatsV1(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		return evalVector(text), nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0) // disable passive dedup so every corpus row stays distinct

	// Pin clock to 2025-11-15 so "last spring" maps deterministically to 2025-03-01..2025-05-31.
	fixedNow := time.Date(2025, time.November, 15, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return fixedNow })

	corpus := []UpsertInput{
		// Class 1: Exact identifier
		{
			ID: "id-embed", Bucket: "team", Scope: "ml",
			Title:         "Embedding service model pin",
			Content:       "Production uses `nomic-embed-text` configured in /etc/holt/holt.env for `0ttr-hq/holt`.",
			Tags:          []string{"ollama", "embeddings"},
			OccurredStart: "2025-08-10",
		},
		// Class 2: Multi-hop entity linking (mem-hop-1 bridges org/checkout-api <-> pg-shard-04.internal;
		// mem-hop-2 documents pg-shard-04.internal maintenance without mentioning checkout-api or query words)
		{
			ID: "mem-hop-1", Bucket: "team", Scope: "backend",
			Title:         "Checkout service database binding",
			Content:       "Repository acme/checkout-api connects exclusively to pg-shard-04.internal.",
			Tags:          []string{"checkout"},
			OccurredStart: "2025-07-01",
		},
		{
			ID: "mem-hop-2", Bucket: "team", Scope: "backend",
			Title:         "Maintenance window note",
			Content:       "Host pg-shard-04.internal requires manual quorum drain before kernel reboots.",
			Tags:          []string{"maintenance"},
			OccurredStart: "2025-07-02",
		},
		// Distractors in the same bucket to populate top-5 in v1
		{
			ID: "dist-1", Bucket: "team", Scope: "backend",
			Title:         "Billing webhook retries",
			Content:       "Stripe webhook retries back off exponentially for billing invoice reconciliation.",
			Tags:          []string{"billing"},
			OccurredStart: "2025-09-01",
		},
		{
			ID: "dist-2", Bucket: "team", Scope: "backend",
			Title:         "Kubernetes ingress TLS",
			Content:       "Cluster ingress rotates TLS certificates via cert-manager on pods.",
			Tags:          []string{"k8s"},
			OccurredStart: "2025-09-05",
		},
		{
			ID: "dist-3", Bucket: "team", Scope: "backend",
			Title:         "OAuth session rotation",
			Content:       "Refresh JWT tokens rotate on every auth session renewal.",
			Tags:          []string{"auth"},
			OccurredStart: "2025-09-10",
		},
		{
			ID: "dist-4", Bucket: "team", Scope: "backend",
			Title:         "Canary deploy checklist",
			Content:       "Run release pipeline smoke checks before promoting canary deploys.",
			Tags:          []string{"deploy"},
			OccurredStart: "2025-09-15",
		},
		{
			ID: "dist-5", Bucket: "team", Scope: "backend",
			Title:         "Archive retention policy",
			Content:       "Snapshot backup archives expire after 90 days in cold storage.",
			Tags:          []string{"backup"},
			OccurredStart: "2025-09-20",
		},
		// Class 3: Temporal window queries ("2025-03" and "last spring")
		{
			ID: "temp-march", Bucket: "team", Scope: "ops",
			Title:         "Quarterly audit completion",
			Content:       "Completed SOC2 control walkthrough and key rotation sign-off.",
			Tags:          []string{"compliance"},
			OccurredStart: "2025-03-18",
		},
		{
			ID: "temp-spring", Bucket: "team", Scope: "ops",
			Title:         "Cache migration milestone",
			Content:       "Switched session store from memcached to Valkey across EU regions.",
			Tags:          []string{"migration"},
			OccurredStart: "2025-04-22",
		},
		{
			ID: "temp-autumn-distractor", Bucket: "team", Scope: "ops",
			Title:         "October incident summary",
			Content:       "Brief latency spike during October traffic burst; resolved by scaling.",
			Tags:          []string{"ops"},
			OccurredStart: "2025-10-12",
		},
		// Class 4: Superseded contradiction (old fact has higher keyword overlap with query than winner,
		// so v1 ranks old above winner, whereas v2 excludes superseded rows completely!)
		{
			ID: "contra-old", Bucket: "team", Scope: "infra",
			Title:         "Primary API gateway port configuration",
			Content:       "Primary API gateway port configuration binds to port 8080 on gateway-1.internal.",
			Tags:          []string{"gateway", "ports"},
			OccurredStart: "2025-01-15",
		},
		{
			ID: "contra-new", Bucket: "team", Scope: "infra",
			Title:         "Gateway listener update",
			Content:       "Moved gateway service listener to port 9443 with TLS enabled.",
			Tags:          []string{"gateway", "tls"},
			OccurredStart: "2025-10-20",
		},
	}

	for _, item := range corpus {
		if _, _, err := st.UpsertMemory(ctx, item); err != nil {
			t.Fatalf("seed %s: %v", item.ID, err)
		}
	}

	// Mark contra-old as superseded by contra-new and record contradicts evidence.
	if err := st.SupersedeMemory(ctx, "contra-old", "contra-new"); err != nil {
		t.Fatalf("SupersedeMemory: %v", err)
	}
	if err := st.AddEvidence(ctx, "contra-new", "contra-old", "contradicts"); err != nil {
		t.Fatalf("AddEvidence: %v", err)
	}

	type evalCase struct {
		name      string
		query     string
		wantID    string
		forbidIDs []string
	}
	cases := []evalCase{
		{
			name:   "exact_identifier",
			query:  "where is `nomic-embed-text` configured for 0ttr-hq/holt",
			wantID: "id-embed",
		},
		{
			name:   "multihop_entity_graph",
			query:  "acme/checkout-api",
			wantID: "mem-hop-2",
		},
		{
			name:   "temporal_iso_month",
			query:  "what happened in 2025-03",
			wantID: "temp-march",
		},
		{
			name:   "temporal_relative_season",
			query:  "what changed last spring",
			wantID: "temp-spring",
		},
		{
			name:      "superseded_contradiction",
			query:     "primary API gateway port configuration",
			wantID:    "contra-new",
			forbidIDs: []string{"contra-old"},
		},
	}

	var (
		v1Hits, v2Hits     int
		v1RRFSum, v2RRFSum float64
	)
	for _, tc := range cases {
		v1IDs, err := v1LinearSearch(ctx, st, tc.query, "team", 5)
		if err != nil {
			t.Fatalf("v1 search %s: %v", tc.name, err)
		}
		v2Resp, err := st.Search(ctx, SearchParams{
			Query:  tc.query,
			Bucket: "team",
			Limit:  5,
		})
		if err != nil {
			t.Fatalf("v2 search %s: %v", tc.name, err)
		}
		v2IDs := make([]string, len(v2Resp.Results))
		for i, r := range v2Resp.Results {
			v2IDs[i] = r.ID
		}

		// Verify forbidden superseded IDs do not appear in v2.
		for _, forbid := range tc.forbidIDs {
			for _, got := range v2IDs {
				if got == forbid {
					t.Errorf("case %s: superseded memory %q appeared in v2 results %v", tc.name, forbid, v2IDs)
				}
			}
		}

		v1Rank := rankOf(v1IDs, tc.wantID)
		v2Rank := rankOf(v2IDs, tc.wantID)
		if v1Rank > 0 {
			v1Hits++
			v1RRFSum += 1.0 / float64(v1Rank)
		}
		if v2Rank > 0 {
			v2Hits++
			v2RRFSum += 1.0 / float64(v2Rank)
		}

		t.Logf("case=%-25s want=%-12s | v1_rank=%d v1_top5=%v | v2_rank=%d v2_top5=%v",
			tc.name, tc.wantID, v1Rank, v1IDs, v2Rank, v2IDs)
	}

	n := float64(len(cases))
	v1Recall := float64(v1Hits) / n
	v2Recall := float64(v2Hits) / n
	v1MRR := v1RRFSum / n
	v2MRR := v2RRFSum / n

	t.Logf("EVAL SUMMARY: v1 Recall@5=%.3f MRR=%.3f | v2 Recall@5=%.3f MRR=%.3f",
		v1Recall, v1MRR, v2Recall, v2MRR)

	if v2Recall <= v1Recall {
		t.Fatalf("expected v2 Recall@5 (%.3f) > v1 Recall@5 (%.3f)", v2Recall, v1Recall)
	}
	if v2MRR <= v1MRR {
		t.Fatalf("expected v2 MRR (%.3f) > v1 MRR (%.3f)", v2MRR, v1MRR)
	}
}

func rankOf(ids []string, target string) int {
	for i, id := range ids {
		if id == target {
			return i + 1
		}
	}
	return 0
}

func BenchmarkSearchVecCacheVsLinearScan(b *testing.B) {
	ctx := context.Background()
	const (
		numMemories = 1000
		dim         = 128
	)

	makeVec := func(seed int) []float64 {
		v := make([]float64, dim)
		for i := 0; i < dim; i++ {
			angle := float64((seed*31+i*17)%360) * math.Pi / 180.0
			v[i] = math.Sin(angle) + 0.05
		}
		return v
	}
	queryVec := makeVec(42)

	var currentSeed int
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if strings.HasPrefix(text, "benchmark query") {
			return queryVec, nil
		}
		v := makeVec(currentSeed)
		currentSeed++
		return v, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	for i := 0; i < numMemories; i++ {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      fmt.Sprintf("bench-%04d", i),
			Bucket:  "team",
			Scope:   "bench",
			Title:   fmt.Sprintf("Service configuration note %d", i),
			Content: fmt.Sprintf("Operational runbook detail %d covering SQLite WAL tuning and telemetry.", i),
			Tags:    []string{"ops"},
		})
		if err != nil {
			b.Fatalf("seed %d: %v", i, err)
		}
	}

	// Warm vecCache once so VecCache sub-benchmark measures steady-state search.
	if _, err := st.Search(ctx, SearchParams{Query: "benchmark query telemetry", Bucket: "team", Scope: "bench", Limit: 10}); err != nil {
		b.Fatalf("warmup search: %v", err)
	}

	b.Run("VecCache", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := st.Search(ctx, SearchParams{
				Query:  "benchmark query telemetry",
				Bucket: "team",
				Scope:  "bench",
				Limit:  10,
			})
			if err != nil || res.Count == 0 {
				b.Fatalf("VecCache search failed: count=%d err=%v", res.Count, err)
			}
		}
	})

	b.Run("LinearScanSQLiteJSON", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := st.db.QueryContext(
				ctx,
				`SELECT id, embedding_json FROM memories WHERE bucket = 'team' AND scope = 'bench' AND embedding_json IS NOT NULL`,
			)
			if err != nil {
				b.Fatalf("linear scan query: %v", err)
			}
			hits := 0
			for rows.Next() {
				var (
					id      string
					embJSON string
				)
				if err := rows.Scan(&id, &embJSON); err != nil {
					_ = rows.Close()
					b.Fatalf("scan: %v", err)
				}
				var vec []float64
				if err := json.Unmarshal([]byte(embJSON), &vec); err != nil {
					continue
				}
				if vector.CosineSimilarity(queryVec, vec) > 0 {
					hits++
				}
			}
			_ = rows.Close()
			if hits == 0 {
				b.Fatalf("expected positive hits")
			}
		}
	})
}

func TestTokenBudgetPackingBeatsTopK(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Huge verbose #1 memory (~400 tokens -> ~1600 chars) with repeated query term so it ranks #1 in BM25.
	hugeContent := strings.Repeat("deploy checklist verification step with exhaustive verbose commentary ", 24)
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:      "verbose-top",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Deploy checklist exhaustive guide",
		Content: hugeContent,
		Tags:    []string{"deploy"},
	})
	if err != nil {
		t.Fatalf("insert verbose-top: %v", err)
	}

	// Three concise high-relevance memories (~25-30 tokens each -> ~100-120 chars).
	concise := []struct {
		id      string
		title   string
		content string
	}{
		{"concise-1", "Deploy checklist step 1", "Run SQLite schema migrations before starting the new deploy build."},
		{"concise-2", "Deploy checklist step 2", "Verify healthz returns status ok after restarting the deploy service."},
		{"concise-3", "Deploy checklist step 3", "Monitor error rates for 10 minutes after every production deploy."},
	}
	for _, c := range concise {
		if _, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID: c.id, Bucket: "team", Scope: "ops", Title: c.title, Content: c.content, Tags: []string{"deploy"},
		}); err != nil {
			t.Fatalf("insert %s: %v", c.id, err)
		}
	}

	// Confirm verbose-top ranks #1 without a token budget.
	unbounded, err := st.Search(ctx, SearchParams{
		Query:  "deploy checklist",
		Bucket: "team",
		Limit:  10,
	})
	if err != nil || unbounded.Count != 4 || unbounded.Results[0].ID != "verbose-top" {
		t.Fatalf("expected verbose-top ranked #1 unbounded, got count=%d first=%v err=%v",
			unbounded.Count, unbounded.Results, err)
	}

	// With MaxTokens: 120, skip verbose-top (~400 tokens) and pack all 3 concise memories!
	packed, err := st.Search(ctx, SearchParams{
		Query:     "deploy checklist",
		Bucket:    "team",
		Limit:     10,
		MaxTokens: 120,
	})
	if err != nil {
		t.Fatalf("packed search: %v", err)
	}
	if packed.Count != 3 {
		t.Fatalf("expected 3 concise packed results, got %d (%+v)", packed.Count, packed.Results)
	}
	if packed.EstimatedTokens <= 0 || packed.EstimatedTokens > 120 {
		t.Fatalf("expected estimated_tokens in (0, 120], got %d", packed.EstimatedTokens)
	}
	for _, r := range packed.Results {
		if r.ID == "verbose-top" {
			t.Fatalf("expected verbose-top to be skipped under 120 token budget")
		}
	}

	// Tiny budget smaller than every hit still guarantees at least 1 result.
	tiny, err := st.Search(ctx, SearchParams{
		Query:     "deploy checklist",
		Bucket:    "team",
		Limit:     10,
		MaxTokens: 5,
	})
	if err != nil {
		t.Fatalf("tiny budget search: %v", err)
	}
	if tiny.Count != 1 || tiny.Results[0].ID != "verbose-top" {
		t.Fatalf("expected fallback to top-1 hit when no item fits budget, got %+v", tiny)
	}
}

func TestAnalyticsExcludesSupersededAndBoostsProofCount(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create 3 memories: an older world fact, a replacement world fact, and an observation with proof edges.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:      "old-fact",
		Bucket:  "team",
		Scope:   "backend",
		Title:   "Legacy port",
		Content: "Service used port 8000 on `0ttr-hq/holt`.",
		Tags:    []string{"ports"},
		Kind:    "world",
	})
	if err != nil {
		t.Fatalf("insert old-fact: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:      "active-world",
		Bucket:  "team",
		Scope:   "backend",
		Title:   "Current port",
		Content: "Service uses port 8790 on `0ttr-hq/holt`.",
		Tags:    []string{"ports"},
		Kind:    "world",
	})
	if err != nil {
		t.Fatalf("insert active-world: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:      "obs-1",
		Bucket:  "team",
		Scope:   "backend",
		Title:   "Port consolidation observation",
		Content: "All `0ttr-hq/holt` services standardized on 8790.",
		Tags:    []string{"ports", "insight"},
		Kind:    "observation",
	})
	if err != nil {
		t.Fatalf("insert obs-1: %v", err)
	}

	// Give old-fact high access count so we prove superseded exclusion works even for popular rows.
	if err := st.UpdateMemoryAccessCount(ctx, "old-fact", 50); err != nil {
		t.Fatalf("bump old-fact access: %v", err)
	}
	if err := st.SupersedeMemory(ctx, "old-fact", "active-world"); err != nil {
		t.Fatalf("SupersedeMemory: %v", err)
	}

	// Attach 3 proof edges to obs-1 (derived_from, merged_from, supports) and 1 contradicts edge to active-world.
	for _, edge := range []struct {
		target, source, rel string
	}{
		{"obs-1", "active-world", "derived_from"},
		{"obs-1", "old-fact", "merged_from"},
		{"obs-1", "active-world", "supports"},
		{"active-world", "old-fact", "contradicts"},
	} {
		if err := st.AddEvidence(ctx, edge.target, edge.source, edge.rel); err != nil {
			t.Fatalf("AddEvidence %+v: %v", edge, err)
		}
	}

	analytics, err := st.Analytics(ctx, AnalyticsParams{Bucket: "team", Limit: 10})
	if err != nil {
		t.Fatalf("Analytics: %v", err)
	}

	if analytics.TotalMemories != 2 {
		t.Fatalf("expected 2 active memories, got %d", analytics.TotalMemories)
	}
	if analytics.SupersededCount != 1 {
		t.Fatalf("expected 1 superseded memory, got %d", analytics.SupersededCount)
	}
	if analytics.ByKind["world"] != 1 || analytics.ByKind["observation"] != 1 {
		t.Fatalf("unexpected by_kind: %+v", analytics.ByKind)
	}
	if analytics.EntityCount == 0 || len(analytics.TopEntities) == 0 {
		t.Fatalf("expected entity_count and top_entities populated, got count=%d top=%+v",
			analytics.EntityCount, analytics.TopEntities)
	}

	// Verify old-fact is excluded from LoRACandidates and TopAccessed.
	for _, c := range analytics.LoRACandidates {
		if c.ID == "old-fact" {
			t.Fatalf("superseded memory old-fact must not appear in lora_candidates")
		}
	}
	for _, m := range analytics.TopAccessed {
		if m.ID == "old-fact" {
			t.Fatalf("superseded memory old-fact must not appear in top_accessed")
		}
	}

	// Verify obs-1 outranks active-world due to ProofCount=3 (PriorityScore = 0 + 1 + 3 = 4 vs 0 + 1 + 0 = 1).
	if len(analytics.LoRACandidates) != 2 {
		t.Fatalf("expected 2 lora candidates, got %d", len(analytics.LoRACandidates))
	}
	top := analytics.LoRACandidates[0]
	if top.ID != "obs-1" || top.Kind != "observation" || top.ProofCount != 3 || top.PriorityScore != 4 {
		t.Fatalf("expected obs-1 top with kind=observation proof_count=3 priority=4, got %+v", top)
	}
	second := analytics.LoRACandidates[1]
	if second.ID != "active-world" || second.ProofCount != 0 || second.PriorityScore != 1 {
		t.Fatalf("expected active-world second with proof_count=0 priority=1, got %+v", second)
	}
}

func TestParseTemporalWindowAndEntityExtraction(t *testing.T) {
	ref := time.Date(2026, time.May, 15, 10, 0, 0, 0, time.UTC)

	tCases := []struct {
		query     string
		wantOK    bool
		wantStart string
		wantEnd   string
	}{
		{"events on 2025-03-14", true, "2025-03-14T00:00:00Z", "2025-03-14T23:59:59Z"},
		{"what happened in 2025-03", true, "2025-03-01T00:00:00Z", "2025-03-31T23:59:59Z"},
		{"outages in 2024", true, "2024-01-01T00:00:00Z", "2024-12-31T23:59:59Z"},
		{"deployed yesterday", true, "2026-05-14T00:00:00Z", "2026-05-14T23:59:59Z"},
		{"fixed last week", true, "2026-05-08T00:00:00Z", "2026-05-15T23:59:59Z"},
		{"notes from last month", true, "2026-04-01T00:00:00Z", "2026-04-30T23:59:59Z"},
		{"roadmap last year", true, "2025-01-01T00:00:00Z", "2025-12-31T23:59:59Z"},
		{"changes last spring", true, "2025-03-01T00:00:00Z", "2025-05-31T23:59:59Z"},
		{"changes last summer", true, "2025-06-01T00:00:00Z", "2025-08-31T23:59:59Z"},
		{"changes last autumn", true, "2025-09-01T00:00:00Z", "2025-11-30T23:59:59Z"},
		{"changes last winter", true, "2025-12-01T00:00:00Z", "2026-02-28T23:59:59Z"},
		{"no date here", false, "", ""},
	}
	for _, tc := range tCases {
		s, e, ok := ParseTemporalWindow(tc.query, ref)
		if ok != tc.wantOK {
			t.Errorf("ParseTemporalWindow(%q) ok=%v want %v", tc.query, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if s.Format(time.RFC3339) != tc.wantStart || e.Format(time.RFC3339) != tc.wantEnd {
			t.Errorf("ParseTemporalWindow(%q) = [%s, %s], want [%s, %s]",
				tc.query, s.Format(time.RFC3339), e.Format(time.RFC3339), tc.wantStart, tc.wantEnd)
		}
	}

	ents := ExtractEntities(
		"Holt `nomic-embed-text` setup",
		"Repo 0ttr-hq/holt connects to https://api.example.com:8443/v1 and reads /etc/holt/holt.env and internal/store/sqlite.go",
		[]string{"SQLite", "Ops"},
	)
	got := make(map[string]string, len(ents))
	for _, e := range ents {
		got[e.CanonicalName] = e.EntityType
	}
	want := map[string]string{
		"sqlite":                   "tag",
		"ops":                      "tag",
		"nomic-embed-text":         "identifier",
		"0ttr-hq/holt":             "repo",
		"api.example.com":          "host",
		"/etc/holt/holt.env":       "path",
		"internal/store/sqlite.go": "path",
	}
	for name, wantType := range want {
		if got[name] != wantType {
			t.Errorf("entity %q: got type %q, want %q (all=%+v)", name, got[name], wantType, got)
		}
	}
}
