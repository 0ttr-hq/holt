package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestSchemaV6MigrationAddsBiTemporalAndTierColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_v5.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy v5 db: %v", err)
	}

	// Simulate a schema v5 database prior to tier/valid_at/invalid_at/archived_at.
	v5DDL := []string{
		`CREATE TABLE memories (
			id TEXT PRIMARY KEY,
			bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
			scope TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tags_json TEXT NOT NULL,
			source_harness TEXT NOT NULL,
			embedding_json TEXT,
			occurrence_count INTEGER NOT NULL DEFAULT 1,
			access_count INTEGER NOT NULL DEFAULT 0,
			last_accessed_at TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			expires_at TEXT,
			mentions TEXT NOT NULL DEFAULT '[]',
			source_ref TEXT NOT NULL DEFAULT '',
			author_profile TEXT NOT NULL DEFAULT '',
			verified_at TEXT,
			related_id TEXT
		)`,
		`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, embedding_json, created_at, updated_at)
		 VALUES ('v5-row', 'team', 'backend', 'Legacy v5 fact', 'Database uses WAL mode.', '["sqlite"]', 'cli', NULL, '2026-01-15T00:00:00Z', '2026-01-15T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions)
		 VALUES ('v5-row', 'Legacy v5 fact', 'Database uses WAL mode.', 'sqlite', 'backend', '')`,
	}
	for _, stmt := range v5DDL {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("exec v5 ddl: %v", err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v5 db: %v", err)
	}

	ctx := context.Background()
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}

	if st.SchemaVersion() != SchemaVersion || SchemaVersion < 6 {
		t.Fatalf("expected SchemaVersion>=6 matching constant, got %d (const %d)", st.SchemaVersion(), SchemaVersion)
	}

	mem, err := st.GetMemory(ctx, "v5-row", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory v5-row: %v", err)
	}
	if mem.Tier != TierWorldFact {
		t.Fatalf("expected migrated default tier=%q, got %q", TierWorldFact, mem.Tier)
	}
	if mem.ValidAt != nil || mem.InvalidAt != nil || mem.ArchivedAt != nil {
		t.Fatalf("expected nil temporal/archive columns on migrated legacy row, got %+v", mem)
	}

	// Verify indexes exist.
	for _, idxName := range []string{"idx_memories_tier", "idx_memories_validity", "idx_memories_archived_at"} {
		var found string
		err := st.DB().QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='index' AND name=?", idxName).Scan(&found)
		if err != nil || found != idxName {
			t.Fatalf("expected index %s to exist, err=%v", idxName, err)
		}
	}

	// Legacy row with NULL valid_at is still searchable in default and AsOf modes.
	res, err := st.Search(ctx, SearchParams{Query: "WAL mode", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil || res.Count != 1 || res.Results[0].ID != "v5-row" || res.Results[0].Tier != TierWorldFact {
		t.Fatalf("expected migrated row in default search, got res=%+v err=%v", res, err)
	}
	asOfAfter, err := st.Search(ctx, SearchParams{Query: "WAL mode", Bucket: "team", AsOf: "2026-02-01T00:00:00Z", Limit: 5, NoTrack: true})
	if err != nil || asOfAfter.Count != 1 {
		t.Fatalf("expected migrated row in AsOf after created_at, got res=%+v err=%v", asOfAfter, err)
	}
	asOfBefore, err := st.Search(ctx, SearchParams{Query: "WAL mode", Bucket: "team", AsOf: "2026-01-01T00:00:00Z", Limit: 5, NoTrack: true})
	if err != nil || asOfBefore.Count != 0 {
		t.Fatalf("expected migrated row excluded in AsOf before created_at, got res=%+v err=%v", asOfBefore, err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("close st: %v", err)
	}

	// Re-open must be idempotent.
	st2, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("re-open migrated db: %v", err)
	}
	defer st2.Close()
}

func TestBiTemporalSupersedeAsOfAndIncludeInvalid(t *testing.T) {
	ctx := context.Background()

	// Vector embedder returns identical vectors for port facts so both FTS5 and vector arms fire,
	// plus a vector-only query "semantic port check" that exercises the vecCache path directly.
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		return []float64{1.0, 0.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	t1 := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)

	st.SetNowFunc(func() time.Time { return t1 })
	v1, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "port-v1",
		Bucket:  "team",
		Scope:   "infra",
		Title:   "API gateway port v1",
		Content: "Gateway listens on port 8080.",
		Tags:    []string{"gateway"},
	})
	if err != nil || !created {
		t.Fatalf("insert port-v1: created=%v err=%v", created, err)
	}
	if v1.ValidAt == nil || *v1.ValidAt != t1.Format(time.RFC3339) {
		t.Fatalf("expected valid_at defaulted to created_at (%s), got %v", t1.Format(time.RFC3339), v1.ValidAt)
	}
	if v1.InvalidAt != nil {
		t.Fatalf("expected nil invalid_at on active memory, got %v", v1.InvalidAt)
	}

	// Warm vecCache before superseding to verify vecCache updates in place.
	warm, err := st.Search(ctx, SearchParams{Query: "semantic-only-query", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil || warm.Mode != "hybrid" || warm.Count != 1 || warm.Results[0].ID != "port-v1" {
		t.Fatalf("warm hybrid search failed: res=%+v err=%v", warm, err)
	}

	// Create v2 superseding v1 via SupersedesID.
	st.SetNowFunc(func() time.Time { return t2 })
	v2, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:           "port-v2",
		Bucket:       "team",
		Scope:        "infra",
		Title:        "API gateway port v2",
		Content:      "Gateway migrated to port 8443.",
		Tags:         []string{"gateway"},
		SupersedesID: "port-v1",
	})
	if err != nil || !created {
		t.Fatalf("insert port-v2: created=%v err=%v", created, err)
	}
	if v2.RelatedID == nil || *v2.RelatedID != "port-v1" {
		t.Fatalf("expected related_id=port-v1 on superseding memory, got %v", v2.RelatedID)
	}

	// Verify v1 now has invalid_at == t2.
	gotV1, err := st.GetMemory(ctx, "port-v1", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory port-v1: %v", err)
	}
	if gotV1.InvalidAt == nil || *gotV1.InvalidAt != t2.Format(time.RFC3339) {
		t.Fatalf("expected port-v1 invalid_at=%s, got %v", t2.Format(time.RFC3339), gotV1.InvalidAt)
	}

	// Default search (at t3): v1 must be excluded from recent, FTS5/hybrid, and vector-only queries.
	st.SetNowFunc(func() time.Time { return t3 })
	for _, query := range []string{"", "Gateway port", "unmatched-vector-only"} {
		res, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", Limit: 10, NoTrack: true})
		if err != nil {
			t.Fatalf("default Search(%q): %v", query, err)
		}
		if res.Count != 1 || res.Results[0].ID != "port-v2" {
			t.Fatalf("default Search(%q): expected only port-v2, got %+v", query, res.Results)
		}
	}

	// Default Index (recent and query) also excludes superseded v1.
	for _, query := range []string{"", "Gateway port"} {
		idx, err := st.Index(ctx, IndexParams{Query: query, Bucket: "team", Limit: 10})
		if err != nil {
			t.Fatalf("default Index(%q): %v", query, err)
		}
		if idx.Total != 1 || idx.Count != 1 || idx.Items[0].ID != "port-v2" {
			t.Fatalf("default Index(%q): expected only port-v2, got %+v", query, idx.Items)
		}
	}

	// Point-in-time AsOf between t1 and t2 returns ONLY port-v1 (FTS5, vector-only, recent, and Index).
	asOfMid := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for _, query := range []string{"", "Gateway port", "unmatched-vector-only"} {
		res, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", AsOf: asOfMid, Limit: 10, NoTrack: true})
		if err != nil {
			t.Fatalf("AsOf(mid) Search(%q): %v", query, err)
		}
		if res.Count != 1 || res.Results[0].ID != "port-v1" {
			t.Fatalf("AsOf(mid) Search(%q): expected only port-v1, got %+v", query, res.Results)
		}
	}
	idxMid, err := st.Index(ctx, IndexParams{Query: "Gateway port", Bucket: "team", AsOf: asOfMid, Limit: 10})
	if err != nil || idxMid.Count != 1 || idxMid.Items[0].ID != "port-v1" {
		t.Fatalf("AsOf(mid) Index: expected only port-v1, got res=%+v err=%v", idxMid, err)
	}

	// Point-in-time AsOf after t2 returns ONLY port-v2.
	asOfLate := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	resLate, err := st.Search(ctx, SearchParams{Query: "Gateway port", Bucket: "team", AsOf: asOfLate, Limit: 10, NoTrack: true})
	if err != nil || resLate.Count != 1 || resLate.Results[0].ID != "port-v2" {
		t.Fatalf("AsOf(late) Search: expected only port-v2, got res=%+v err=%v", resLate, err)
	}

	// IncludeInvalid: true returns both port-v1 and port-v2.
	resAll, err := st.Search(ctx, SearchParams{Query: "Gateway port", Bucket: "team", IncludeInvalid: true, Limit: 10, NoTrack: true})
	if err != nil || resAll.Count != 2 {
		t.Fatalf("IncludeInvalid Search: expected 2 results, got res=%+v err=%v", resAll, err)
	}

	// SupersedeMemory explicitly invalidates port-v2 as well.
	supV2, err := st.SupersedeMemory(ctx, "port-v2", nil)
	if err != nil {
		t.Fatalf("SupersedeMemory(port-v2): %v", err)
	}
	if supV2.InvalidAt == nil || *supV2.InvalidAt != t3.Format(time.RFC3339) {
		t.Fatalf("expected port-v2 invalid_at=%s, got %v", t3.Format(time.RFC3339), supV2.InvalidAt)
	}

	// Default search now returns 0 results (both FTS5 and vector-only).
	for _, query := range []string{"Gateway port", "unmatched-vector-only"} {
		resEmpty, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", Limit: 10, NoTrack: true})
		if err != nil || resEmpty.Count != 0 {
			t.Fatalf("Search(%q) after superseding all: expected 0, got res=%+v err=%v", query, resEmpty, err)
		}
	}

	// Passive dedup ignores superseded memories: writing a fresh identical-vector memory creates a new row.
	st.SetDedupThreshold(0.92)
	v3, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "infra",
		Title:   "API gateway port v3",
		Content: "Gateway listens on port 9443.",
	})
	if err != nil || !created || v3.Deduplicated || v3.ID == "port-v1" || v3.ID == "port-v2" {
		t.Fatalf("expected fresh record not deduped against superseded rows, got created=%v res=%+v err=%v", created, v3, err)
	}

	// Validation error cases.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:       "team",
		Title:        "Missing target",
		Content:      "Content",
		SupersedesID: "does-not-exist",
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing supersedes_id, got %v", err)
	}

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:    "team",
		Title:     "Bad window",
		Content:   "invalid_at before valid_at",
		ValidAt:   strPtr("2026-06-01T00:00:00Z"),
		InvalidAt: strPtr("2026-05-01T00:00:00Z"),
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid_at < valid_at, got %v", err)
	}

	_, err = st.SupersedeMemory(ctx, "port-v2", strPtr("2026-01-01T00:00:00Z"))
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for SupersedeMemory invalid_at < valid_at, got %v", err)
	}

	_, err = st.SupersedeMemory(ctx, "nonexistent", nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SupersedeMemory missing id, got %v", err)
	}

	_, err = st.Search(ctx, SearchParams{Query: "test", AsOf: "not-a-date", Limit: 5})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid as_of, got %v", err)
	}
}

func TestTiersFilteringAndDecayScoring(t *testing.T) {
	ctx := context.Background()

	// Formula checks.
	if TierHalfLifeDays(TierWorldFact) != 0 || TierHalfLifeDays(TierOperational) != 30.0 || TierHalfLifeDays(TierEphemeral) != 7.0 {
		t.Fatalf("unexpected TierHalfLifeDays values: wf=%v op=%v eph=%v",
			TierHalfLifeDays(TierWorldFact), TierHalfLifeDays(TierOperational), TierHalfLifeDays(TierEphemeral))
	}
	if AccessDecayBoost(0) != 1.0 || AccessDecayBoost(-3) != 1.0 {
		t.Fatalf("expected AccessDecayBoost(<=0) == 1.0")
	}
	if got := AccessDecayBoost(5); math.Abs(got-(1.0+0.1*math.Log1p(5))) > 1e-12 {
		t.Fatalf("AccessDecayBoost(5) = %v, want %v", got, 1.0+0.1*math.Log1p(5))
	}
	if got := AccessDecayBoost(100000); got != 1.5 {
		t.Fatalf("expected AccessDecayBoost capped at 1.5, got %v", got)
	}
	if !IsValidTier(TierWorldFact) || !IsValidTier(TierOperational) || !IsValidTier(TierEphemeral) || IsValidTier("bogus") {
		t.Fatalf("unexpected IsValidTier results")
	}

	// Identical vector for all memories so RRF scores are tied and tier/access decay determines ordering.
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	// Invalid tier rejected on upsert, search, and index.
	var valErr *ValidationError
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{Bucket: "team", Tier: "invalid", Title: "T", Content: "C"}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid upsert tier, got %v", err)
	}
	if _, err := st.Search(ctx, SearchParams{Query: "test", Tier: "invalid", Limit: 5}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid search tier, got %v", err)
	}
	if _, err := st.Index(ctx, IndexParams{Query: "test", Tier: "invalid", Limit: 5}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid index tier, got %v", err)
	}

	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	twentyDaysAgo := now.Add(-20 * 24 * time.Hour)

	// Seed 3 identical-relevance memories across all 3 tiers at t = now - 20d.
	st.SetNowFunc(func() time.Time { return twentyDaysAgo })
	for _, tc := range []struct {
		id   string
		tier string
	}{
		{"m-eph", TierEphemeral},
		{"m-op", TierOperational},
		{"m-wf", TierWorldFact},
	} {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      tc.id,
			Bucket:  "team",
			Scope:   "ops",
			Tier:    tc.tier,
			Title:   "Cluster topology guide",
			Content: "Cluster topology guide reference entry.",
		})
		if err != nil {
			t.Fatalf("seed %s: %v", tc.id, err)
		}
	}

	// Evaluate at t = now (20 days later): world-fact > operational > ephemeral.
	st.SetNowFunc(func() time.Time { return now })
	res, err := st.Search(ctx, SearchParams{Query: "cluster topology", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search tiers: %v", err)
	}
	if res.Count != 3 {
		t.Fatalf("expected 3 results, got %d", res.Count)
	}
	gotOrder := []string{res.Results[0].ID, res.Results[1].ID, res.Results[2].ID}
	wantOrder := []string{"m-wf", "m-op", "m-eph"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("expected tier decay order %v, got %v (scores: %.6f, %.6f, %.6f)",
			wantOrder, gotOrder, res.Results[0].Score, res.Results[1].Score, res.Results[2].Score)
	}
	if !(res.Results[0].Score > res.Results[1].Score && res.Results[1].Score > res.Results[2].Score) {
		t.Fatalf("expected strictly decreasing scores across tiers: %+v", res.Results)
	}

	// Tier filter restricts both Search and Index (including vector-only query).
	for _, query := range []string{"", "cluster topology", "vector-only-lookup"} {
		filtered, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", Tier: TierOperational, Limit: 10, NoTrack: true})
		if err != nil {
			t.Fatalf("tier filter Search(%q): %v", query, err)
		}
		if filtered.Count != 1 || filtered.Results[0].ID != "m-op" || filtered.Results[0].Tier != TierOperational {
			t.Fatalf("tier filter Search(%q): expected only m-op, got %+v", query, filtered.Results)
		}
	}
	idxFiltered, err := st.Index(ctx, IndexParams{Query: "cluster topology", Bucket: "team", Tier: TierEphemeral, Limit: 10})
	if err != nil || idxFiltered.Count != 1 || idxFiltered.Items[0].ID != "m-eph" || idxFiltered.Items[0].Tier != TierEphemeral {
		t.Fatalf("tier filter Index: expected only m-eph, got res=%+v err=%v", idxFiltered, err)
	}

	// Recent access refreshes decay age AND boosts score via access_count (including in vecCache).
	oneDayAgo := now.Add(-1 * 24 * time.Hour)
	st.SetNowFunc(func() time.Time { return oneDayAgo })
	for range 3 {
		if _, err := st.GetMemory(ctx, "m-eph", "agent"); err != nil {
			t.Fatalf("GetMemory m-eph: %v", err)
		}
	}
	st.SetNowFunc(func() time.Time { return now })

	// Verify vector-only query sees updated access_count and last_accessed_at from vecCache!
	resBoosted, err := st.Search(ctx, SearchParams{Query: "vector-only-lookup", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search boosted vector-only: %v", err)
	}
	if resBoosted.Count != 3 || resBoosted.Results[0].ID != "m-eph" {
		t.Fatalf("expected recently accessed m-eph to rise to #1 via refreshed age + access boost, got %+v", resBoosted.Results)
	}

	// Explicit RecencyHalfLifeDays = &0.0 disables both tier decay and access boost (pure RRF tie).
	zero := 0.0
	resPure, err := st.Search(ctx, SearchParams{
		Query: "cluster topology", Bucket: "team", Limit: 10, NoTrack: true, RecencyHalfLifeDays: &zero,
	})
	if err != nil {
		t.Fatalf("Search pure RRF: %v", err)
	}
	if resPure.Results[0].Score != resPure.Results[1].Score || resPure.Results[1].Score != resPure.Results[2].Score {
		t.Fatalf("expected equal pure RRF scores when recency_half_life_days=0, got %+v", resPure.Results)
	}

	// Store default recency_half_life_days = 14 uses min(14, tierHL) when tierHL > 0.
	// Reset access counts so we compare pure half-life behavior: wf (14d) == op (min(14,30)=14d) > eph (min(14,7)=7d).
	st.SetRecencyHalfLifeDays(14)
	if _, err := st.DB().Exec("UPDATE memories SET access_count = 0, last_accessed_at = NULL"); err != nil {
		t.Fatalf("reset access metadata: %v", err)
	}
	st.mu.Lock()
	st.vecCacheLoaded = false
	st.mu.Unlock()
	resStoreHL, err := st.Search(ctx, SearchParams{Query: "cluster topology", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search store half-life=14: %v", err)
	}
	scoresByID := make(map[string]float64, len(resStoreHL.Results))
	for _, r := range resStoreHL.Results {
		scoresByID[r.ID] = r.Score
	}
	if scoresByID["m-wf"] != scoresByID["m-op"] {
		t.Fatalf("expected m-wf (14d) == m-op (min(14,30)=14d), got wf=%.6f op=%.6f", scoresByID["m-wf"], scoresByID["m-op"])
	}
	if !(scoresByID["m-op"] > scoresByID["m-eph"]) {
		t.Fatalf("expected m-op (14d) > m-eph (min(14,7)=7d), got op=%.6f eph=%.6f", scoresByID["m-op"], scoresByID["m-eph"])
	}
}

func TestArchiveInactive90DayRule(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-120 * 24 * time.Hour)
	recentAccessTime := now.Add(-10 * 24 * time.Hour)

	// 1. Old memory never accessed -> should be archived.
	st.SetNowFunc(func() time.Time { return oldTime })
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "arch-stale", Bucket: "team", Scope: "ops",
		Title: "Stale runbook", Content: "Runbook untouched for 120 days.",
	})
	if err != nil {
		t.Fatalf("seed arch-stale: %v", err)
	}

	// 2. Old memory accessed 10 days ago -> must NOT be archived.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "arch-active-read", Bucket: "team", Scope: "ops",
		Title: "Active runbook", Content: "Runbook read recently within 90 days.",
	})
	if err != nil {
		t.Fatalf("seed arch-active-read: %v", err)
	}

	// 3. Old memory already superseded -> must NOT be archived.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "arch-superseded", Bucket: "team", Scope: "ops",
		Title: "Superseded runbook", Content: "Runbook invalidated long ago.",
	})
	if err != nil {
		t.Fatalf("seed arch-superseded: %v", err)
	}
	if _, err := st.SupersedeMemory(ctx, "arch-superseded", strPtr(oldTime.Add(24*time.Hour).Format(time.RFC3339))); err != nil {
		t.Fatalf("supersede arch-superseded: %v", err)
	}

	// Record a recent access on arch-active-read.
	st.SetNowFunc(func() time.Time { return recentAccessTime })
	if _, err := st.GetMemory(ctx, "arch-active-read", "agent"); err != nil {
		t.Fatalf("touch arch-active-read: %v", err)
	}

	// Warm vecCache before archival to verify vecCache updates immediately.
	st.SetNowFunc(func() time.Time { return now })
	warm, err := st.Search(ctx, SearchParams{Query: "vector-only-warm", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil || warm.Count != 2 {
		t.Fatalf("expected 2 active memories before archival, got res=%+v err=%v", warm, err)
	}

	// Run 90-day archival (0 defaults to 90).
	archRes, err := st.ArchiveInactive(ctx, 0)
	if err != nil {
		t.Fatalf("ArchiveInactive: %v", err)
	}
	if archRes.InactiveDays != DefaultArchiveInactiveDays || archRes.ArchivedCount != 1 || !slices.Equal(archRes.ArchivedIDs, []string{"arch-stale"}) {
		t.Fatalf("unexpected ArchiveResult: %+v", archRes)
	}

	// Archived row stays intact in SQLite with archived_at set.
	archivedMem, err := st.GetMemory(ctx, "arch-stale", "audit", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory arch-stale: %v", err)
	}
	if archivedMem.ArchivedAt == nil || *archivedMem.ArchivedAt != now.Format(time.RFC3339) {
		t.Fatalf("expected archived_at=%s, got %v", now.Format(time.RFC3339), archivedMem.ArchivedAt)
	}

	// Superseded row was NOT stamped with archived_at.
	supMem, err := st.GetMemory(ctx, "arch-superseded", "audit", WithNoTrack(true))
	if err != nil || supMem.ArchivedAt != nil {
		t.Fatalf("expected superseded row not archived, got mem=%+v err=%v", supMem, err)
	}

	// Default Search (recent, FTS5, vector-only) and Index exclude arch-stale.
	for _, query := range []string{"", "Runbook", "vector-only-check"} {
		res, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", Limit: 10, NoTrack: true})
		if err != nil {
			t.Fatalf("default Search(%q) after archive: %v", query, err)
		}
		if res.Count != 1 || res.Results[0].ID != "arch-active-read" {
			t.Fatalf("default Search(%q) after archive: expected only arch-active-read, got %+v", query, res.Results)
		}
	}
	idx, err := st.Index(ctx, IndexParams{Query: "Runbook", Bucket: "team", Limit: 10})
	if err != nil || idx.Count != 1 || idx.Items[0].ID != "arch-active-read" {
		t.Fatalf("default Index after archive: expected only arch-active-read, got res=%+v err=%v", idx, err)
	}

	// IncludeArchived: true brings back arch-stale (and still excludes arch-superseded).
	resInc, err := st.Search(ctx, SearchParams{Query: "Runbook", Bucket: "team", IncludeArchived: true, Limit: 10, NoTrack: true})
	if err != nil || resInc.Count != 2 {
		t.Fatalf("IncludeArchived Search: expected 2 results, got res=%+v err=%v", resInc, err)
	}

	// Point-in-time AsOf prior to archival retrieves arch-stale (both FTS5 and vector-only).
	beforeArchive := now.Add(-1 * time.Hour).Format(time.RFC3339)
	for _, query := range []string{"Runbook", "vector-only-check"} {
		resAsOf, err := st.Search(ctx, SearchParams{Query: query, Bucket: "team", AsOf: beforeArchive, Limit: 10, NoTrack: true})
		if err != nil {
			t.Fatalf("AsOf(beforeArchive) Search(%q): %v", query, err)
		}
		if resAsOf.Count != 2 {
			t.Fatalf("AsOf(beforeArchive) Search(%q): expected 2 results, got %+v", query, resAsOf.Results)
		}
	}

	// Passive dedup ignores archived memories in an isolated scope.
	st.SetNowFunc(func() time.Time { return oldTime })
	isoOld, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "arch-iso", Bucket: "team", Scope: "isolated",
		Title: "Archived isolated fact", Content: "Isolated stale fact.",
	})
	if err != nil || !created {
		t.Fatalf("seed arch-iso: created=%v err=%v", created, err)
	}
	st.SetNowFunc(func() time.Time { return now })
	if _, err := st.ArchiveInactive(ctx, 90); err != nil {
		t.Fatalf("ArchiveInactive isolated: %v", err)
	}
	st.SetDedupThreshold(0.92)
	fresh, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "isolated",
		Title: "Fresh isolated fact", Content: "New active record with identical vector.",
	})
	if err != nil {
		t.Fatalf("fresh upsert: %v", err)
	}
	if !created || fresh.Deduplicated || fresh.ID == isoOld.ID {
		t.Fatalf("expected passive dedup to ignore archived memory %q, got created=%v res=%+v", isoOld.ID, created, fresh)
	}
}
