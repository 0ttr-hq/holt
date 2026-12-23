package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type mockEmbedder struct {
	fn func(ctx context.Context, text string) ([]float64, error)
}

func (m mockEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	return m.fn(ctx, text)
}

func deterministicVector(text string) []float64 {
	lower := strings.ToLower(text)
	vec := []float64{0.05, 0.05, 0.05, 0.05}
	for _, w := range []string{"sqlite", "database", "storage", "fts5", "index", "sql"} {
		if strings.Contains(lower, w) {
			vec[0] += 1.0
			break
		}
	}
	for _, w := range []string{"deploy", "terraform", "infra", "server", "docker"} {
		if strings.Contains(lower, w) {
			vec[1] += 1.0
			break
		}
	}
	for _, w := range []string{"language", "tone", "phonics", "pronunciation", "speech"} {
		if strings.Contains(lower, w) {
			vec[2] += 1.0
			break
		}
	}
	for _, w := range []string{"invoice", "billing", "revenue", "budget"} {
		if strings.Contains(lower, w) {
			vec[3] += 1.0
			break
		}
	}
	return vec
}

func TestBuildFTSQuery(t *testing.T) {
	got := BuildFTSQuery("backend-api: OR NOT (test) test")
	want := `"backend" OR "api" OR "OR" OR "NOT" OR "test"`
	if got != want {
		t.Fatalf("BuildFTSQuery() = %q, want %q", got, want)
	}
	if empty := BuildFTSQuery("   !!! ---   "); empty != "" {
		t.Fatalf("expected empty query for punctuation, got %q", empty)
	}
}

func TestMakeSummary(t *testing.T) {
	short := MakeSummary("hello   \n\t  world")
	if short != "hello world" {
		t.Fatalf("unexpected short summary: %q", short)
	}

	long := strings.Repeat("a", 200)
	trunc := MakeSummary(long)
	if !strings.HasSuffix(trunc, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", trunc)
	}
	if utf8.RuneCountInString(trunc) != 163 {
		t.Fatalf("expected 163 runes (160 + ...), got %d", utf8.RuneCountInString(trunc))
	}
}

func TestLegacySchemaMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	legacyDDL := []string{
		`CREATE TABLE memories (
			id TEXT PRIMARY KEY,
			bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
			scope TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tags_json TEXT NOT NULL,
			source_harness TEXT NOT NULL,
			embedding_json TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope)`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, embedding_json, created_at, updated_at)
		 VALUES ('legacy-1', 'team', 'backend', 'Legacy note', 'Migrated cleanly from Python', '["migration"]', 'legacy', NULL, '2025-01-01T00:00:00Z', '2025-01-01T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('legacy-1', 'Legacy note', 'Migrated cleanly from Python', 'migration', 'backend')`,
	}
	for _, stmt := range legacyDDL {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("exec legacy ddl: %v", err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	ctx := context.Background()
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer st.Close()

	mem, err := st.GetMemory(ctx, "legacy-1", "test")
	if err != nil {
		t.Fatalf("GetMemory legacy-1: %v", err)
	}
	if mem.Title != "Legacy note" || mem.OccurrenceCount != 1 || mem.AccessCount != 1 {
		t.Fatalf("unexpected migrated memory: %+v", mem)
	}
	if mem.CreatedAt != "2025-01-01T00:00:00Z" {
		t.Fatalf("created_at not preserved: %s", mem.CreatedAt)
	}

	upserted, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "legacy-1",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Legacy note v2",
		Content:       "Updated after migration",
		Tags:          []string{"migration"},
		SourceHarness: "cli",
	})
	if err != nil {
		t.Fatalf("UpsertMemory after migration: %v", err)
	}
	if created {
		t.Fatalf("expected created=false on existing legacy ID")
	}
	if upserted.OccurrenceCount != 2 || upserted.CreatedAt != "2025-01-01T00:00:00Z" {
		t.Fatalf("unexpected upsert after migration: %+v", upserted)
	}
}

func TestHybridSearchAndFallback(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		return deterministicVector(text), nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mem-both",
		Bucket:        "team",
		Scope:         "docs",
		Title:         "Language pronunciation guide",
		Content:       "Pronunciation and tone contour reference.",
		Tags:          []string{"language"},
		SourceHarness: "agent-a",
	})
	if err != nil {
		t.Fatalf("upsert mem-both: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mem-semantic",
		Bucket:        "team",
		Scope:         "docs",
		Title:         "Phonics tone contours",
		Content:       "Speech rhythm and five tone marks.",
		Tags:          []string{"phonics"},
		SourceHarness: "agent-b",
	})
	if err != nil {
		t.Fatalf("upsert mem-semantic: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mem-billing",
		Bucket:        "team",
		Scope:         "finance",
		Title:         "Monthly invoice checklist",
		Content:       "Billing reconciliation and revenue report.",
		Tags:          []string{"billing"},
		SourceHarness: "agent-c",
	})
	if err != nil {
		t.Fatalf("upsert mem-billing: %v", err)
	}

	res, err := st.Search(ctx, SearchParams{
		Query:  "language pronunciation",
		Bucket: "team",
		Limit:  5,
	})
	if err != nil {
		t.Fatalf("Search hybrid: %v", err)
	}
	if res.Mode != "hybrid" {
		t.Fatalf("expected hybrid mode, got %q", res.Mode)
	}
	if len(res.Results) < 2 || res.Results[0].ID != "mem-both" {
		t.Fatalf("expected mem-both first, got %+v", res.Results)
	}
	if res.Results[0].FTSScore <= 0 || res.Results[0].VectorScore <= 0.9 {
		t.Fatalf("unexpected hybrid scores: %+v", res.Results[0])
	}

	idxSemantic, idxBilling := -1, -1
	for i, r := range res.Results {
		if r.ID == "mem-semantic" {
			idxSemantic = i
		}
		if r.ID == "mem-billing" {
			idxBilling = i
		}
	}
	if idxSemantic == -1 || (idxBilling != -1 && idxSemantic > idxBilling) {
		t.Fatalf("expected semantic match to outrank unrelated billing: results=%+v", res.Results)
	}

	// Fallback when embedder fails
	failStore, err := Open(":memory:", mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return nil, errors.New("connection refused")
	}})
	if err != nil {
		t.Fatalf("Open failStore: %v", err)
	}
	defer failStore.Close()

	rec, created, err := failStore.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "myproject",
		Title:         "Fallback note",
		Content:       "SQLite FTS5 serves queries when Ollama is offline.",
		Tags:          []string{"sqlite", "resilience"},
		SourceHarness: "test",
	})
	if err != nil || !created || rec.Embedded {
		t.Fatalf("expected created=true embedded=false, got rec=%+v created=%v err=%v", rec, created, err)
	}

	fb, err := failStore.Search(ctx, SearchParams{Query: "offline resilience", Bucket: "team", Limit: 5})
	if err != nil {
		t.Fatalf("fallback search: %v", err)
	}
	if fb.Mode != "fts5_only" || fb.Count != 1 || fb.Results[0].ID != rec.ID {
		t.Fatalf("unexpected fallback result: %+v", fb)
	}
	if fb.Results[0].FTSScore <= 0 || fb.Results[0].VectorScore != 0 {
		t.Fatalf("unexpected fallback scores: %+v", fb.Results[0])
	}
}

func TestTwoPhaseIndexBatchAndAnalytics(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	longBody := strings.Repeat("architecture detail ", 20)
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "m1",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "API gateway",
		Content:       longBody,
		Tags:          []string{"api", "gateway"},
		SourceHarness: "cli",
	})
	if err != nil {
		t.Fatalf("upsert m1: %v", err)
	}
	// Upsert m1 twice more so occurrence_count = 3.
	for range 2 {
		_, _, err = st.UpsertMemory(ctx, UpsertInput{
			ID:            "m1",
			Bucket:        "team",
			Scope:         "backend",
			Title:         "API gateway",
			Content:       longBody,
			Tags:          []string{"api", "gateway"},
			SourceHarness: "cli",
		})
		if err != nil {
			t.Fatalf("re-upsert m1: %v", err)
		}
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "m2",
		Bucket:        "personal",
		Scope:         "global",
		Title:         "Editor setup",
		Content:       "Use gofmt on save.",
		Tags:          []string{"prefs"},
		SourceHarness: "editor",
	})
	if err != nil {
		t.Fatalf("upsert m2: %v", err)
	}

	// Phase 1: index with tag filter should not increment access_count.
	idx, err := st.Index(ctx, IndexParams{
		Bucket: "team",
		Tag:    "gateway",
		Limit:  10,
		Offset: 0,
	})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if idx.Total != 1 || idx.Count != 1 || idx.Items[0].ID != "m1" {
		t.Fatalf("unexpected index result: %+v", idx)
	}
	if idx.Items[0].AccessCount != 0 || idx.Items[0].OccurrenceCount != 3 {
		t.Fatalf("unexpected counts on index item: %+v", idx.Items[0])
	}
	if !strings.HasSuffix(idx.Items[0].Summary, "...") || idx.Items[0].Score != nil {
		t.Fatalf("expected truncated summary and nil score: %+v", idx.Items[0])
	}

	// Phase 2: get single + batch.
	got, err := st.GetMemory(ctx, "m1", "agent-1")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if got.AccessCount != 1 || got.LastAccessedAt == nil {
		t.Fatalf("expected access_count=1 and last_accessed_at set: %+v", got)
	}

	batch, err := st.BatchGetMemories(ctx, []string{"m1", "m2", "does-not-exist"}, "agent-1")
	if err != nil {
		t.Fatalf("BatchGetMemories: %v", err)
	}
	if batch.Count != 2 || len(batch.Missing) != 1 || batch.Missing[0] != "does-not-exist" {
		t.Fatalf("unexpected batch result: %+v", batch)
	}

	// Analytics
	analytics, err := st.Analytics(ctx, AnalyticsParams{Limit: 10})
	if err != nil {
		t.Fatalf("Analytics: %v", err)
	}
	if analytics.TotalMemories != 2 {
		t.Fatalf("expected 2 total memories, got %d", analytics.TotalMemories)
	}
	// 3 upserts (m1) + 1 upsert (m2) + 1 get (m1) + 2 batch gets (m1, m2) = 7 access_log entries
	if analytics.TotalAccesses != 7 {
		t.Fatalf("expected 7 total accesses, got %d", analytics.TotalAccesses)
	}
	if analytics.ByBucket["team"] != 1 || analytics.ByBucket["personal"] != 1 {
		t.Fatalf("unexpected by_bucket: %+v", analytics.ByBucket)
	}
	if len(analytics.LoRACandidates) != 2 || analytics.LoRACandidates[0].ID != "m1" {
		t.Fatalf("expected m1 top lora candidate, got %+v", analytics.LoRACandidates)
	}
	if analytics.LoRACandidates[0].Content != strings.TrimSpace(longBody) {
		t.Fatalf("expected full content in lora candidate")
	}

	// Future `since` filter yields zero accesses.
	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	filtered, err := st.Analytics(ctx, AnalyticsParams{Since: future, Limit: 10})
	if err != nil {
		t.Fatalf("Analytics with future since: %v", err)
	}
	if filtered.TotalAccesses != 0 || len(filtered.RecentAccesses) != 0 {
		t.Fatalf("expected 0 accesses since future, got %+v", filtered)
	}
}

func TestConcurrentWritesNoSQLiteBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ctx := context.Background()
			_, _, err := st.UpsertMemory(ctx, UpsertInput{
				Bucket:        "team",
				Scope:         "myproject",
				Title:         "Concurrent note",
				Content:       "Testing WAL write serialization under concurrency.",
				Tags:          []string{"wal", "test"},
				SourceHarness: "worker",
			})
			if err != nil {
				errs <- err
				return
			}
			if _, err := st.Search(ctx, SearchParams{Query: "concurrency", Limit: 5}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent operation failed: %v", err)
	}

	cnt, err := st.Count(context.Background())
	if err != nil || cnt != workers {
		t.Fatalf("expected %d memories, got cnt=%d err=%v", workers, cnt, err)
	}
}

func TestNamespaceFiltering(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create memories in different namespaces.
	for _, ns := range []string{"alpha", "clara", "default"} {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:        "personal",
			Namespace:     ns,
			Scope:         "notes",
			Title:         "Note from " + ns,
			Content:       "This note belongs to namespace " + ns,
			Tags:          []string{"test"},
			SourceHarness: "test",
		})
		if err != nil {
			t.Fatalf("UpsertMemory ns=%s: %v", ns, err)
		}
	}

	// Search without namespace filter: should return all 3.
	res, err := st.Search(ctx, SearchParams{Query: "namespace", Limit: 10})
	if err != nil {
		t.Fatalf("Search all: %v", err)
	}
	if res.Count != 3 {
		t.Fatalf("expected 3 results without namespace filter, got %d", res.Count)
	}

	// Search with namespace filter: should return only 1.
	res, err = st.Search(ctx, SearchParams{Query: "namespace", Namespace: "clara", Limit: 10})
	if err != nil {
		t.Fatalf("Search ns=clara: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("expected 1 result for namespace=clara, got %d", res.Count)
	}
	if res.Results[0].Namespace != "clara" {
		t.Fatalf("expected namespace=clara, got %q", res.Results[0].Namespace)
	}

	// Index without namespace filter: should return all 3.
	idx, err := st.Index(ctx, IndexParams{Limit: 10})
	if err != nil {
		t.Fatalf("Index all: %v", err)
	}
	if idx.Total != 3 {
		t.Fatalf("expected 3 total in index without namespace filter, got %d", idx.Total)
	}

	// Index with namespace filter: should return only 1.
	idx, err = st.Index(ctx, IndexParams{Namespace: "alpha", Limit: 10})
	if err != nil {
		t.Fatalf("Index ns=alpha: %v", err)
	}
	if idx.Total != 1 {
		t.Fatalf("expected 1 total for namespace=alpha, got %d", idx.Total)
	}
	if idx.Items[0].Namespace != "alpha" {
		t.Fatalf("expected namespace=alpha, got %q", idx.Items[0].Namespace)
	}
}

func TestNamespaceDefaultValue(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Upsert without namespace should default to "default".
	res, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "personal",
		Scope:         "notes",
		Title:         "No namespace set",
		Content:       "Should default to default namespace",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}
	if res.Namespace != "default" {
		t.Fatalf("expected namespace=default, got %q", res.Namespace)
	}

	mem, err := st.GetMemory(ctx, res.ID, "test")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if mem.Namespace != "default" {
		t.Fatalf("expected namespace=default from get, got %q", mem.Namespace)
	}
}

func TestImportanceComputation(t *testing.T) {
	now := time.Now().UTC()
	w := DefaultImportanceWeights()

	// Freshly created memory: access_count=0, occurrence_count=1, never accessed.
	imp0 := ComputeImportance(0, 1, nil, now, w)
	if imp0 <= 0 {
		t.Fatalf("expected positive importance for new memory, got %f", imp0)
	}

	// Memory accessed recently: should have higher importance.
	recent := now.Add(-1 * time.Hour).Format(time.RFC3339)
	impRecent := ComputeImportance(5, 3, &recent, now, w)

	// Memory accessed long ago: should have lower importance.
	old := now.Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	impOld := ComputeImportance(5, 3, &old, now, w)

	if impRecent <= impOld {
		t.Fatalf("expected recently accessed > old accessed: recent=%f old=%f", impRecent, impOld)
	}

	// Higher access count: should have higher importance.
	impHigh := ComputeImportance(100, 1, &recent, now, w)
	impLow := ComputeImportance(1, 1, &recent, now, w)
	if impHigh <= impLow {
		t.Fatalf("expected high access > low access: high=%f low=%f", impHigh, impLow)
	}
}

func TestImportanceInAPIResponses(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	res, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "personal",
		Scope:         "notes",
		Title:         "Test importance",
		Content:       "Check that importance appears in responses",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}
	if res.Importance <= 0 {
		t.Fatalf("expected positive importance in upsert result, got %f", res.Importance)
	}

	mem, err := st.GetMemory(ctx, res.ID, "test")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if mem.Importance <= 0 {
		t.Fatalf("expected positive importance in get result, got %f", mem.Importance)
	}

	// Search should include importance.
	sr, err := st.Search(ctx, SearchParams{Query: "importance", Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if sr.Count != 1 {
		t.Fatalf("expected 1 search result, got %d", sr.Count)
	}
	if sr.Results[0].Importance <= 0 {
		t.Fatalf("expected positive importance in search result, got %f", sr.Results[0].Importance)
	}

	// Index should include importance.
	ir, err := st.Index(ctx, IndexParams{Limit: 10})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if ir.Items[0].Importance <= 0 {
		t.Fatalf("expected positive importance in index item, got %f", ir.Items[0].Importance)
	}
}

func TestImportanceRecomputedOnAccess(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	res, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "personal",
		Scope:         "notes",
		Title:         "Track importance changes",
		Content:       "Importance should increase on access",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}
	initialImportance := res.Importance

	// Access it several times to increase importance.
	for i := 0; i < 5; i++ {
		_, err = st.GetMemory(ctx, res.ID, "test")
		if err != nil {
			t.Fatalf("GetMemory #%d: %v", i, err)
		}
	}

	mem, err := st.GetMemory(ctx, res.ID, "test")
	if err != nil {
		t.Fatalf("GetMemory final: %v", err)
	}
	if mem.Importance <= initialImportance {
		t.Fatalf("expected importance to increase after access: initial=%f final=%f", initialImportance, mem.Importance)
	}
}

func TestSearchSortByImportance(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create two memories with different importance.
	r1, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "personal",
		Scope:         "notes",
		Title:         "Low importance item",
		Content:       "This item has low importance for sorting test",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory 1: %v", err)
	}

	r2, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "personal",
		Scope:         "notes",
		Title:         "High importance item",
		Content:       "This item has high importance for sorting test",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory 2: %v", err)
	}

	// Access the second memory many times to boost its importance.
	for i := 0; i < 20; i++ {
		_, _ = st.GetMemory(ctx, r2.ID, "test")
	}

	// Sort by importance: the high-access memory should be first.
	sr, err := st.Search(ctx, SearchParams{
		Query:            "importance sorting test",
		Limit:            10,
		SortByImportance: true,
	})
	if err != nil {
		t.Fatalf("Search sort=importance: %v", err)
	}
	if sr.Count < 2 {
		t.Fatalf("expected at least 2 results, got %d", sr.Count)
	}
	if sr.Results[0].ID != r2.ID {
		t.Fatalf("expected high-access memory first when sort=importance, got ID=%s (wanted %s). imp[0]=%f imp[1]=%f",
			sr.Results[0].ID, r2.ID, sr.Results[0].Importance, sr.Results[1].Importance)
	}

	_ = r1 // suppress unused
}

func TestImportanceBoostInSearch(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	r1, _, _ := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Scope: "notes",
		Title: "Boost test low", Content: "importance boost test item",
		SourceHarness: "test",
	})
	r2, _, _ := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Scope: "notes",
		Title: "Boost test high", Content: "importance boost test item",
		SourceHarness: "test",
	})

	// Heavily access r2 to boost its importance.
	for i := 0; i < 20; i++ {
		_, _ = st.GetMemory(ctx, r2.ID, "test")
	}

	// Search with high importance_boost; the high-importance item should rank first.
	sr, err := st.Search(ctx, SearchParams{
		Query: "boost test item", Limit: 10, ImportanceBoost: 10.0,
	})
	if err != nil {
		t.Fatalf("Search with importance_boost: %v", err)
	}
	if sr.Count < 2 {
		t.Fatalf("expected at least 2 results, got %d", sr.Count)
	}
	if sr.Results[0].ID != r2.ID {
		t.Fatalf("expected high-importance memory first with boost, got %s (wanted %s)",
			sr.Results[0].ID, r2.ID)
	}

	_ = r1
}

func TestGetMemoryReturnsUpdatedImportance(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	res, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Scope: "notes",
		Title: "Importance freshness", Content: "Verify importance not stale after Get",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	mem, err := st.GetMemory(ctx, res.ID, "test")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}

	// Returned importance must reflect the incremented access_count.
	expected := ComputeImportance(1, 1, mem.LastAccessedAt, time.Now().UTC(), DefaultImportanceWeights())
	if mem.Importance != expected {
		t.Fatalf("GetMemory stale importance: got %f, expected %f", mem.Importance, expected)
	}
}

func TestBatchGetReturnsUpdatedImportance(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	res, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Scope: "notes",
		Title: "Batch importance freshness", Content: "Verify batch importance not stale",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	batch, err := st.BatchGetMemories(ctx, []string{res.ID}, "test")
	if err != nil {
		t.Fatalf("BatchGetMemories: %v", err)
	}
	if batch.Count != 1 {
		t.Fatalf("expected 1, got %d", batch.Count)
	}

	mem := batch.Memories[0]
	expected := ComputeImportance(1, 1, mem.LastAccessedAt, time.Now().UTC(), DefaultImportanceWeights())
	if mem.Importance != expected {
		t.Fatalf("BatchGetMemories stale importance: got %f, expected %f", mem.Importance, expected)
	}
}

func TestAnalyticsNamespaceFiltering(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	r1, _, _ := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Namespace: "ns1", Scope: "notes",
		Title: "NS1", Content: "Namespace one", SourceHarness: "test",
	})
	r2, _, _ := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Namespace: "ns2", Scope: "notes",
		Title: "NS2", Content: "Namespace two", SourceHarness: "test",
	})

	for i := 0; i < 3; i++ {
		_, _ = st.GetMemory(ctx, r1.ID, "test")
	}
	_, _ = st.GetMemory(ctx, r2.ID, "test")

	analytics, err := st.Analytics(ctx, AnalyticsParams{Namespace: "ns1", Limit: 10})
	if err != nil {
		t.Fatalf("Analytics ns1: %v", err)
	}
	if analytics.TotalMemories != 1 {
		t.Fatalf("expected 1 memory for ns1, got %d", analytics.TotalMemories)
	}
	// 1 upsert access + 3 get accesses = 4 total for ns1.
	if analytics.TotalAccesses != 4 {
		t.Fatalf("expected 4 accesses for ns1, got %d", analytics.TotalAccesses)
	}

	all, err := st.Analytics(ctx, AnalyticsParams{Limit: 10})
	if err != nil {
		t.Fatalf("Analytics all: %v", err)
	}
	// ns1: 1 upsert + 3 get = 4; ns2: 1 upsert + 1 get = 2; total = 6.
	if all.TotalAccesses != 6 {
		t.Fatalf("expected 6 total accesses, got %d", all.TotalAccesses)
	}
}
