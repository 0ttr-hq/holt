package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
				Title:         fmt.Sprintf("Concurrent note %d", n),
				Content:       fmt.Sprintf("Testing WAL write serialization worker %d.", n),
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

func TestContentHashDeterministic(t *testing.T) {
	h1 := ContentHash("My Title", "My Content")
	h2 := ContentHash("My Title", "My Content")
	if h1 != h2 {
		t.Fatalf("expected identical hashes, got %q and %q", h1, h2)
	}
	if len(h1) != 64 {
		t.Fatalf("expected 64-char hex hash, got len=%d", len(h1))
	}

	// Case-insensitive normalization
	h3 := ContentHash("MY TITLE", "MY CONTENT")
	if h1 != h3 {
		t.Fatalf("expected case-insensitive match, got %q vs %q", h1, h3)
	}

	// Different content = different hash
	h4 := ContentHash("Other Title", "Other Content")
	if h1 == h4 {
		t.Fatalf("expected different hashes for different content")
	}
}

func TestContentDeduplication(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// First insert: creates a new record
	res1, created1, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "SQLite WAL mode",
		Content:       "Use WAL mode for concurrent reads.",
		Tags:          []string{"sqlite"},
		SourceHarness: "agent-a",
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if !created1 {
		t.Fatalf("expected first insert to be created=true")
	}
	if res1.Deduplicated {
		t.Fatalf("expected first insert not to be deduplicated")
	}
	if res1.OccurrenceCount != 1 {
		t.Fatalf("expected occurrence_count=1, got %d", res1.OccurrenceCount)
	}
	if res1.ContentHash == "" {
		t.Fatalf("expected content_hash to be set")
	}

	// Second insert with same content (no ID): should deduplicate
	res2, created2, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "SQLite WAL mode",
		Content:       "Use WAL mode for concurrent reads.",
		Tags:          []string{"sqlite"},
		SourceHarness: "agent-b",
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if created2 {
		t.Fatalf("expected dedup merge, got created=true")
	}
	if !res2.Deduplicated {
		t.Fatalf("expected deduplicated=true")
	}
	if res2.ID != res1.ID {
		t.Fatalf("expected dedup to reuse ID %q, got %q", res1.ID, res2.ID)
	}
	if res2.OccurrenceCount != 2 {
		t.Fatalf("expected occurrence_count=2, got %d", res2.OccurrenceCount)
	}

	// Should still be only 1 record
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("expected 1 memory, got %d (err=%v)", cnt, err)
	}

	// Third insert: same content but case variation should also dedup
	res3, created3, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "SQLITE WAL MODE",
		Content:       "USE WAL MODE FOR CONCURRENT READS.",
		Tags:          []string{"sqlite"},
		SourceHarness: "agent-c",
	})
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	if created3 || !res3.Deduplicated || res3.OccurrenceCount != 3 {
		t.Fatalf("expected dedup with occ=3, got created=%v dedup=%v occ=%d", created3, res3.Deduplicated, res3.OccurrenceCount)
	}
}

func TestDedupDifferentScopeAllowsSameContent(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Insert into scope-a
	res1, created1, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "scope-a",
		Title:         "Common fact",
		Content:       "Water boils at 100C.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil || !created1 {
		t.Fatalf("first insert: err=%v created=%v", err, created1)
	}

	// Same content, different scope: should create a new record (no dedup)
	res2, created2, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "scope-b",
		Title:         "Common fact",
		Content:       "Water boils at 100C.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil || !created2 {
		t.Fatalf("second insert: err=%v created=%v", err, created2)
	}
	if res2.Deduplicated {
		t.Fatalf("different scope should not deduplicate")
	}
	if res1.ID == res2.ID {
		t.Fatalf("expected different IDs for different scopes")
	}

	cnt, err := st.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 memories, got %d", cnt)
	}
}

func TestLegacyDBWithDuplicatesMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-dupes.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	// Create a legacy schema (no content_hash, no occurrence_count columns).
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
		// Insert duplicate rows with identical title+content in the same bucket+scope.
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, created_at, updated_at)
		 VALUES ('dup-1', 'team', 'backend', 'WAL mode', 'Enable WAL mode.', '["wal"]', 'cli', '2025-01-01T00:00:00Z', '2025-06-01T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('dup-1', 'WAL mode', 'Enable WAL mode.', 'wal', 'backend')`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, created_at, updated_at)
		 VALUES ('dup-2', 'team', 'backend', 'WAL mode', 'Enable WAL mode.', '["wal"]', 'agent', '2025-02-01T00:00:00Z', '2025-07-01T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('dup-2', 'WAL mode', 'Enable WAL mode.', 'wal', 'backend')`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, created_at, updated_at)
		 VALUES ('dup-3', 'team', 'backend', 'WAL mode', 'Enable WAL mode.', '["wal"]', 'agent', '2025-03-01T00:00:00Z', '2025-08-01T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('dup-3', 'WAL mode', 'Enable WAL mode.', 'wal', 'backend')`,
		// A unique record in a different scope (should survive migration).
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, created_at, updated_at)
		 VALUES ('unique-1', 'team', 'docs', 'WAL mode', 'Enable WAL mode.', '["wal"]', 'cli', '2025-01-15T00:00:00Z', '2025-01-15T00:00:00Z')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('unique-1', 'WAL mode', 'Enable WAL mode.', 'wal', 'docs')`,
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
	// Open should NOT fail — it must deduplicate before creating the unique index.
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open with duplicates: %v", err)
	}
	defer st.Close()

	// Should have 2 rows total: 1 keeper from the dup group + 1 unique-1.
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 memories after dedup migration, got %d (err=%v)", cnt, err)
	}

	// The keeper should be dup-1 (earliest created_at) with merged occurrence_count=3.
	keeper, err := st.GetMemory(ctx, "dup-1", "test")
	if err != nil {
		t.Fatalf("GetMemory dup-1: %v", err)
	}
	if keeper.OccurrenceCount != 3 {
		t.Fatalf("expected merged occurrence_count=3, got %d", keeper.OccurrenceCount)
	}
	if keeper.ContentHash == "" {
		t.Fatalf("expected content_hash to be backfilled")
	}

	// dup-2 and dup-3 should be gone.
	_, err = st.GetMemory(ctx, "dup-2", "test")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected dup-2 to be deleted, got err=%v", err)
	}
	_, err = st.GetMemory(ctx, "dup-3", "test")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected dup-3 to be deleted, got err=%v", err)
	}

	// unique-1 should still exist.
	unique, err := st.GetMemory(ctx, "unique-1", "test")
	if err != nil {
		t.Fatalf("GetMemory unique-1: %v", err)
	}
	if unique.OccurrenceCount != 1 {
		t.Fatalf("expected unique-1 occurrence_count=1, got %d", unique.OccurrenceCount)
	}

	// New upserts with same content should dedup normally.
	res, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "WAL mode",
		Content:       "Enable WAL mode.",
		Tags:          []string{"wal"},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("post-migration dedup upsert: %v", err)
	}
	if created || !res.Deduplicated || res.OccurrenceCount != 4 {
		t.Fatalf("expected dedup merge with occ=4, got created=%v dedup=%v occ=%d", created, res.Deduplicated, res.OccurrenceCount)
	}
}

func TestExplicitIDHashCollision(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create a record.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "existing-1",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Some fact",
		Content:       "Some content here.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("first insert: %v", err)
	}

	// Try to insert a new row with an explicit ID but same content in same bucket+scope.
	// This should return a ValidationError, not an internal error from the unique index.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "new-collision",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Some fact",
		Content:       "Some content here.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err == nil {
		t.Fatalf("expected error on explicit-ID hash collision, got nil")
	}
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError, got %T: %v", err, err)
	}
	if !strings.Contains(valErr.Message, "collision") {
		t.Fatalf("expected collision message, got %q", valErr.Message)
	}

	// Update an existing row's content to match another row — should also be a ValidationError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "other-1",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Different fact",
		Content:       "Different content.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("create other-1: %v", err)
	}

	// Now update other-1 to have the same content as existing-1.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "other-1",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Some fact",
		Content:       "Some content here.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err == nil {
		t.Fatalf("expected error on update hash collision, got nil")
	}
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError on update collision, got %T: %v", err, err)
	}

	// But updating existing-1 to its own content should be fine (hash matches itself).
	res, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "existing-1",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Some fact",
		Content:       "Some content here.",
		Tags:          []string{"updated"},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("self-update should succeed: %v", err)
	}
	if created {
		t.Fatalf("expected update, got created=true")
	}
	if res.OccurrenceCount != 2 {
		t.Fatalf("expected occurrence_count=2, got %d", res.OccurrenceCount)
	}
}

func TestDedupExplicitIDBypassesHashCheck(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create a record without explicit ID
	res1, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "global",
		Title:         "Some fact",
		Content:       "Some content here.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("first insert: %v", err)
	}

	// Upsert with same explicit ID: triggers ID-based update, not dedup
	res2, created2, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            res1.ID,
		Bucket:        "team",
		Scope:         "global",
		Title:         "Updated fact",
		Content:       "Updated content here.",
		Tags:          []string{},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("explicit ID upsert: %v", err)
	}
	if created2 {
		t.Fatalf("expected update of existing ID, got created=true")
	}
	if res2.Deduplicated {
		t.Fatalf("explicit ID upsert should not be marked deduplicated")
	}
	if res2.OccurrenceCount != 2 {
		t.Fatalf("expected occurrence_count=2, got %d", res2.OccurrenceCount)
	}

	// Still only 1 record
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("expected 1 memory, got %d", cnt)
	}
}
