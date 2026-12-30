package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/vector"
	_ "modernc.org/sqlite"
)

func makeUnitVector(dim, seed int) []float64 {
	vec := make([]float64, dim)
	var sumSq float64
	for i := range dim {
		// Deterministic pseudo-random spread across all dimensions.
		v := math.Sin(float64(seed*31+i*17+1)) + 0.5*math.Cos(float64(seed*13-i*7))
		vec[i] = v
		sumSq += v * v
	}
	norm := math.Sqrt(sumSq)
	for i := range dim {
		vec[i] /= norm
	}
	return vec
}

func seedHybridBenchmarkStore(tb testing.TB, dbPath string, count, dim int) (*Store, []float64, string) {
	tb.Helper()
	ctx := context.Background()

	targetIdx := count / 2
	targetID := fmt.Sprintf("bench-mem-%04d", targetIdx)
	targetVec := makeUnitVector(dim, targetIdx)

	vecByTitle := make(map[string][]float64, count+2)
	for i := range count {
		title := fmt.Sprintf("Memory entry %04d", i)
		vecByTitle[title] = makeUnitVector(dim, i)
	}
	vecByTitle["semantic target lookup"] = targetVec

	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if vec, ok := vecByTitle[text]; ok {
			return vec, nil
		}
		// buildEmbedText puts title on the first line before "\n\n".
		for i := 0; i < len(text)-1; i++ {
			if text[i] == '\n' && text[i+1] == '\n' {
				if vec, ok := vecByTitle[text[:i]]; ok {
					return vec, nil
				}
				break
			}
		}
		return targetVec, nil
	}}

	st, err := Open(dbPath, emb)
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	// Disable passive dedup during bulk seeding so all distinct test vectors persist.
	st.SetDedupThreshold(0)

	for i := range count {
		scope := "backend"
		if i%3 == 0 {
			scope = "infra"
		}
		tags := []string{"bench"}
		if i == targetIdx {
			tags = append(tags, "target-tag")
		}
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:            fmt.Sprintf("bench-mem-%04d", i),
			Bucket:        "team",
			Scope:         scope,
			Title:         fmt.Sprintf("Memory entry %04d", i),
			Content:       fmt.Sprintf("Detailed operational note number %d for hybrid search cache verification.", i),
			Tags:          tags,
			SourceHarness: "bench",
		})
		if err != nil {
			_ = st.Close()
			tb.Fatalf("seed upsert %d: %v", i, err)
		}
	}

	return st, targetVec, targetID
}

func TestHybridSearchUsesVecCacheAt600Vectors(t *testing.T) {
	ctx := context.Background()
	const (
		numVectors = 600
		dim        = 768
	)

	dbPath := filepath.Join(t.TempDir(), "hybrid600.db")
	st, targetVec, targetID := seedHybridBenchmarkStore(t, dbPath, numVectors, dim)
	defer st.Close()

	// Insert an expired memory with the exact target vector to confirm expiry filtering.
	_, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "expired-exact-match",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "semantic target lookup",
		Content:       "Expired memory with identical vector.",
		Tags:          []string{"bench", "target-tag"},
		SourceHarness: "bench",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("insert expired memory: %v", err)
	}
	_ = targetVec

	// Warm vecCache with one initial search.
	warm, err := st.Search(ctx, SearchParams{
		Query:   "semantic target lookup",
		Bucket:  "team",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("warm Search: %v", err)
	}
	if warm.Mode != "hybrid" || warm.Count != 10 {
		t.Fatalf("expected hybrid mode with 10 results, got mode=%q count=%d", warm.Mode, warm.Count)
	}
	if warm.Results[0].ID != targetID {
		t.Fatalf("expected top match %q, got %q (score=%.6f vec=%.6f)", targetID, warm.Results[0].ID, warm.Results[0].Score, warm.Results[0].VectorScore)
	}
	if warm.Results[0].VectorScore < 0.999 {
		t.Fatalf("expected top vector score ~1.0, got %f", warm.Results[0].VectorScore)
	}
	for _, r := range warm.Results {
		if r.ID == "expired-exact-match" {
			t.Fatalf("expired memory must not appear in hybrid search results")
		}
	}

	// Verify vecCache was populated and used by hybrid search.
	st.mu.RLock()
	loaded := st.vecCacheLoaded
	cachedCount := len(st.vecCacheByID)
	st.mu.RUnlock()
	if !loaded || cachedCount != numVectors+1 {
		t.Fatalf("expected vecCacheLoaded=true with %d cached entries, got loaded=%v count=%d", numVectors+1, loaded, cachedCount)
	}

	// Measure warm hybrid search latency over 20 runs for visibility.
	const runs = 20
	start := time.Now()
	for range runs {
		res, err := st.Search(ctx, SearchParams{
			Query:   "semantic target lookup",
			Bucket:  "team",
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			t.Fatalf("timed Search: %v", err)
		}
		if res.Count != 10 || res.Results[0].ID != targetID {
			t.Fatalf("unexpected timed search top result: %+v", res.Results[0])
		}
	}
	t.Logf("warm hybrid search at %d vectors averaged %v", numVectors, time.Since(start)/runs)

	// Verify Index with query + tag filter uses vecCache and computes exact total.
	idx, err := st.Index(ctx, IndexParams{
		Query:  "semantic target lookup",
		Bucket: "team",
		Tag:    "target-tag",
		Limit:  10,
		Offset: 0,
	})
	if err != nil {
		t.Fatalf("Index with tag: %v", err)
	}
	if idx.Mode != "hybrid" || idx.Total != 1 || idx.Count != 1 || idx.Items[0].ID != targetID {
		t.Fatalf("unexpected tag-filtered hybrid index: %+v", idx)
	}

	// Verify external SQLite deletion refreshes vecCache on the next hybrid search.
	extDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open external sqlite: %v", err)
	}
	if _, err := extDB.Exec("DELETE FROM memories WHERE id = ?", targetID); err != nil {
		_ = extDB.Close()
		t.Fatalf("external delete: %v", err)
	}
	if err := extDB.Close(); err != nil {
		t.Fatalf("close external sqlite: %v", err)
	}

	afterDel, err := st.Search(ctx, SearchParams{
		Query:   "semantic target lookup",
		Bucket:  "team",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search after external delete: %v", err)
	}
	for _, r := range afterDel.Results {
		if r.ID == targetID {
			t.Fatalf("deleted memory %q still appeared after external DB write", targetID)
		}
	}
}

func BenchmarkHybridSearch600Vectors(b *testing.B) {
	ctx := context.Background()
	const (
		numVectors = 600
		dim        = 768
	)

	dbPath := filepath.Join(b.TempDir(), "bench600.db")
	st, _, targetID := seedHybridBenchmarkStore(b, dbPath, numVectors, dim)
	defer st.Close()

	// Warm the in-memory vector cache once before timing steady-state queries.
	warm, err := st.Search(ctx, SearchParams{
		Query:   "semantic target lookup",
		Bucket:  "team",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil || warm.Count != 10 || warm.Results[0].ID != targetID {
		b.Fatalf("warm search failed: err=%v count=%d", err, warm.Count)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := st.Search(ctx, SearchParams{
			Query:   "semantic target lookup",
			Bucket:  "team",
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			b.Fatalf("Search: %v", err)
		}
		if res.Count == 0 || res.Results[0].ID != targetID {
			b.Fatalf("unexpected top result: %+v", res.Results)
		}
	}
}

func TestFloat32VecCacheLifecycle(t *testing.T) {
	ctx := context.Background()

	vec1 := []float64{1, 0, 0, 0}
	vec2 := []float64{0, 1, 0, 0}
	vec3 := []float64{0, 0, 1, 0}
	vec4 := []float64{0, 0, 0, 1}

	failEmbed := false
	embeddings := map[string][]float64{
		"Alpha entry":        vec1,
		"query vec1":         vec1,
		"Alpha updated":      vec2,
		"query vec2":         vec2,
		"Consolidated title": vec3,
		"query vec3":         vec3,
		"Explicit entry":     vec4,
		"Expiring entry":     vec4,
		"query vec4":         vec4,
	}

	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if failEmbed {
			return nil, errors.New("embedder unavailable")
		}
		if v, ok := embeddings[text]; ok {
			return v, nil
		}
		for prefix, v := range embeddings {
			if strings.HasPrefix(text, prefix) {
				return v, nil
			}
		}
		return vec1, nil
	}}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetNowFunc(func() time.Time { return now })

	assertFloat32VecEqual := func(t *testing.T, got []float32, want []float64) {
		t.Helper()
		want32 := vector.ToFloat32(want)
		if len(got) != len(want32) {
			t.Fatalf("cached vec len = %d, want %d", len(got), len(want32))
		}
		for i := range want32 {
			if got[i] != want32[i] {
				t.Fatalf("cached vec[%d] = %v, want %v", i, got[i], want32[i])
			}
		}
	}

	// 1. Add (UpsertMemory create): immediately present in vecCache as []float32 and searchable.
	createdRes, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Alpha entry",
		Content:       "Initial backend note.",
		Tags:          []string{"v1"},
		SourceHarness: "test",
	})
	if err != nil || !created {
		t.Fatalf("UpsertMemory create: created=%v err=%v", created, err)
	}

	st.mu.RLock()
	if !st.vecCacheLoaded {
		st.mu.RUnlock()
		t.Fatalf("expected vecCacheLoaded=true after initial upsert with dedup")
	}
	bs, ok := st.vecCacheByID[createdRes.ID]
	if !ok || bs != (bucketScope{bucket: "team", scope: "backend"}) {
		st.mu.RUnlock()
		t.Fatalf("expected vecCacheByID[%q] = team/backend, got ok=%v bs=%+v", createdRes.ID, ok, bs)
	}
	entry, ok := st.vecCache[bs][createdRes.ID]
	st.mu.RUnlock()
	if !ok {
		t.Fatalf("expected %q in vecCache[%+v]", createdRes.ID, bs)
	}
	var cachedVec []float32 = entry.vec
	var cachedNorm float32 = entry.norm
	assertFloat32VecEqual(t, cachedVec, vec1)
	if math.Abs(float64(cachedNorm)-1.0) > 1e-6 {
		t.Fatalf("cached norm = %v, want 1.0", cachedNorm)
	}

	searchRes, err := st.Search(ctx, SearchParams{
		Query:   "query vec1",
		Bucket:  "team",
		Scope:   "backend",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil || searchRes.Mode != "hybrid" || searchRes.Count != 1 || searchRes.Results[0].ID != createdRes.ID {
		t.Fatalf("expected created memory in hybrid search, got res=%+v err=%v", searchRes, err)
	}

	// Add a second memory with explicit ID while cache is warm: immediately present in vecCache.
	explicitRes, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "explicit-keep",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Explicit entry",
		Content:       "Persists across tests.",
		Tags:          []string{"keep"},
		SourceHarness: "test",
	})
	if err != nil || !created {
		t.Fatalf("UpsertMemory explicit create: created=%v err=%v", created, err)
	}
	st.mu.RLock()
	_, explicitCached := st.vecCacheByID[explicitRes.ID]
	st.mu.RUnlock()
	if !explicitCached {
		t.Fatalf("expected explicit-ID create %q immediately present in vecCache", explicitRes.ID)
	}

	// 2a. Update via UpsertMemory: updates cached []float32 vector and moves (bucket, scope).
	now = now.Add(time.Minute)
	_, created, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            createdRes.ID,
		Bucket:        "personal",
		Scope:         "infra",
		Title:         "Alpha updated",
		Content:       "Moved to personal infra with new vector.",
		Tags:          []string{"v2"},
		SourceHarness: "test",
	})
	if err != nil || created {
		t.Fatalf("UpsertMemory update+move: created=%v err=%v", created, err)
	}

	st.mu.RLock()
	_, stillInOld := st.vecCache[bucketScope{bucket: "team", scope: "backend"}][createdRes.ID]
	newBS, okNew := st.vecCacheByID[createdRes.ID]
	movedEntry, okMoved := st.vecCache[newBS][createdRes.ID]
	st.mu.RUnlock()
	if stillInOld {
		t.Fatalf("expected %q removed from old bucket/scope in vecCache", createdRes.ID)
	}
	if !okNew || !okMoved || newBS != (bucketScope{bucket: "personal", scope: "infra"}) {
		t.Fatalf("expected %q moved to personal/infra, got okNew=%v okMoved=%v bs=%+v", createdRes.ID, okNew, okMoved, newBS)
	}
	assertFloat32VecEqual(t, movedEntry.vec, vec2)

	oldBucketRes, err := st.Search(ctx, SearchParams{
		Query:   "query vec1",
		Bucket:  "team",
		Scope:   "backend",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search old bucket: %v", err)
	}
	for _, r := range oldBucketRes.Results {
		if r.ID == createdRes.ID {
			t.Fatalf("moved memory %q should not match old bucket/scope", createdRes.ID)
		}
	}
	newBucketRes, err := st.Search(ctx, SearchParams{
		Query:   "query vec2",
		Bucket:  "personal",
		Scope:   "infra",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil || newBucketRes.Count != 1 || newBucketRes.Results[0].ID != createdRes.ID {
		t.Fatalf("expected moved memory in personal/infra search, got res=%+v err=%v", newBucketRes, err)
	}

	// 2b. Update via UpsertMemory when embedder fails invalidates (removes) stale vector.
	failEmbed = true
	now = now.Add(time.Minute)
	updFailRes, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            createdRes.ID,
		Bucket:        "personal",
		Scope:         "infra",
		Title:         "Alpha unembedded",
		Content:       "Updated while embedder failed.",
		Tags:          []string{"no-embed"},
		SourceHarness: "test",
	})
	if err != nil || created || updFailRes.Embedded {
		t.Fatalf("UpsertMemory with failed embedder: created=%v embedded=%v err=%v", created, updFailRes.Embedded, err)
	}
	st.mu.RLock()
	_, existsAfterFail := st.vecCacheByID[createdRes.ID]
	_, inBucketAfterFail := st.vecCache[bucketScope{bucket: "personal", scope: "infra"}][createdRes.ID]
	st.mu.RUnlock()
	if existsAfterFail || inBucketAfterFail {
		t.Fatalf("expected stale vector invalidated from vecCache when embedder fails")
	}

	failEmbed = false
	afterInvalidation, err := st.Search(ctx, SearchParams{
		Query:   "query vec2",
		Bucket:  "personal",
		Scope:   "infra",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search after invalidation: %v", err)
	}
	for _, r := range afterInvalidation.Results {
		if r.ID == createdRes.ID {
			t.Fatalf("invalidated memory %q should not match by stale vector", createdRes.ID)
		}
	}

	// 2c. UpdateMemoryConsolidated refreshes vector when embedder succeeds, and metadata when embedder fails.
	now = now.Add(time.Hour)
	wantConsolidatedUpdatedAt := now.Format(time.RFC3339)
	if _, err := st.UpdateMemoryConsolidated(
		ctx,
		createdRes.ID,
		"Consolidated title",
		"Consolidated body with fresh vector.",
		[]string{"consolidated", "fresh"},
		3,
		4,
		nil,
	); err != nil {
		t.Fatalf("UpdateMemoryConsolidated with embedder: %v", err)
	}

	st.mu.RLock()
	consEntry, okCons := st.vecCache[bucketScope{bucket: "personal", scope: "infra"}][createdRes.ID]
	st.mu.RUnlock()
	if !okCons {
		t.Fatalf("expected %q present in vecCache after UpdateMemoryConsolidated", createdRes.ID)
	}
	assertFloat32VecEqual(t, consEntry.vec, vec3)
	if !slices.Equal(consEntry.tags, []string{"consolidated", "fresh"}) {
		t.Fatalf("cached tags = %v, want [consolidated fresh]", consEntry.tags)
	}
	if consEntry.updatedAt != wantConsolidatedUpdatedAt {
		t.Fatalf("cached updatedAt = %q, want %q", consEntry.updatedAt, wantConsolidatedUpdatedAt)
	}

	// Metadata-only UpdateMemoryConsolidated when embedder fails preserves vector and refreshes tags + updatedAt.
	failEmbed = true
	now = now.Add(time.Hour)
	wantMetaUpdatedAt := now.Format(time.RFC3339)
	if _, err := st.UpdateMemoryConsolidated(
		ctx,
		createdRes.ID,
		"Consolidated meta only",
		"Metadata refreshed without new embedding.",
		[]string{"meta-refreshed"},
		4,
		5,
		nil,
	); err != nil {
		t.Fatalf("UpdateMemoryConsolidated metadata only: %v", err)
	}
	failEmbed = false

	st.mu.RLock()
	metaEntry, okMeta := st.vecCache[bucketScope{bucket: "personal", scope: "infra"}][createdRes.ID]
	st.mu.RUnlock()
	if !okMeta {
		t.Fatalf("expected %q to stay in vecCache after metadata-only UpdateMemoryConsolidated", createdRes.ID)
	}
	assertFloat32VecEqual(t, metaEntry.vec, vec3)
	if !slices.Equal(metaEntry.tags, []string{"meta-refreshed"}) {
		t.Fatalf("cached tags = %v, want [meta-refreshed]", metaEntry.tags)
	}
	if metaEntry.updatedAt != wantMetaUpdatedAt {
		t.Fatalf("cached updatedAt = %q, want %q", metaEntry.updatedAt, wantMetaUpdatedAt)
	}

	// 3a. DeleteMemory removes entry from vecCache and search results.
	deleted, err := st.DeleteMemory(ctx, createdRes.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteMemory: deleted=%v err=%v", deleted, err)
	}
	st.mu.RLock()
	_, existsAfterDel := st.vecCacheByID[createdRes.ID]
	_, inBucketAfterDel := st.vecCache[bucketScope{bucket: "personal", scope: "infra"}][createdRes.ID]
	st.mu.RUnlock()
	if existsAfterDel || inBucketAfterDel {
		t.Fatalf("expected %q removed from vecCache after DeleteMemory", createdRes.ID)
	}
	afterDelRes, err := st.Search(ctx, SearchParams{
		Query:   "query vec3",
		Bucket:  "personal",
		Scope:   "infra",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search after DeleteMemory: %v", err)
	}
	if afterDelRes.Count != 0 {
		t.Fatalf("expected 0 results after DeleteMemory, got %+v", afterDelRes.Results)
	}

	// 3b. DeleteExpired removes expired entries from vecCache while keeping live ones.
	expiresSoon := now.Add(10 * time.Minute).Format(time.RFC3339)
	expRes, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "expiring-mem",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Expiring entry",
		Content:       "Will expire shortly.",
		Tags:          []string{"temp"},
		SourceHarness: "test",
		ExpiresAt:     &expiresSoon,
	})
	if err != nil || !created {
		t.Fatalf("UpsertMemory expiring: created=%v err=%v", created, err)
	}
	st.mu.RLock()
	_, expPresentBefore := st.vecCacheByID[expRes.ID]
	st.mu.RUnlock()
	if !expPresentBefore {
		t.Fatalf("expected %q in vecCache before expiry", expRes.ID)
	}

	now = now.Add(time.Hour)
	expiredCount, err := st.DeleteExpired(ctx)
	if err != nil || expiredCount != 1 {
		t.Fatalf("DeleteExpired: count=%d err=%v", expiredCount, err)
	}
	st.mu.RLock()
	_, expPresentAfter := st.vecCacheByID[expRes.ID]
	_, expInBucketAfter := st.vecCache[bucketScope{bucket: "team", scope: "backend"}][expRes.ID]
	_, keepStillPresent := st.vecCacheByID[explicitRes.ID]
	st.mu.RUnlock()
	if expPresentAfter || expInBucketAfter {
		t.Fatalf("expected expired %q removed from vecCache", expRes.ID)
	}
	if !keepStillPresent {
		t.Fatalf("expected non-expired %q to remain in vecCache", explicitRes.ID)
	}
}

// searchViaSQLiteScan is a test-only reference implementation that scans
// embedding_json directly from SQLite, unmarshals each row into []float64,
// and applies the exact same FTS5 + vector RRF ranking as Store.Search.
func searchViaSQLiteScan(ctx context.Context, s *Store, p SearchParams) (SearchResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	scope := strings.TrimSpace(p.Scope)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	qClean := strings.TrimSpace(p.Query)

	ftsLimit := limit * 5
	if ftsLimit < 50 {
		ftsLimit = 50
	}

	var queryVec []float64
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, qClean)
		if err == nil && len(vec) > 0 {
			queryVec = vec
		}
	}
	queryNorm := vector.Norm(queryVec)

	ftsQuery := BuildFTSQuery(qClean)
	whereSQL, whereParams := buildWhereClause(bucket, scope)

	ftsScores := make(map[string]float64)
	vectorScores := make(map[string]float64)
	var ftsRanked []rankedItem
	var vecRanked []rankedItem
	byID := make(map[string]Memory)
	updatedAtByID := make(map[string]string)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rrfK := s.rrfK
	if p.RRFK > 0 {
		rrfK = p.RRFK
	}
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	halfLifeDays := s.recencyHalfLifeDays
	if p.RecencyHalfLifeDays != nil {
		halfLifeDays = *p.RecencyHalfLifeDays
	}
	nowTime := s.now().UTC()
	now := nowTime.Format(time.RFC3339)

	if ftsQuery != "" {
		ftsSQL := `SELECT ` + memoryColsAliased + `,
		                  bm25(memories_fts) AS bm25_rank
		           FROM memories_fts
		           JOIN memories m ON m.id = memories_fts.memory_id
		           WHERE memories_fts MATCH ?` + whereSQL + expiryFilter() + `
		           ORDER BY bm25_rank ASC
		           LIMIT ?`
		args := make([]any, 0, len(whereParams)+3)
		args = append(args, ftsQuery)
		args = append(args, whereParams...)
		args = append(args, now, ftsLimit)

		rows, err := s.db.QueryContext(ctx, ftsSQL, args...)
		if err != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan fts5: %w", err)
		}
		for rows.Next() {
			var (
				m              Memory
				tagsJSON       string
				lastAccessedAt sql.NullString
				expiresAt      sql.NullString
				mentionsJSON   sql.NullString
				verifiedAt     sql.NullString
				relatedID      sql.NullString
				validAt        sql.NullString
				invalidAt      sql.NullString
				archivedAt     sql.NullString
				pinnedInt      int
				lockedUntil    sql.NullString
				bm25Rank       float64
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
				&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &mentionsJSON,
				&m.SourceRef, &m.AuthorProfile, &verifiedAt, &relatedID,
				&m.Tier, &validAt, &invalidAt, &archivedAt,
				&pinnedInt, &lockedUntil, &bm25Rank,
			); err != nil {
				_ = rows.Close()
				return SearchResponse{}, fmt.Errorf("sqlite scan fts5 row: %w", err)
			}
			if m.Tier == "" {
				m.Tier = DefaultTier
			}
			m.Tags = decodeTags(tagsJSON)
			m.Mentions = decodeMentions(mentionsJSON.String)
			if lastAccessedAt.Valid && lastAccessedAt.String != "" {
				val := lastAccessedAt.String
				m.LastAccessedAt = &val
			}
			if expiresAt.Valid && expiresAt.String != "" {
				val := expiresAt.String
				m.ExpiresAt = &val
			}
			if verifiedAt.Valid && verifiedAt.String != "" {
				val := verifiedAt.String
				m.VerifiedAt = &val
			}
			if relatedID.Valid && relatedID.String != "" {
				val := relatedID.String
				m.RelatedID = &val
			}
			if validAt.Valid && validAt.String != "" {
				val := validAt.String
				m.ValidAt = &val
			}
			if invalidAt.Valid && invalidAt.String != "" {
				val := invalidAt.String
				m.InvalidAt = &val
			}
			if archivedAt.Valid && archivedAt.String != "" {
				val := archivedAt.String
				m.ArchivedAt = &val
			}
			m.Pinned = pinnedInt != 0
			if lockedUntil.Valid && lockedUntil.String != "" {
				val := lockedUntil.String
				m.LockedUntil = &val
			}
			rawBM25 := -bm25Rank
			if rawBM25 < 0 {
				rawBM25 = 0
			}
			ftsScores[m.ID] = rawBM25 / (1.0 + rawBM25)
			ftsRanked = append(ftsRanked, rankedItem{
				id:        m.ID,
				score:     rawBM25,
				updatedAt: m.UpdatedAt,
			})
			byID[m.ID] = m
			updatedAtByID[m.ID] = m.UpdatedAt
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan iterate fts5: %w", rowsErr)
		}
	}

	if queryNorm > 0 {
		vecSQL := `SELECT m.id, m.updated_at, m.embedding_json
		           FROM memories m
		           WHERE m.embedding_json IS NOT NULL` + whereSQL + expiryFilter()
		vecArgs := make([]any, 0, len(whereParams)+1)
		vecArgs = append(vecArgs, whereParams...)
		vecArgs = append(vecArgs, now)

		rows, err := s.db.QueryContext(ctx, vecSQL, vecArgs...)
		if err != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan vectors: %w", err)
		}
		for rows.Next() {
			var (
				id        string
				updatedAt string
				embJSON   sql.NullString
			)
			if err := rows.Scan(&id, &updatedAt, &embJSON); err != nil {
				_ = rows.Close()
				return SearchResponse{}, fmt.Errorf("sqlite scan vector row: %w", err)
			}
			if !embJSON.Valid || embJSON.String == "" {
				continue
			}
			var vec []float64
			if err := json.Unmarshal([]byte(embJSON.String), &vec); err != nil || len(vec) == 0 {
				continue
			}
			norm := vector.Norm(vec)
			if norm <= 0 {
				continue
			}
			sim := vector.CosineSimilarityWithNorms(queryVec, queryNorm, vec, norm)
			if sim > 0 {
				vectorScores[id] = sim
				vecRanked = append(vecRanked, rankedItem{
					id:        id,
					score:     sim,
					updatedAt: updatedAt,
				})
				if _, exists := updatedAtByID[id]; !exists {
					updatedAtByID[id] = updatedAt
				}
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan iterate vectors: %w", rowsErr)
		}
	}

	mode := "fts5_only"
	if len(queryVec) > 0 {
		mode = "hybrid"
	}

	bm25Ranks := assignRanks(ftsRanked)
	var vectorRanks map[string]int
	if mode == "hybrid" {
		vectorRanks = assignRanks(vecRanked)
	}

	candidates := make([]scoredCandidate, 0, len(updatedAtByID))
	for id, updatedAt := range updatedAtByID {
		var rrfScore float64
		if rank, ok := bm25Ranks[id]; ok {
			rrfScore += 1.0 / float64(rrfK+rank)
		}
		if mode == "hybrid" {
			if rank, ok := vectorRanks[id]; ok {
				rrfScore += 1.0 / float64(rrfK+rank)
			}
		}
		if rrfScore <= 0 {
			continue
		}
		combined := rrfScore
		if halfLifeDays > 0 {
			if updatedTime, err := parseRFC3339(updatedAt); err == nil {
				ageDays := nowTime.Sub(updatedTime).Hours() / 24.0
				combined = applyRecencyWeight(rrfScore, ageDays, halfLifeDays)
			}
		}
		candidates = append(candidates, scoredCandidate{
			id:          id,
			updatedAt:   updatedAt,
			combined:    combined,
			ftsScore:    ftsScores[id],
			vectorScore: vectorScores[id],
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].combined != candidates[j].combined {
			return candidates[i].combined > candidates[j].combined
		}
		if candidates[i].updatedAt != candidates[j].updatedAt {
			return candidates[i].updatedAt > candidates[j].updatedAt
		}
		return candidates[i].id < candidates[j].id
	})

	window := sliceWindow(candidates, 0, limit)
	missingIDs := make([]string, 0, len(window))
	for _, c := range window {
		if _, ok := byID[c.id]; !ok {
			missingIDs = append(missingIDs, c.id)
		}
	}
	if len(missingIDs) > 0 {
		placeholders := strings.Repeat("?,", len(missingIDs))
		placeholders = placeholders[:len(placeholders)-1]
		fetchSQL := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE m.id IN (` + placeholders + `)` + expiryFilter()
		fetchArgs := make([]any, 0, len(missingIDs)+1)
		for _, id := range missingIDs {
			fetchArgs = append(fetchArgs, id)
		}
		fetchArgs = append(fetchArgs, now)

		rows, err := s.db.QueryContext(ctx, fetchSQL, fetchArgs...)
		if err != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan fetch top-k: %w", err)
		}
		for rows.Next() {
			mem, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return SearchResponse{}, fmt.Errorf("sqlite scan top-k row: %w", scanErr)
			}
			byID[mem.ID] = mem
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return SearchResponse{}, fmt.Errorf("sqlite scan iterate top-k: %w", rowsErr)
		}
	}

	results := make([]SearchResult, 0, len(window))
	for _, c := range window {
		m, ok := byID[c.id]
		if !ok {
			continue
		}
		results = append(results, SearchResult{
			ID:            m.ID,
			Bucket:        m.Bucket,
			Scope:         m.Scope,
			Title:         m.Title,
			Content:       m.Content,
			Tags:          m.Tags,
			Mentions:      m.Mentions,
			SourceHarness: m.SourceHarness,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Score:         round6(c.combined),
			FTSScore:      round6(c.ftsScore),
			VectorScore:   round6(c.vectorScore),
		})
	}

	return SearchResponse{
		Query:   qClean,
		Mode:    mode,
		Count:   len(results),
		Results: results,
	}, nil
}

func TestFloat32VecCacheMatchesSQLiteScanTopK(t *testing.T) {
	ctx := context.Background()
	const (
		numVectors = 600
		dim        = 768
		topK       = 10
	)

	dbPath := filepath.Join(t.TempDir(), "parity600.db")
	st, _, _ := seedHybridBenchmarkStore(t, dbPath, numVectors, dim)
	defer st.Close()

	// Warm vecCache once.
	if _, err := st.Search(ctx, SearchParams{
		Query:   "semantic target lookup",
		Bucket:  "team",
		Limit:   topK,
		NoTrack: true,
	}); err != nil {
		t.Fatalf("warm Search: %v", err)
	}

	halfLife := 7.0
	queries := []struct {
		name   string
		params SearchParams
	}{
		{
			name: "vector_only_all_scopes",
			params: SearchParams{
				Query:   "semantic target lookup",
				Bucket:  "team",
				Limit:   topK,
				NoTrack: true,
			},
		},
		{
			name: "vector_only_backend_scope",
			params: SearchParams{
				Query:   "semantic target lookup",
				Bucket:  "team",
				Scope:   "backend",
				Limit:   topK,
				NoTrack: true,
			},
		},
		{
			name: "vector_only_infra_scope",
			params: SearchParams{
				Query:   "semantic target lookup",
				Bucket:  "team",
				Scope:   "infra",
				Limit:   topK,
				NoTrack: true,
			},
		},
		{
			name: "hybrid_fts_and_vector_all_scopes",
			params: SearchParams{
				Query:   "Memory entry 0123",
				Bucket:  "team",
				Limit:   topK,
				NoTrack: true,
			},
		},
		{
			name: "hybrid_fts_and_vector_with_recency_and_rrf_k",
			params: SearchParams{
				Query:               "Memory entry 0042",
				Bucket:              "team",
				Scope:               "infra",
				Limit:               topK,
				NoTrack:             true,
				RRFK:                20,
				RecencyHalfLifeDays: &halfLife,
			},
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			cachedRes, err := st.Search(ctx, tc.params)
			if err != nil {
				t.Fatalf("vecCache Search: %v", err)
			}
			scanRes, err := searchViaSQLiteScan(ctx, st, tc.params)
			if err != nil {
				t.Fatalf("SQLiteScan Search: %v", err)
			}
			if cachedRes.Mode != scanRes.Mode {
				t.Fatalf("mode mismatch: vecCache=%q sqliteScan=%q", cachedRes.Mode, scanRes.Mode)
			}
			if cachedRes.Count != topK || scanRes.Count != topK {
				t.Fatalf("expected %d results, got vecCache=%d sqliteScan=%d", topK, cachedRes.Count, scanRes.Count)
			}
			for i := range topK {
				got := cachedRes.Results[i]
				want := scanRes.Results[i]
				if got.ID != want.ID {
					t.Fatalf("rank %d ID mismatch: vecCache=%q (score=%.6f vec=%.6f) vs sqliteScan=%q (score=%.6f vec=%.6f)",
						i, got.ID, got.Score, got.VectorScore, want.ID, want.Score, want.VectorScore)
				}
				if math.Abs(got.VectorScore-want.VectorScore) > 1e-4 {
					t.Fatalf("rank %d (%s) vector score drift: vecCache=%.6f sqliteScan=%.6f",
						i, got.ID, got.VectorScore, want.VectorScore)
				}
				if math.Abs(got.Score-want.Score) > 1e-5 {
					t.Fatalf("rank %d (%s) combined score drift: vecCache=%.6f sqliteScan=%.6f",
						i, got.ID, got.Score, want.Score)
				}
			}
		})
	}
}

func BenchmarkSearchFloat32VecCacheVsSQLiteScan(b *testing.B) {
	ctx := context.Background()
	const (
		numVectors = 600
		dim        = 768
		topK       = 10
	)

	dbPath := filepath.Join(b.TempDir(), "bench_compare600.db")
	st, _, targetID := seedHybridBenchmarkStore(b, dbPath, numVectors, dim)
	defer st.Close()

	params := SearchParams{
		Query:   "semantic target lookup",
		Bucket:  "team",
		Limit:   topK,
		NoTrack: true,
	}

	// Warm the float32 vecCache and verify parity before benchmarking.
	warmCached, err := st.Search(ctx, params)
	if err != nil || warmCached.Count != topK || warmCached.Results[0].ID != targetID {
		b.Fatalf("warm vecCache search failed: err=%v count=%d", err, warmCached.Count)
	}
	warmScan, err := searchViaSQLiteScan(ctx, st, params)
	if err != nil || warmScan.Count != topK || warmScan.Results[0].ID != targetID {
		b.Fatalf("warm sqlite scan failed: err=%v count=%d", err, warmScan.Count)
	}
	for i := range topK {
		if warmCached.Results[i].ID != warmScan.Results[i].ID {
			b.Fatalf("top-K mismatch at rank %d: vecCache=%q sqliteScan=%q",
				i, warmCached.Results[i].ID, warmScan.Results[i].ID)
		}
	}

	b.Run("Float32VecCache", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := st.Search(ctx, params)
			if err != nil {
				b.Fatalf("Search: %v", err)
			}
			if res.Count != topK || res.Results[0].ID != targetID {
				b.Fatalf("unexpected top result: %+v", res.Results)
			}
		}
	})

	b.Run("SQLiteScan", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := searchViaSQLiteScan(ctx, st, params)
			if err != nil {
				b.Fatalf("searchViaSQLiteScan: %v", err)
			}
			if res.Count != topK || res.Results[0].ID != targetID {
				b.Fatalf("unexpected top result: %+v", res.Results)
			}
		}
	})
}
