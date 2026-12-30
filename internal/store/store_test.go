package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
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

	long := strings.Repeat("a", 500)
	trunc := MakeSummary(long)
	if !strings.HasSuffix(trunc, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", trunc)
	}
	if utf8.RuneCountInString(trunc) != 403 {
		t.Fatalf("expected 403 runes (400 + ...), got %d", utf8.RuneCountInString(trunc))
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
		SourceRef:     "docs/migration.md",
		AuthorProfile: "migrator",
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
	if upserted.SourceRef != "docs/migration.md" || upserted.AuthorProfile != "migrator" || upserted.VerifiedAt == nil {
		t.Fatalf("expected provenance populated after migration upsert: %+v", upserted)
	}

	// Verify migrated schema includes provenance and related_id columns on fresh insert.
	fresh, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Post-migration note",
		Content:       "Written after schema upgrade.",
		SourceRef:     "ticket/100",
		AuthorProfile: "alice",
		VerifiedAt:    strPtr("2026-03-01T10:00:00Z"),
	})
	if err != nil || !created {
		t.Fatalf("fresh post-migration insert: created=%v err=%v", created, err)
	}
	gotFresh, err := st.GetMemory(ctx, fresh.ID, "verify", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory fresh post-migration: %v", err)
	}
	if gotFresh.SourceRef != "ticket/100" || gotFresh.AuthorProfile != "alice" || gotFresh.VerifiedAt == nil || *gotFresh.VerifiedAt != "2026-03-01T10:00:00Z" {
		t.Fatalf("unexpected post-migration provenance: %+v", gotFresh)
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

	longBody := strings.Repeat("architecture detail ", 30)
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
	if idx.Items[0].Score != nil {
		t.Fatalf("expected nil score on recent index item: %+v", idx.Items[0])
	}
	summary := idx.Items[0].Summary
	if utf8.RuneCountInString(summary) > IndexSummaryMaxRunes {
		t.Fatalf("expected summary <= %d runes, got %d: %q", IndexSummaryMaxRunes, utf8.RuneCountInString(summary), summary)
	}
	if strings.ContainsAny(summary, "\n\r\t") {
		t.Fatalf("expected single-line summary, got %q", summary)
	}
	parts := strings.Split(summary, " | ")
	if len(parts) != 4 || parts[0] != "m1" || parts[2] != "domain:backend" || parts[3] != "API gateway" {
		t.Fatalf("unexpected standardized index summary: %q", summary)
	}
	if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(parts[1]) {
		t.Fatalf("unexpected date field in index summary: %q", parts[1])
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
	if len(analytics.TopCandidates) != 2 || analytics.TopCandidates[0].ID != "m1" {
		t.Fatalf("expected m1 top candidate, got %+v", analytics.TopCandidates)
	}
	if analytics.TopCandidates[0].Content != strings.TrimSpace(longBody) {
		t.Fatalf("expected full content in top candidate")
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

func strPtr(s string) *string {
	return &s
}

func TestTTLCreation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	future := "2099-01-01T00:00:00Z"
	upserted, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "ttl-future",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Temporary token note",
		Content:       "Valid until 2099.",
		Tags:          []string{"ttl"},
		SourceHarness: "test",
		ExpiresAt:     strPtr(future),
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if upserted.ExpiresAt == nil || *upserted.ExpiresAt != future {
		t.Fatalf("expected upserted ExpiresAt=%q, got %v", future, upserted.ExpiresAt)
	}

	got, err := st.GetMemory(ctx, "ttl-future", "test")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if got.ExpiresAt == nil || *got.ExpiresAt != future {
		t.Fatalf("expected GetMemory ExpiresAt=%q, got %v", future, got.ExpiresAt)
	}

	// Updating expires_at on upsert persists the new value.
	updatedFuture := "2099-06-01T00:00:00Z"
	updated, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "ttl-future",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Temporary token note v2",
		Content:       "Extended expiry.",
		Tags:          []string{"ttl"},
		SourceHarness: "test",
		ExpiresAt:     strPtr(updatedFuture),
	})
	if err != nil {
		t.Fatalf("UpsertMemory update: %v", err)
	}
	if created {
		t.Fatalf("expected created=false on update")
	}
	if updated.ExpiresAt == nil || *updated.ExpiresAt != updatedFuture {
		t.Fatalf("expected updated ExpiresAt=%q, got %v", updatedFuture, updated.ExpiresAt)
	}
	got2, err := st.GetMemory(ctx, "ttl-future", "test")
	if err != nil {
		t.Fatalf("GetMemory after update: %v", err)
	}
	if got2.ExpiresAt == nil || *got2.ExpiresAt != updatedFuture {
		t.Fatalf("expected GetMemory ExpiresAt=%q after update, got %v", updatedFuture, got2.ExpiresAt)
	}
}

func TestExpiredNotReturnedByGet(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "ttl-expired",
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Expired note",
		Content:       "Should not be returned.",
		Tags:          []string{"expired"},
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	_, err = st.GetMemory(ctx, "ttl-expired", "test")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired memory, got %v", err)
	}
}

func TestExpiredNotReturnedBySearch(t *testing.T) {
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
		ID:            "search-expired",
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Expired sqlite cluster note",
		Content:       "Old sqlite storage config that expired.",
		Tags:          []string{"sqlite"},
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert expired: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "search-active",
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Active sqlite cluster note",
		Content:       "Current sqlite storage config.",
		Tags:          []string{"sqlite"},
		SourceHarness: "test",
		ExpiresAt:     strPtr("2099-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert active: %v", err)
	}

	// Hybrid (FTS + vector) search
	res, err := st.Search(ctx, SearchParams{Query: "sqlite storage", Bucket: "team", Limit: 10})
	if err != nil {
		t.Fatalf("Search query: %v", err)
	}
	if res.Count != 1 || len(res.Results) != 1 || res.Results[0].ID != "search-active" {
		t.Fatalf("expected only search-active in query search, got %+v", res)
	}

	// Recent (empty query) search
	recent, err := st.Search(ctx, SearchParams{Query: "", Bucket: "team", Limit: 10})
	if err != nil {
		t.Fatalf("Search recent: %v", err)
	}
	if recent.Count != 1 || len(recent.Results) != 1 || recent.Results[0].ID != "search-active" {
		t.Fatalf("expected only search-active in recent search, got %+v", recent)
	}
}

func TestExpiredNotReturnedByIndex(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "idx-expired",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Expired deploy checklist",
		Content:       "Old deploy instructions.",
		Tags:          []string{"deploy"},
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert expired: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "idx-active",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Active deploy checklist",
		Content:       "Current deploy instructions.",
		Tags:          []string{"deploy"},
		SourceHarness: "test",
		ExpiresAt:     strPtr("2099-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert active: %v", err)
	}

	// Empty query index
	idxRecent, err := st.Index(ctx, IndexParams{Bucket: "team", Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("Index recent: %v", err)
	}
	if idxRecent.Total != 1 || idxRecent.Count != 1 || idxRecent.Items[0].ID != "idx-active" {
		t.Fatalf("expected only idx-active in recent index, got %+v", idxRecent)
	}

	// Non-empty query index
	idxQuery, err := st.Index(ctx, IndexParams{Query: "deploy checklist", Bucket: "team", Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("Index query: %v", err)
	}
	if idxQuery.Total != 1 || idxQuery.Count != 1 || idxQuery.Items[0].ID != "idx-active" {
		t.Fatalf("expected only idx-active in query index, got %+v", idxQuery)
	}
}

func TestExpiredNotReturnedByBatchGet(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "batch-expired",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Expired item",
		Content:       "Gone.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert expired: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "batch-active",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Active item",
		Content:       "Present.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2099-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert active: %v", err)
	}

	batch, err := st.BatchGetMemories(ctx, []string{"batch-expired", "batch-active"}, "test")
	if err != nil {
		t.Fatalf("BatchGetMemories: %v", err)
	}
	if batch.Count != 1 || len(batch.Memories) != 1 || batch.Memories[0].ID != "batch-active" {
		t.Fatalf("expected only batch-active returned, got %+v", batch)
	}
	if len(batch.Missing) != 1 || batch.Missing[0] != "batch-expired" {
		t.Fatalf("expected batch-expired in missing, got %+v", batch.Missing)
	}
}

func TestNullExpiresAtMeansNoExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	upserted, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "no-expiry",
		Bucket:        "personal",
		Scope:         "global",
		Title:         "Permanent note",
		Content:       "Never expires.",
		Tags:          []string{"permanent"},
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}
	if upserted.ExpiresAt != nil {
		t.Fatalf("expected nil ExpiresAt on upsert, got %v", *upserted.ExpiresAt)
	}

	got, err := st.GetMemory(ctx, "no-expiry", "test")
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if got.ExpiresAt != nil {
		t.Fatalf("expected nil ExpiresAt on get, got %v", *got.ExpiresAt)
	}

	res, err := st.Search(ctx, SearchParams{Query: "permanent", Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Count != 1 || res.Results[0].ID != "no-expiry" {
		t.Fatalf("expected permanent memory in search, got %+v", res)
	}
}

func TestDeleteExpired(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	for _, id := range []string{"exp-1", "exp-2"} {
		_, _, err = st.UpsertMemory(ctx, UpsertInput{
			ID:            id,
			Bucket:        "team",
			Scope:         "global",
			Title:         "Expired " + id,
			Content:       "Content for " + id,
			Tags:          []string{"temp"},
			SourceHarness: "test",
			ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
		})
		if err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	deleted, err := st.DeleteExpired(ctx)
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("expected deleted=2, got %d", deleted)
	}

	for _, table := range []struct {
		name  string
		query string
	}{
		{"memories", "SELECT COUNT(*) FROM memories"},
		{"memories_fts", "SELECT COUNT(*) FROM memories_fts"},
		{"access_log", "SELECT COUNT(*) FROM access_log"},
	} {
		var cnt int
		if err := st.DB().QueryRowContext(ctx, table.query).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", table.name, err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 rows in %s after DeleteExpired, got %d", table.name, cnt)
		}
	}
}

func TestDeleteExpiredSkipsNonExpired(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mix-expired",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Expired",
		Content:       "Should be deleted.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert expired: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mix-future",
		Bucket:        "team",
		Scope:         "global",
		Title:         "Future",
		Content:       "Should remain.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2099-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert future: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "mix-null",
		Bucket:        "team",
		Scope:         "global",
		Title:         "No expiry",
		Content:       "Should also remain.",
		SourceHarness: "test",
	})
	if err != nil {
		t.Fatalf("upsert null: %v", err)
	}

	deleted, err := st.DeleteExpired(ctx)
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected deleted=1, got %d", deleted)
	}

	var rawCount int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&rawCount); err != nil {
		t.Fatalf("count memories: %v", err)
	}
	if rawCount != 2 {
		t.Fatalf("expected 2 remaining rows in memories, got %d", rawCount)
	}

	if _, err := st.GetMemory(ctx, "mix-future", "test"); err != nil {
		t.Fatalf("expected mix-future to remain: %v", err)
	}
	if _, err := st.GetMemory(ctx, "mix-null", "test"); err != nil {
		t.Fatalf("expected mix-null to remain: %v", err)
	}
	if _, err := st.GetMemory(ctx, "mix-expired", "test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected mix-expired ErrNotFound, got %v", err)
	}
}

func TestExpiredExcludedFromCountAndAnalytics(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "an-expired",
		Bucket:        "team",
		Scope:         "legacy",
		Title:         "Expired analytics item",
		Content:       "Old.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2020-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert expired: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "an-active",
		Bucket:        "personal",
		Scope:         "active",
		Title:         "Active analytics item",
		Content:       "Current.",
		SourceHarness: "test",
		ExpiresAt:     strPtr("2099-01-01T00:00:00Z"),
	})
	if err != nil {
		t.Fatalf("upsert active: %v", err)
	}

	cnt, err := st.Count(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("expected Count=1, got cnt=%d err=%v", cnt, err)
	}

	an, err := st.Analytics(ctx, AnalyticsParams{Limit: 10})
	if err != nil {
		t.Fatalf("Analytics: %v", err)
	}
	if an.TotalMemories != 1 {
		t.Fatalf("expected TotalMemories=1, got %d", an.TotalMemories)
	}
	if an.ByBucket["team"] != 0 || an.ByBucket["personal"] != 1 {
		t.Fatalf("unexpected ByBucket: %+v", an.ByBucket)
	}
	if len(an.TopAccessed) != 1 || an.TopAccessed[0].ID != "an-active" {
		t.Fatalf("unexpected TopAccessed: %+v", an.TopAccessed)
	}
	if len(an.TopOccurrences) != 1 || an.TopOccurrences[0].ID != "an-active" {
		t.Fatalf("unexpected TopOccurrences: %+v", an.TopOccurrences)
	}
	if len(an.TopCandidates) != 1 || an.TopCandidates[0].ID != "an-active" {
		t.Fatalf("unexpected TopCandidates: %+v", an.TopCandidates)
	}
}

func TestBuildFTSQueryUnicode(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "thai with combining vowel and tone marks",
			raw:  "สวัสดี ภาษาไทย น้ำตก!",
			want: `"สวัสดี" OR "ภาษาไทย" OR "น้ำตก"`,
		},
		{
			name: "chinese",
			raw:  "数据库，索引配置！",
			want: `"数据库" OR "索引配置"`,
		},
		{
			name: "japanese",
			raw:  "東京・サーバー設定",
			want: `"東京" OR "サーバー設定"`,
		},
		{
			name: "accented latin nfc and nfd",
			raw:  "café résumé naïve cafe\u0301",
			want: `"café" OR "résumé" OR "naïve" OR "cafe` + "\u0301" + `"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildFTSQuery(tc.raw)
			if got != tc.want {
				t.Fatalf("BuildFTSQuery(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestUnicodeFTS5Search(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	seeds := []UpsertInput{
		{
			ID:      "mem-thai",
			Bucket:  "team",
			Scope:   "i18n",
			Title:   "คู่มือ ภาษาไทย",
			Content: "สวัสดี กรุงเทพ น้ำตก บันทึกการทดสอบ",
			Tags:    []string{"thai"},
		},
		{
			ID:      "mem-zh",
			Bucket:  "team",
			Scope:   "i18n",
			Title:   "数据库 配置",
			Content: "全文检索 支持 中文 查询",
			Tags:    []string{"chinese"},
		},
		{
			ID:      "mem-ja",
			Bucket:  "team",
			Scope:   "i18n",
			Title:   "東京 サーバー",
			Content: "日本語 テスト 設定ガイド",
			Tags:    []string{"japanese"},
		},
		{
			ID:      "mem-latin",
			Bucket:  "team",
			Scope:   "i18n",
			Title:   "Café menu",
			Content: "Résumé and naïve notes at the café in São Paulo.",
			Tags:    []string{"latin"},
		},
	}
	for _, seed := range seeds {
		if _, _, err := st.UpsertMemory(ctx, seed); err != nil {
			t.Fatalf("UpsertMemory(%s): %v", seed.ID, err)
		}
	}

	queries := []struct {
		name   string
		query  string
		wantID string
	}{
		{name: "thai word with combining marks", query: "สวัสดี", wantID: "mem-thai"},
		{name: "thai script phrase", query: "ภาษาไทย", wantID: "mem-thai"},
		{name: "chinese query", query: "数据库 中文", wantID: "mem-zh"},
		{name: "japanese query", query: "東京 テスト", wantID: "mem-ja"},
		{name: "accented latin", query: "café", wantID: "mem-latin"},
		{name: "accented latin resume", query: "résumé", wantID: "mem-latin"},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			res, err := st.Search(ctx, SearchParams{
				Query:  tc.query,
				Bucket: "team",
				Limit:  5,
			})
			if err != nil {
				t.Fatalf("Search(%q): %v", tc.query, err)
			}
			if res.Mode != "fts5_only" {
				t.Fatalf("expected fts5_only mode, got %q", res.Mode)
			}
			if res.Count == 0 || res.Results[0].ID != tc.wantID {
				t.Fatalf("Search(%q) got %+v, want top ID %q", tc.query, res.Results, tc.wantID)
			}
			if res.Results[0].FTSScore <= 0 {
				t.Fatalf("expected positive FTSScore for %q, got %+v", tc.query, res.Results[0])
			}
		})
	}
}

func TestAccessTrackingOptOutAndEmptyQueryList(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "track-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Staleness tracking test",
		Content:       "Memory should remain untouched on empty-query listing and no-track reads.",
		Tags:          []string{"stale"},
		SourceHarness: "seed",
	})
	if err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	// Empty-query listing must NOT mutate access_count or last_accessed_at.
	recent, err := st.Search(ctx, SearchParams{Query: "", Bucket: "team", Limit: 10, Caller: "lister"})
	if err != nil {
		t.Fatalf("Search recent: %v", err)
	}
	if recent.Mode != "recent" || recent.Count != 1 {
		t.Fatalf("unexpected recent search result: %+v", recent)
	}

	// NoTrack batch read must NOT mutate access_count or last_accessed_at.
	batchNoTrack, err := st.BatchGetMemories(ctx, []string{"track-1"}, "bulk-extract", WithNoTrack(true))
	if err != nil {
		t.Fatalf("BatchGetMemories WithNoTrack: %v", err)
	}
	if batchNoTrack.Count != 1 || batchNoTrack.Memories[0].AccessCount != 0 || batchNoTrack.Memories[0].LastAccessedAt != nil {
		t.Fatalf("expected untouched memory on no-track batch get, got %+v", batchNoTrack)
	}

	// NoTrack single get and search must NOT mutate access_count or last_accessed_at.
	gotNoTrack, err := st.GetMemory(ctx, "track-1", "inspector", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory WithNoTrack: %v", err)
	}
	if gotNoTrack.AccessCount != 0 || gotNoTrack.LastAccessedAt != nil {
		t.Fatalf("expected untouched memory on no-track get, got %+v", gotNoTrack)
	}

	searchNoTrack, err := st.Search(ctx, SearchParams{Query: "staleness", Bucket: "team", Limit: 5, Caller: "inspector", NoTrack: true})
	if err != nil {
		t.Fatalf("Search NoTrack: %v", err)
	}
	if searchNoTrack.Count != 1 {
		t.Fatalf("expected 1 search hit, got %+v", searchNoTrack)
	}

	// Confirm DB still has access_count=0, last_accessed_at=NULL, and only the initial upsert log entry.
	check, err := st.GetMemory(ctx, "track-1", "check", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory check: %v", err)
	}
	if check.AccessCount != 0 || check.LastAccessedAt != nil {
		t.Fatalf("expected access_count=0 and nil last_accessed_at, got %+v", check)
	}
	an, err := st.Analytics(ctx, AnalyticsParams{Limit: 10})
	if err != nil {
		t.Fatalf("Analytics: %v", err)
	}
	if an.TotalAccesses != 1 {
		t.Fatalf("expected only 1 access_log row (initial upsert), got %d", an.TotalAccesses)
	}

	// Normal batch read (default tracking) still increments access_count and sets last_accessed_at.
	batchTracked, err := st.BatchGetMemories(ctx, []string{"track-1"}, "agent")
	if err != nil {
		t.Fatalf("BatchGetMemories tracked: %v", err)
	}
	if batchTracked.Count != 1 || batchTracked.Memories[0].AccessCount != 1 || batchTracked.Memories[0].LastAccessedAt == nil {
		t.Fatalf("expected tracked batch get to set access_count=1 and last_accessed_at, got %+v", batchTracked)
	}
	recordedAt := *batchTracked.Memories[0].LastAccessedAt

	// Subsequent empty-query list and no-track batch get keep access_count and last_accessed_at unchanged.
	if _, err := st.Search(ctx, SearchParams{Query: "", Limit: 10}); err != nil {
		t.Fatalf("second empty search: %v", err)
	}
	batchAgain, err := st.BatchGetMemories(ctx, []string{"track-1"}, "bulk-extract", WithNoTrack(true))
	if err != nil {
		t.Fatalf("second no-track batch get: %v", err)
	}
	if batchAgain.Memories[0].AccessCount != 1 || batchAgain.Memories[0].LastAccessedAt == nil || *batchAgain.Memories[0].LastAccessedAt != recordedAt {
		t.Fatalf("expected access_count=1 and last_accessed_at=%q preserved, got %+v", recordedAt, batchAgain.Memories[0])
	}
}

func TestProvenanceStorageRetrievalAndNormalization(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	fixedNow := time.Date(2026, 4, 15, 8, 30, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return fixedNow })

	// Omitted verified_at defaults to current UTC RFC3339.
	r1, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "prov-1",
		Bucket:        "team",
		Scope:         "docs",
		Title:         "Release runbook",
		Content:       "Always tag releases before building binaries.",
		Tags:          []string{"release"},
		SourceRef:     "  docs/release.md#steps  ",
		AuthorProfile: "  alice  ",
	})
	if err != nil || !created {
		t.Fatalf("upsert prov-1: created=%v err=%v", created, err)
	}
	if r1.SourceRef != "docs/release.md#steps" || r1.AuthorProfile != "alice" {
		t.Fatalf("expected trimmed provenance, got %+v", r1)
	}
	if r1.VerifiedAt == nil || *r1.VerifiedAt != "2026-04-15T08:30:00Z" {
		t.Fatalf("expected defaulted verified_at=2026-04-15T08:30:00Z, got %v", r1.VerifiedAt)
	}

	// RFC3339Nano with non-UTC offset normalizes to UTC RFC3339.
	r2, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "prov-2",
		Bucket:        "team",
		Scope:         "docs",
		Title:         "Backup policy",
		Content:       "Verify snapshots weekly.",
		SourceRef:     "commit:abc1234",
		AuthorProfile: "bob",
		VerifiedAt:    strPtr("2026-04-10T14:15:16.123456789+02:00"),
	})
	if err != nil || !created {
		t.Fatalf("upsert prov-2: created=%v err=%v", created, err)
	}
	if r2.VerifiedAt == nil || *r2.VerifiedAt != "2026-04-10T12:15:16Z" {
		t.Fatalf("expected normalized UTC verified_at, got %v", r2.VerifiedAt)
	}

	// Invalid verified_at rejected with ValidationError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "docs",
		Title:         "Bad timestamp",
		Content:       "Invalid verified_at.",
		SourceRef:     "docs/x.md",
		AuthorProfile: "alice",
		VerifiedAt:    strPtr("2026-99-99 not-a-time"),
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid verified_at, got %v", err)
	}

	// Verify GetMemory, BatchGetMemories, and Search return provenance fields.
	got, err := st.GetMemory(ctx, "prov-1", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory prov-1: %v", err)
	}
	if got.SourceRef != "docs/release.md#steps" || got.AuthorProfile != "alice" || got.VerifiedAt == nil || *got.VerifiedAt != "2026-04-15T08:30:00Z" {
		t.Fatalf("unexpected GetMemory provenance: %+v", got)
	}

	batch, err := st.BatchGetMemories(ctx, []string{"prov-1", "prov-2"}, "test", WithNoTrack(true))
	if err != nil || batch.Count != 2 {
		t.Fatalf("BatchGetMemories: count=%d err=%v", batch.Count, err)
	}
	if batch.Memories[1].SourceRef != "commit:abc1234" || batch.Memories[1].AuthorProfile != "bob" || batch.Memories[1].VerifiedAt == nil || *batch.Memories[1].VerifiedAt != "2026-04-10T12:15:16Z" {
		t.Fatalf("unexpected BatchGetMemories provenance: %+v", batch.Memories[1])
	}

	searchRes, err := st.Search(ctx, SearchParams{Query: "release runbook", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil || searchRes.Count != 1 {
		t.Fatalf("Search: count=%d err=%v", searchRes.Count, err)
	}
	sr := searchRes.Results[0]
	if sr.SourceRef != "docs/release.md#steps" || sr.AuthorProfile != "alice" || sr.VerifiedAt == nil || *sr.VerifiedAt != "2026-04-15T08:30:00Z" {
		t.Fatalf("unexpected SearchResult provenance: %+v", sr)
	}

	// UpdateMemoryConsolidated preserves provenance metadata.
	cons, err := st.UpdateMemoryConsolidated(ctx, "prov-2", "Backup policy v2", "Verify snapshots weekly and quarterly.", []string{"backup"}, 2, 1, nil)
	if err != nil {
		t.Fatalf("UpdateMemoryConsolidated: %v", err)
	}
	if cons.SourceRef != "commit:abc1234" || cons.AuthorProfile != "bob" || cons.VerifiedAt == nil || *cons.VerifiedAt != "2026-04-10T12:15:16Z" {
		t.Fatalf("UpdateMemoryConsolidated dropped provenance: %+v", cons)
	}
}

func TestRequireProvenanceEnforcement(t *testing.T) {
	ctx := context.Background()

	t.Setenv("HOLT_REQUIRE_PROVENANCE", "1")
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if !st.RequireProvenance() {
		t.Fatalf("expected RequireProvenance()=true from HOLT_REQUIRE_PROVENANCE=1")
	}

	// Missing source_ref -> ValidationError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Missing ref",
		Content:       "No source_ref supplied.",
		AuthorProfile: "alice",
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for missing source_ref, got %v", err)
	}

	// Missing author_profile -> ValidationError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:    "team",
		Scope:     "ops",
		Title:     "Missing author",
		Content:   "No author_profile supplied.",
		SourceRef: "docs/ops.md",
	})
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for missing author_profile, got %v", err)
	}

	// Providing both succeeds.
	res, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Complete provenance",
		Content:       "Has both source_ref and author_profile.",
		SourceRef:     "docs/ops.md",
		AuthorProfile: "alice",
	})
	if err != nil || !created {
		t.Fatalf("expected write with provenance to succeed: created=%v err=%v", created, err)
	}
	if res.SourceRef != "docs/ops.md" || res.AuthorProfile != "alice" || res.VerifiedAt == nil {
		t.Fatalf("unexpected provenance result: %+v", res)
	}

	// Disabling allows omitting provenance.
	st.SetRequireProvenance(false)
	if st.RequireProvenance() {
		t.Fatalf("expected RequireProvenance()=false after SetRequireProvenance(false)")
	}
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Optional provenance",
		Content: "Allowed when enforcement is disabled.",
	}); err != nil {
		t.Fatalf("expected write without provenance to succeed when disabled: %v", err)
	}
}

func TestDedupMergePreservesAndUpdatesProvenance(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	origVerified := "2026-01-10T00:00:00Z"
	first, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Service config",
		Content:       "Service listens on port 8790 with WAL enabled.",
		SourceRef:     "docs/config.md",
		AuthorProfile: "alice",
		VerifiedAt:    &origVerified,
	})
	if err != nil || !created {
		t.Fatalf("first upsert: created=%v err=%v", created, err)
	}

	// Dedup merge with empty incoming provenance preserves existing provenance.
	mergedKeep, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Service config note",
		Content: "Service listens on port 8790 with WAL enabled and retries.",
	})
	if err != nil || created || !mergedKeep.Deduplicated || mergedKeep.ID != first.ID {
		t.Fatalf("expected dedup merge: created=%v res=%+v err=%v", created, mergedKeep, err)
	}
	if mergedKeep.SourceRef != "docs/config.md" || mergedKeep.AuthorProfile != "alice" || mergedKeep.VerifiedAt == nil || *mergedKeep.VerifiedAt != origVerified {
		t.Fatalf("expected existing provenance preserved, got %+v", mergedKeep)
	}

	// Dedup merge with incoming provenance updates provenance fields.
	newVerified := "2026-05-01T12:00:00Z"
	mergedUpdate, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Service config updated",
		Content:       "Service listens on port 8790 with WAL enabled, retries, and metrics.",
		SourceRef:     "docs/config-v2.md",
		AuthorProfile: "bob",
		VerifiedAt:    &newVerified,
	})
	if err != nil || created || !mergedUpdate.Deduplicated || mergedUpdate.ID != first.ID {
		t.Fatalf("expected dedup merge update: created=%v res=%+v err=%v", created, mergedUpdate, err)
	}
	if mergedUpdate.SourceRef != "docs/config-v2.md" || mergedUpdate.AuthorProfile != "bob" || mergedUpdate.VerifiedAt == nil || *mergedUpdate.VerifiedAt != newVerified {
		t.Fatalf("expected incoming provenance to update record, got %+v", mergedUpdate)
	}
}

func TestFormatIndexSummary(t *testing.T) {
	dateRE := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	domainRE := regexp.MustCompile(`^domain:[^\s|]+$`)

	assertInvariants := func(t *testing.T, summary string) []string {
		t.Helper()
		if utf8.RuneCountInString(summary) > IndexSummaryMaxRunes {
			t.Fatalf("summary exceeds %d runes (%d): %q", IndexSummaryMaxRunes, utf8.RuneCountInString(summary), summary)
		}
		if !utf8.ValidString(summary) {
			t.Fatalf("summary is not valid UTF-8: %q", summary)
		}
		if strings.ContainsAny(summary, "\n\r\t") {
			t.Fatalf("summary contains control whitespace: %q", summary)
		}
		parts := strings.Split(summary, " | ")
		if len(parts) != 4 {
			t.Fatalf("expected 4 ' | ' fields, got %d (%v) in %q", len(parts), parts, summary)
		}
		for i, p := range parts {
			if p == "" {
				t.Fatalf("field %d is empty in %q", i, summary)
			}
			if strings.Contains(p, "|") {
				t.Fatalf("field %d contains pipe in %q", i, summary)
			}
		}
		if !dateRE.MatchString(parts[1]) {
			t.Fatalf("date field %q does not match YYYY-MM-DD in %q", parts[1], summary)
		}
		if !domainRE.MatchString(parts[2]) {
			t.Fatalf("domain field %q does not match ^domain:[^\\s|]+$ in %q", parts[2], summary)
		}
		return parts
	}

	t.Run("standard explicit domain tag and UTC date", func(t *testing.T) {
		got := FormatIndexSummary(Memory{
			ID:        "rec-42",
			Bucket:    "team",
			Scope:     "backend",
			Title:     "SQLite WAL concurrency notes",
			Content:   "Detailed body text ignored when title is present.",
			Tags:      []string{"sqlite", "domain:ops", "wal"},
			UpdatedAt: "2026-03-15T23:30:00-05:00",
			CreatedAt: "2025-01-01T00:00:00Z",
		})
		want := "rec-42 | 2026-03-16 | domain:ops | SQLite WAL concurrency notes"
		if got != want {
			t.Fatalf("FormatIndexSummary() = %q, want %q", got, want)
		}
		assertInvariants(t, got)
	})

	t.Run("multiple domain tags picks first valid deterministically", func(t *testing.T) {
		got := FormatIndexSummary(Memory{
			ID:        "rec-multi",
			Bucket:    "team",
			Scope:     "infra",
			Title:     "Deploy runbook",
			Tags:      []string{"domain:", "domain:bad|pipe", "domain:has space", "domain:platform", "domain:ops"},
			UpdatedAt: "2026-04-10T12:00:00.123456789Z",
		})
		parts := assertInvariants(t, got)
		if parts[2] != "domain:platform" {
			t.Fatalf("domain = %q, want domain:platform", parts[2])
		}
		if parts[1] != "2026-04-10" {
			t.Fatalf("date = %q, want 2026-04-10", parts[1])
		}
	})

	t.Run("domain fallback order scope then bucket then general", func(t *testing.T) {
		fromScope := FormatIndexSummary(Memory{
			ID:        "d-scope",
			Bucket:    "team",
			Scope:     " Backend | API \t v2 ",
			Title:     "Scope fallback",
			UpdatedAt: "2026-05-01",
		})
		pScope := assertInvariants(t, fromScope)
		if pScope[2] != "domain:backend-api-v2" {
			t.Fatalf("scope domain = %q, want domain:backend-api-v2", pScope[2])
		}
		if pScope[1] != "2026-05-01" {
			t.Fatalf("leading date = %q, want 2026-05-01", pScope[1])
		}

		fromBucket := FormatIndexSummary(Memory{
			ID:        "d-bucket",
			Bucket:    "Team | Core",
			Scope:     "  |  ",
			Title:     "Bucket fallback",
			UpdatedAt: "invalid-date",
			CreatedAt: "2025-11-20T08:00:00Z",
		})
		pBucket := assertInvariants(t, fromBucket)
		if pBucket[2] != "domain:team-core" {
			t.Fatalf("bucket domain = %q, want domain:team-core", pBucket[2])
		}
		if pBucket[1] != "2025-11-20" {
			t.Fatalf("created_at fallback date = %q, want 2025-11-20", pBucket[1])
		}

		fromGeneral := FormatIndexSummary(Memory{
			ID:        "",
			Bucket:    "  ",
			Scope:     "",
			Title:     "General fallback",
			UpdatedAt: "2026-02-30",
			CreatedAt: "not-a-date",
		})
		pGeneral := assertInvariants(t, fromGeneral)
		if pGeneral[0] != "unknown" {
			t.Fatalf("empty ID fallback = %q, want unknown", pGeneral[0])
		}
		if pGeneral[1] != "0000-00-00" {
			t.Fatalf("invalid date fallback = %q, want 0000-00-00", pGeneral[1])
		}
		if pGeneral[2] != "domain:general" {
			t.Fatalf("general domain = %q, want domain:general", pGeneral[2])
		}
	})

	t.Run("title fallback to content and Untitled", func(t *testing.T) {
		fromContent := FormatIndexSummary(Memory{
			ID:        "t-content",
			Scope:     "docs",
			Title:     "  \n\t  ",
			Content:   "First line\nSecond\tline | with pipe",
			UpdatedAt: "2026-06-01T00:00:00Z",
		})
		pContent := assertInvariants(t, fromContent)
		if pContent[3] != "First line Second line - with pipe" {
			t.Fatalf("content fallback title = %q", pContent[3])
		}

		untitled := FormatIndexSummary(Memory{
			ID:        "t-empty",
			Scope:     "docs",
			Title:     "   ",
			Content:   "\n\r\t",
			UpdatedAt: "2026-06-01T00:00:00Z",
		})
		pUntitled := assertInvariants(t, untitled)
		if pUntitled[3] != "Untitled" {
			t.Fatalf("empty title+content fallback = %q, want Untitled", pUntitled[3])
		}
	})

	t.Run("long title truncated with ellipsis at <= 180 runes", func(t *testing.T) {
		got := FormatIndexSummary(Memory{
			ID:        "rec-long",
			Tags:      []string{"domain:ops"},
			Title:     strings.Repeat("word ", 60),
			UpdatedAt: "2026-06-02T00:00:00Z",
		})
		parts := assertInvariants(t, got)
		if !strings.HasSuffix(parts[3], "...") {
			t.Fatalf("expected truncated title to end with '...', got %q", parts[3])
		}
		if strings.HasSuffix(strings.TrimSuffix(parts[3], "..."), " ") {
			t.Fatalf("expected trailing space trimmed before '...', got %q", parts[3])
		}
		if utf8.RuneCountInString(got) > IndexSummaryMaxRunes {
			t.Fatalf("rune count %d > %d", utf8.RuneCountInString(got), IndexSummaryMaxRunes)
		}

		// Remaining budget 1..3 uses exact rune slice without ellipsis.
		for _, rem := range []int{1, 2, 3} {
			// fixedOverhead(19) + len("domain:ops")(10) = 29; idLen = 180 - 29 - rem
			id := strings.Repeat("x", IndexSummaryMaxRunes-29-rem)
			tight := FormatIndexSummary(Memory{
				ID:        id,
				Tags:      []string{"domain:ops"},
				Title:     "ABCDEFGHIJ",
				UpdatedAt: "2026-06-02T00:00:00Z",
			})
			pTight := assertInvariants(t, tight)
			if pTight[3] != "ABCDEFGHIJ"[:rem] {
				t.Fatalf("rem=%d: title=%q want %q", rem, pTight[3], "ABCDEFGHIJ"[:rem])
			}
		}
	})

	t.Run("multi-byte unicode CJK and emoji counted by runes", func(t *testing.T) {
		got := FormatIndexSummary(Memory{
			ID:        "rec-uni",
			Tags:      []string{"domain:i18n"},
			Title:     strings.Repeat("東京🚀漢字テスト", 30),
			UpdatedAt: "2026-06-03T00:00:00Z",
		})
		parts := assertInvariants(t, got)
		if !strings.HasSuffix(parts[3], "...") {
			t.Fatalf("expected truncated unicode title to end with '...', got %q", parts[3])
		}
		if utf8.RuneCountInString(got) != IndexSummaryMaxRunes {
			t.Fatalf("expected exact %d runes for dense unicode title, got %d", IndexSummaryMaxRunes, utf8.RuneCountInString(got))
		}
	})

	t.Run("newlines tabs and pipe characters sanitized", func(t *testing.T) {
		got := FormatIndexSummary(Memory{
			ID:        "rec|1\tid",
			Tags:      []string{"domain:ops"},
			Title:     "Line1\nLine2\r\nLine3\t|\tPipe | End",
			UpdatedAt: "2026-06-04T00:00:00Z",
		})
		parts := assertInvariants(t, got)
		if parts[0] != "rec-1 id" {
			t.Fatalf("sanitized ID = %q, want %q", parts[0], "rec-1 id")
		}
		if parts[3] != "Line1 Line2 Line3 - Pipe - End" {
			t.Fatalf("sanitized title = %q", parts[3])
		}
	})

	t.Run("pathologically long ID and domain tag stay <= 180 runes with 4 fields", func(t *testing.T) {
		cases := []Memory{
			{
				ID:        strings.Repeat("a", 250),
				Tags:      []string{"domain:ops"},
				Title:     "Short title",
				UpdatedAt: "2026-06-05T00:00:00Z",
			},
			{
				ID:        "rec-short",
				Tags:      []string{"domain:" + strings.Repeat("d", 250)},
				Title:     "Short title",
				UpdatedAt: "2026-06-05T00:00:00Z",
			},
			{
				ID:        strings.Repeat("i", 250),
				Tags:      []string{"domain:" + strings.Repeat("d", 250)},
				Title:     strings.Repeat("title ", 50),
				UpdatedAt: "2026-06-05T00:00:00Z",
			},
		}
		for i, mem := range cases {
			got := FormatIndexSummary(mem)
			parts := assertInvariants(t, got)
			if parts[1] != "2026-06-05" {
				t.Fatalf("case %d: date = %q", i, parts[1])
			}
		}
	})
}
