package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func float64Ptr(v float64) *float64 { return &v }

func seedDownrankHybridStore(t *testing.T) (*Store, string) {
	t.Helper()
	ctx := context.Background()

	// Deterministic 4D embeddings where the target memory has the highest cosine
	// similarity to the query vector [1, 0, 0, 0], and 6 sibling memories also
	// match both BM25 ("deploy pipeline checklist") and cosine similarity.
	vecs := map[string][]float64{
		"deploy pipeline checklist": {1.0, 0.0, 0.0, 0.0},
		"Target Deploy Note":        {0.99, 0.14, 0.0, 0.0},
		"Ops Runbook Alpha":         {0.95, 0.31, 0.0, 0.0},
		"Ops Runbook Beta":          {0.92, 0.39, 0.0, 0.0},
		"Ops Runbook Gamma":         {0.89, 0.45, 0.0, 0.0},
		"Ops Runbook Delta":         {0.85, 0.52, 0.0, 0.0},
		"Ops Runbook Epsilon":       {0.80, 0.60, 0.0, 0.0},
		"Ops Runbook Zeta":          {0.75, 0.66, 0.0, 0.0},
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
		return []float64{0.5, 0.5, 0.5, 0.5}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.SetDedupThreshold(0)

	fixedNow := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return fixedNow })

	// Target memory has the strongest BM25 term density and highest vector similarity.
	// Deliberately omit "domain:ops" from its tags to verify domain context does NOT
	// filter out memories lacking that tag.
	seeds := []UpsertInput{
		{
			ID:      "mem-target",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Target Deploy Note",
			Content: "deploy pipeline checklist deploy pipeline checklist deploy pipeline checklist primary reference.",
			Tags:    []string{"domain:brand", "release"},
		},
		{
			ID:      "mem-ops-1",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Alpha",
			Content: "Production deploy pipeline checklist for cluster rollout stage one.",
			Tags:    []string{"domain:ops"},
		},
		{
			ID:      "mem-ops-2",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Beta",
			Content: "Staging deploy pipeline checklist for canary verification.",
			Tags:    []string{"domain:ops"},
		},
		{
			ID:      "mem-ops-3",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Gamma",
			Content: "Rollback deploy pipeline checklist for database migrations.",
			Tags:    []string{"domain:ops"},
		},
		{
			ID:      "mem-ops-4",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Delta",
			Content: "Incident deploy pipeline checklist for emergency patches.",
			Tags:    []string{"domain:ops"},
		},
		{
			ID:      "mem-ops-5",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Epsilon",
			Content: "Observability deploy pipeline checklist for alerts and dashboards.",
			Tags:    []string{"domain:ops"},
		},
		{
			ID:      "mem-ops-6",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ops Runbook Zeta",
			Content: "Post-deploy pipeline checklist for smoke checks.",
			Tags:    []string{"domain:ops"},
		},
	}

	for _, in := range seeds {
		if _, _, err := st.UpsertMemory(ctx, in); err != nil {
			t.Fatalf("seed %s: %v", in.ID, err)
		}
	}
	return st, "mem-target"
}

func findResult(results []SearchResult, id string) (int, SearchResult, bool) {
	for i, r := range results {
		if r.ID == id {
			return i, r, true
		}
	}
	return -1, SearchResult{}, false
}

func TestDownrankSchemaVersionAndIndex(t *testing.T) {
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if st.SchemaVersion() != SchemaVersion || SchemaVersion < 8 {
		t.Fatalf("expected SchemaVersion>=8 matching constant, got %d (const %d)", st.SchemaVersion(), SchemaVersion)
	}

	var idxName string
	err = st.DB().QueryRowContext(
		context.Background(),
		"SELECT name FROM sqlite_master WHERE type='index' AND name='idx_memory_downranks_domain_tag'",
	).Scan(&idxName)
	if err != nil || idxName != "idx_memory_downranks_domain_tag" {
		t.Fatalf("expected idx_memory_downranks_domain_tag index to exist, err=%v", err)
	}
}

func TestDownrankAcceptanceCriteria(t *testing.T) {
	ctx := context.Background()
	st, targetID := seedDownrankHybridStore(t)

	// Baseline hybrid queries before downranking under domain:ops and domain:brand.
	baselineOps, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("baseline ops Search: %v", err)
	}
	if baselineOps.Mode != "hybrid" {
		t.Fatalf("expected hybrid mode, got %q", baselineOps.Mode)
	}
	if baselineOps.Count < 6 {
		t.Fatalf("expected at least 6 results, got %d", baselineOps.Count)
	}
	if baselineOps.Results[0].ID != targetID {
		t.Fatalf("expected %s to rank #1 before downranking, got %s (results=%+v)", targetID, baselineOps.Results[0].ID, baselineOps.Results)
	}
	baselineTargetScore := baselineOps.Results[0].Score

	baselineBrand, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:brand",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("baseline brand Search: %v", err)
	}
	if baselineBrand.Results[0].ID != targetID || baselineBrand.Results[0].Score != baselineTargetScore {
		t.Fatalf("expected identical baseline under domain:brand, got id=%s score=%v (want %s, %v)",
			baselineBrand.Results[0].ID, baselineBrand.Results[0].Score, targetID, baselineTargetScore)
	}

	// Criterion 1: Downrank target for domain:ops -> drops below top-5 (index >= 5).
	rec, err := st.DownrankMemory(ctx, DownrankInput{
		MemoryID: targetID,
		Domain:   "domain:ops",
		Reason:   "brand release checklist is noisy for ops rollouts",
		Caller:   "ops-agent",
	})
	if err != nil {
		t.Fatalf("DownrankMemory: %v", err)
	}
	if rec.MemoryID != targetID || rec.Domain != "domain:ops" || rec.Count != 1 || rec.Weight != nil {
		t.Fatalf("unexpected DownrankRecord: %+v", rec)
	}

	afterOps, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("afterOps Search: %v", err)
	}
	if afterOps.Mode != "hybrid" {
		t.Fatalf("expected hybrid mode, got %q", afterOps.Mode)
	}
	opsIdx, opsRes, found := findResult(afterOps.Results, targetID)
	if !found {
		t.Fatalf("expected downranked target %s to remain present (not deleted)", targetID)
	}
	if opsIdx < 5 {
		t.Fatalf("Criterion 1 failed: expected %s below top-5 (index >= 5), got index %d (score=%.6f)", targetID, opsIdx, opsRes.Score)
	}
	wantPenalized := round6(baselineTargetScore * DefaultDownrankWeight)
	if math.Abs(opsRes.Score-wantPenalized) > 1e-5 {
		t.Fatalf("expected penalized score ~%.6f, got %.6f", wantPenalized, opsRes.Score)
	}

	// Criterion 2: Querying under unaffected domain:brand preserves exact baseline score and rank.
	afterBrand, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:brand",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("afterBrand Search: %v", err)
	}
	if afterBrand.Mode != "hybrid" {
		t.Fatalf("expected hybrid mode, got %q", afterBrand.Mode)
	}
	if afterBrand.Results[0].ID != targetID {
		t.Fatalf("Criterion 2 failed: expected %s to remain rank #1 under domain:brand, got %s", targetID, afterBrand.Results[0].ID)
	}
	if afterBrand.Results[0].Score != baselineTargetScore {
		t.Fatalf("Criterion 2 failed: expected exact baseline score %.6f under domain:brand, got %.6f",
			baselineTargetScore, afterBrand.Results[0].Score)
	}

	// Querying without any domain also preserves exact baseline score and rank.
	afterNoDomain, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("afterNoDomain Search: %v", err)
	}
	if afterNoDomain.Results[0].ID != targetID || afterNoDomain.Results[0].Score != baselineTargetScore {
		t.Fatalf("expected exact baseline without domain, got id=%s score=%.6f (want %.6f)",
			afterNoDomain.Results[0].ID, afterNoDomain.Results[0].Score, baselineTargetScore)
	}
}

func TestDownrankCompoundingAndWeightPrecedence(t *testing.T) {
	ctx := context.Background()
	st, targetID := seedDownrankHybridStore(t)

	// Measure exact unpenalized score.
	base, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("baseline Search: %v", err)
	}
	baseScore := base.Results[0].Score

	// Configure store weight to 0.5 via SetDownrankWeight.
	st.SetDownrankWeight(0.5)
	if got := st.DownrankWeight(); got != 0.5 {
		t.Fatalf("DownrankWeight() = %v, want 0.5", got)
	}
	// Invalid values reset to DefaultDownrankWeight.
	st.SetDownrankWeight(0)
	if got := st.DownrankWeight(); got != DefaultDownrankWeight {
		t.Fatalf("expected invalid weight to reset to %v, got %v", DefaultDownrankWeight, got)
	}
	st.SetDownrankWeight(0.5)

	t1 := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return t1 })
	rec1, err := st.DownrankMemory(ctx, DownrankInput{
		MemoryID: targetID,
		Domain:   "domain:ops",
		Reason:   "first signal",
		Caller:   "agent-1",
	})
	if err != nil || rec1.Count != 1 || rec1.Weight != nil || rec1.Reason != "first signal" {
		t.Fatalf("first downrank: rec=%+v err=%v", rec1, err)
	}

	// Second downrank without weight or reason increments count, preserves reason, updates caller and updated_at.
	t2 := t1.Add(10 * time.Minute)
	st.SetNowFunc(func() time.Time { return t2 })
	rec2, err := st.DownrankMemory(ctx, DownrankInput{
		MemoryID: targetID,
		Domain:   "domain:ops",
		Caller:   "agent-2",
	})
	if err != nil {
		t.Fatalf("second downrank: %v", err)
	}
	if rec2.Count != 2 || rec2.Reason != "first signal" || rec2.Caller != "agent-2" ||
		rec2.CreatedAt != rec1.CreatedAt || rec2.UpdatedAt != t2.Format(time.RFC3339) {
		t.Fatalf("unexpected second downrank record: %+v", rec2)
	}

	// Store weight 0.5 compounded twice -> 0.5^2 = 0.25.
	resStoreW, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("search with store weight: %v", err)
	}
	_, gotTarget, ok := findResult(resStoreW.Results, targetID)
	if !ok {
		t.Fatalf("target missing")
	}
	wantStore := round6(baseScore * math.Pow(0.5, 2))
	if math.Abs(gotTarget.Score-wantStore) > 1e-5 {
		t.Fatalf("store weight^2 score = %.6f, want ~%.6f", gotTarget.Score, wantStore)
	}

	// Third downrank sets per-record weight = 0.4 -> overrides store weight: 0.4^3 = 0.064.
	rec3, err := st.DownrankMemory(ctx, DownrankInput{
		MemoryID: targetID,
		Domain:   "domain:ops",
		Weight:   float64Ptr(0.4),
		Reason:   "updated reason",
		Caller:   "agent-3",
	})
	if err != nil || rec3.Count != 3 || rec3.Weight == nil || *rec3.Weight != 0.4 || rec3.Reason != "updated reason" {
		t.Fatalf("third downrank: rec=%+v err=%v", rec3, err)
	}
	resRecW, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("search with record weight: %v", err)
	}
	_, gotRecW, _ := findResult(resRecW.Results, targetID)
	wantRec := round6(baseScore * math.Pow(0.4, 3))
	if math.Abs(gotRecW.Score-wantRec) > 1e-5 {
		t.Fatalf("record weight^3 score = %.6f, want ~%.6f", gotRecW.Score, wantRec)
	}

	// Per-query DownrankWeight override = 0.8 -> overrides per-record and store weight: 0.8^3 = 0.512.
	resQueryW, err := st.Search(ctx, SearchParams{
		Query:          "deploy pipeline checklist",
		Bucket:         "team",
		Domain:         "domain:ops",
		DownrankWeight: float64Ptr(0.8),
		Limit:          10,
		NoTrack:        true,
	})
	if err != nil {
		t.Fatalf("search with query override: %v", err)
	}
	_, gotQueryW, _ := findResult(resQueryW.Results, targetID)
	wantQuery := round6(baseScore * math.Pow(0.8, 3))
	if math.Abs(gotQueryW.Score-wantQuery) > 1e-5 {
		t.Fatalf("query weight^3 score = %.6f, want ~%.6f", gotQueryW.Score, wantQuery)
	}

	// ClearDownrank restores exact original score.
	deleted, err := st.ClearDownrank(ctx, targetID, "domain:ops")
	if err != nil || !deleted {
		t.Fatalf("ClearDownrank: deleted=%v err=%v", deleted, err)
	}
	deletedAgain, err := st.ClearDownrank(ctx, targetID, "domain:ops")
	if err != nil || deletedAgain {
		t.Fatalf("second ClearDownrank: deleted=%v err=%v", deletedAgain, err)
	}

	restored, err := st.Search(ctx, SearchParams{
		Query:   "deploy pipeline checklist",
		Bucket:  "team",
		Domain:  "domain:ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("restored Search: %v", err)
	}
	if restored.Results[0].ID != targetID || restored.Results[0].Score != baseScore {
		t.Fatalf("expected restored rank #1 score %.6f, got id=%s score=%.6f",
			baseScore, restored.Results[0].ID, restored.Results[0].Score)
	}
}

func TestDownrankEnvConfig(t *testing.T) {
	t.Setenv("HOLT_DOWNRANK_WEIGHT", "0.35")
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := st.DownrankWeight(); got != 0.35 {
		t.Fatalf("DownrankWeight() = %v, want 0.35", got)
	}
	_ = st.Close()

	// Invalid env var falls back to DefaultDownrankWeight.
	t.Setenv("HOLT_DOWNRANK_WEIGHT", "1.5")
	st2, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open with invalid env: %v", err)
	}
	defer st2.Close()
	if got := st2.DownrankWeight(); got != DefaultDownrankWeight {
		t.Fatalf("DownrankWeight() = %v, want %v", got, DefaultDownrankWeight)
	}
}

func TestDownrankIndexDomainAndTagAutoDetection(t *testing.T) {
	ctx := context.Background()
	st, targetID := seedDownrankHybridStore(t)

	// Downrank mem-target (does not have domain:ops tag) and mem-ops-1 (has domain:ops tag).
	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: targetID, Domain: "domain:ops"}); err != nil {
		t.Fatalf("downrank target: %v", err)
	}

	// Index with explicit Domain: "domain:ops" penalizes mem-target without filtering it out.
	idxDomain, err := st.Index(ctx, IndexParams{
		Query:  "deploy pipeline checklist",
		Bucket: "team",
		Domain: "domain:ops",
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("Index with Domain: %v", err)
	}
	targetPos := -1
	for i, it := range idxDomain.Items {
		if it.ID == targetID {
			targetPos = i
			break
		}
	}
	if targetPos < 5 {
		t.Fatalf("expected %s below top-5 in Index with Domain=domain:ops, got index %d", targetID, targetPos)
	}

	// Index with Tag: "domain:ops" (and empty Domain) auto-detects effectiveDomain="domain:ops".
	beforeTag, err := st.Index(ctx, IndexParams{
		Query:  "deploy pipeline checklist",
		Bucket: "team",
		Tag:    "domain:ops",
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("Index with Tag=domain:ops before downrank: %v", err)
	}
	if len(beforeTag.Items) < 6 {
		t.Fatalf("expected at least 6 domain:ops-tagged memories, got %d", len(beforeTag.Items))
	}
	topOpsID := beforeTag.Items[0].ID
	origScore := *beforeTag.Items[0].Score

	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: topOpsID, Domain: "domain:ops"}); err != nil {
		t.Fatalf("downrank %s: %v", topOpsID, err)
	}

	afterTag, err := st.Index(ctx, IndexParams{
		Query:  "deploy pipeline checklist",
		Bucket: "team",
		Tag:    "domain:ops",
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("Index with Tag=domain:ops after downrank: %v", err)
	}
	topOpsPos := -1
	var topOpsScore float64
	for i, it := range afterTag.Items {
		if it.ID == topOpsID {
			topOpsPos = i
			topOpsScore = *it.Score
			break
		}
	}
	if topOpsPos < 5 {
		t.Fatalf("expected %s dropped below top-5 when querying Index with Tag=domain:ops, got index %d", topOpsID, topOpsPos)
	}
	if topOpsScore >= origScore {
		t.Fatalf("expected %s score %.6f < original %.6f", topOpsID, topOpsScore, origScore)
	}
}

func TestDownrankAllowedOnPinnedAndLockedMemories(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:             "protected-mem",
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Protected record",
		Content:        "Pinned and locked memory.",
		Pinned:         boolPtr(true),
		CorrectionLock: true,
	})
	if err != nil {
		t.Fatalf("UpsertMemory protected: %v", err)
	}

	rec, err := st.DownrankMemory(ctx, DownrankInput{
		MemoryID: "protected-mem",
		Domain:   "domain:ops",
		Reason:   "not relevant in ops",
	})
	if err != nil {
		t.Fatalf("expected downrank to succeed on pinned/locked memory, got %v", err)
	}
	if rec.Count != 1 {
		t.Fatalf("expected count=1, got %+v", rec)
	}
}

func TestDownrankValidationErrorsAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:      "m1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Memory one",
		Content: "Content for memory one.",
	})
	if err != nil {
		t.Fatalf("UpsertMemory m1: %v", err)
	}

	// Unknown memory returns ErrNotFound.
	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: "does-not-exist", Domain: "domain:ops"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Invalid domains return ValidationError.
	badDomains := []string{"", "ops", "domain:", "domain:ops team", "domain:ops\t1", "domain:ops\nfoo"}
	for _, d := range badDomains {
		var valErr *ValidationError
		if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: "m1", Domain: d}); !errors.As(err, &valErr) {
			t.Fatalf("DownrankMemory(domain=%q): expected ValidationError, got %v", d, err)
		}
		if _, err := st.ClearDownrank(ctx, "m1", d); !errors.As(err, &valErr) {
			t.Fatalf("ClearDownrank(domain=%q): expected ValidationError, got %v", d, err)
		}
		if d != "" {
			if _, err := st.ListDownranks(ctx, "m1", d); !errors.As(err, &valErr) {
				t.Fatalf("ListDownranks(domain=%q): expected ValidationError, got %v", d, err)
			}
			if _, err := st.Search(ctx, SearchParams{Query: "memory", Domain: d, NoTrack: true}); !errors.As(err, &valErr) {
				t.Fatalf("Search(domain=%q): expected ValidationError, got %v", d, err)
			}
			if _, err := st.Index(ctx, IndexParams{Query: "memory", Domain: d}); !errors.As(err, &valErr) {
				t.Fatalf("Index(domain=%q): expected ValidationError, got %v", d, err)
			}
		}
	}

	// Invalid weights return ValidationError.
	badWeights := []float64{0, -0.5, 1, 1.5, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, w := range badWeights {
		wCopy := w
		var valErr *ValidationError
		if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: "m1", Domain: "domain:ops", Weight: &wCopy}); !errors.As(err, &valErr) {
			t.Fatalf("DownrankMemory(weight=%v): expected ValidationError, got %v", w, err)
		}
		if _, err := st.Search(ctx, SearchParams{Query: "memory", Domain: "domain:ops", DownrankWeight: &wCopy, NoTrack: true}); !errors.As(err, &valErr) {
			t.Fatalf("Search(weight=%v): expected ValidationError, got %v", w, err)
		}
		if _, err := st.Index(ctx, IndexParams{Query: "memory", Domain: "domain:ops", DownrankWeight: &wCopy}); !errors.As(err, &valErr) {
			t.Fatalf("Index(weight=%v): expected ValidationError, got %v", w, err)
		}
	}

	// Empty memory ID returns ValidationError.
	var valErr *ValidationError
	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: " ", Domain: "domain:ops"}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for empty memoryID, got %v", err)
	}
	if _, err := st.ClearDownrank(ctx, "", "domain:ops"); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for empty memoryID on clear, got %v", err)
	}

	// List ordering & filtering.
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return t0 })
	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: "m1", Domain: "domain:ops"}); err != nil {
		t.Fatalf("downrank ops: %v", err)
	}
	st.SetNowFunc(func() time.Time { return t0.Add(time.Minute) })
	if _, err := st.DownrankMemory(ctx, DownrankInput{MemoryID: "m1", Domain: "domain:brand"}); err != nil {
		t.Fatalf("downrank brand: %v", err)
	}
	all, err := st.ListDownranks(ctx, "m1", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListDownranks all: len=%d err=%v", len(all), err)
	}
	if all[0].Domain != "domain:brand" || all[1].Domain != "domain:ops" {
		t.Fatalf("expected newest updated_at first, got %+v", all)
	}
	filtered, err := st.ListDownranks(ctx, "m1", "domain:ops")
	if err != nil || len(filtered) != 1 || filtered[0].Domain != "domain:ops" {
		t.Fatalf("ListDownranks filtered: %+v err=%v", filtered, err)
	}

	// Cascade delete: deleting m1 removes its rows from memory_downranks.
	deleted, err := st.DeleteMemory(ctx, "m1")
	if err != nil || !deleted {
		t.Fatalf("DeleteMemory m1: deleted=%v err=%v", deleted, err)
	}
	afterDel, err := st.ListDownranks(ctx, "m1", "")
	if err != nil {
		t.Fatalf("ListDownranks after delete: %v", err)
	}
	if len(afterDel) != 0 {
		t.Fatalf("expected cascade delete to remove memory_downranks rows, found %d: %+v", len(afterDel), afterDel)
	}

	var count int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memory_downranks WHERE memory_id = ?", "m1").Scan(&count); err != nil {
		t.Fatalf("count memory_downranks: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 rows in memory_downranks after cascade delete, got %d", count)
	}
}
