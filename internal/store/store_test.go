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

func TestBulkUpsertAndDelete(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Bulk create 100 items.
	inputs := make([]UpsertInput, 100)
	for i := range inputs {
		inputs[i] = UpsertInput{
			ID:            fmt.Sprintf("bulk-%03d", i),
			Bucket:        "team",
			Scope:         "test",
			Title:         fmt.Sprintf("Bulk note %d", i),
			Content:       fmt.Sprintf("Content for bulk item %d with enough text to be meaningful.", i),
			Tags:          []string{"bulk", "test"},
			SourceHarness: "test",
		}
	}

	res, err := st.BulkUpsertMemories(ctx, inputs)
	if err != nil {
		t.Fatalf("BulkUpsertMemories: %v", err)
	}
	if res.Total != 100 || res.Succeeded != 100 || res.Failed != 0 {
		t.Fatalf("unexpected bulk upsert result: total=%d succeeded=%d failed=%d", res.Total, res.Succeeded, res.Failed)
	}

	// Verify all items created.
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 100 {
		t.Fatalf("expected 100 memories, got cnt=%d err=%v", cnt, err)
	}

	// Verify per-item status.
	for i, item := range res.Results {
		if item.Status != "created" || item.Index != i || item.Memory == nil {
			t.Fatalf("item %d: unexpected status=%s index=%d memory=%v", i, item.Status, item.Index, item.Memory)
		}
		if item.ID != fmt.Sprintf("bulk-%03d", i) {
			t.Fatalf("item %d: unexpected id=%s", i, item.ID)
		}
	}

	// Bulk upsert same items again -> status should be "updated".
	res2, err := st.BulkUpsertMemories(ctx, inputs)
	if err != nil {
		t.Fatalf("BulkUpsertMemories update: %v", err)
	}
	for i, item := range res2.Results {
		if item.Status != "updated" {
			t.Fatalf("re-upsert item %d: expected 'updated', got %s", i, item.Status)
		}
		if item.Memory.OccurrenceCount != 2 {
			t.Fatalf("re-upsert item %d: expected occurrence_count=2, got %d", i, item.Memory.OccurrenceCount)
		}
	}

	// Partial failure: mix valid and invalid items.
	mixedInputs := []UpsertInput{
		{Bucket: "team", Scope: "test", Title: "Valid", Content: "OK", SourceHarness: "test"},
		{Bucket: "invalid_bucket", Scope: "test", Title: "Bad", Content: "Fail", SourceHarness: "test"},
		{Bucket: "team", Scope: "test", Title: "", Content: "Missing title", SourceHarness: "test"},
		{Bucket: "personal", Scope: "test", Title: "Also valid", Content: "OK too", SourceHarness: "test"},
	}
	mixedRes, err := st.BulkUpsertMemories(ctx, mixedInputs)
	if err != nil {
		t.Fatalf("BulkUpsertMemories mixed: %v", err)
	}
	if mixedRes.Succeeded != 2 || mixedRes.Failed != 2 {
		t.Fatalf("mixed: expected 2 succeeded, 2 failed, got succeeded=%d failed=%d", mixedRes.Succeeded, mixedRes.Failed)
	}
	// First item should succeed.
	if mixedRes.Results[0].Status != "created" {
		t.Fatalf("mixed[0]: expected created, got %s", mixedRes.Results[0].Status)
	}
	// Second item should fail.
	if mixedRes.Results[1].Status != "error" || mixedRes.Results[1].Error == "" {
		t.Fatalf("mixed[1]: expected error, got %s %s", mixedRes.Results[1].Status, mixedRes.Results[1].Error)
	}
	// Third item should fail.
	if mixedRes.Results[2].Status != "error" {
		t.Fatalf("mixed[2]: expected error, got %s", mixedRes.Results[2].Status)
	}
	// Fourth item should succeed despite earlier failures.
	if mixedRes.Results[3].Status != "created" {
		t.Fatalf("mixed[3]: expected created, got %s", mixedRes.Results[3].Status)
	}

	// Bulk delete: mix of existing and non-existing IDs.
	deleteIDs := []string{"bulk-000", "bulk-001", "nonexistent-1", "bulk-002", "nonexistent-2"}
	delRes, err := st.BulkDeleteMemories(ctx, deleteIDs)
	if err != nil {
		t.Fatalf("BulkDeleteMemories: %v", err)
	}
	if delRes.Total != 5 || delRes.Deleted != 3 || delRes.NotFound != 2 || delRes.Failed != 0 {
		t.Fatalf("bulk delete: total=%d deleted=%d not_found=%d failed=%d", delRes.Total, delRes.Deleted, delRes.NotFound, delRes.Failed)
	}
	if delRes.Results[0].Status != "deleted" || delRes.Results[2].Status != "not_found" {
		t.Fatalf("unexpected per-item delete status: %+v", delRes.Results)
	}

	// Verify deleted items are gone.
	_, err = st.GetMemory(ctx, "bulk-000", "test")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for deleted bulk-000, got %v", err)
	}

	// Validation: empty inputs.
	_, err = st.BulkUpsertMemories(ctx, []UpsertInput{})
	if err == nil {
		t.Fatalf("expected error for empty bulk upsert")
	}
	_, err = st.BulkDeleteMemories(ctx, []string{})
	if err == nil {
		t.Fatalf("expected error for empty bulk delete")
	}

	// Validation: exceed max items.
	tooMany := make([]UpsertInput, 501)
	_, err = st.BulkUpsertMemories(ctx, tooMany)
	if err == nil {
		t.Fatalf("expected error for >500 bulk upsert items")
	}
	tooManyIDs := make([]string, 501)
	_, err = st.BulkDeleteMemories(ctx, tooManyIDs)
	if err == nil {
		t.Fatalf("expected error for >500 bulk delete IDs")
	}
}

func BenchmarkBulkUpsert100(b *testing.B) {
	st, err := Open(":memory:", nil)
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()

	inputs := make([]UpsertInput, 100)
	for i := range inputs {
		inputs[i] = UpsertInput{
			Bucket:        "team",
			Scope:         "bench",
			Title:         fmt.Sprintf("Bench item %d", i),
			Content:       fmt.Sprintf("Benchmark content for item %d with meaningful text to simulate real use.", i),
			Tags:          []string{"bench", "perf"},
			SourceHarness: "benchmark",
		}
	}

	ctx := context.Background()
	b.ResetTimer()
	for range b.N {
		// Generate fresh IDs each iteration to always INSERT.
		for i := range inputs {
			inputs[i].ID = ""
		}
		_, err := st.BulkUpsertMemories(ctx, inputs)
		if err != nil {
			b.Fatalf("BulkUpsertMemories: %v", err)
		}
	}
}
