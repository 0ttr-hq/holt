package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func boolPtr(b bool) *bool {
	return &b
}

func TestPinnedRecordProtection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0, 0.0}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetNowFunc(func() time.Time { return now })

	created, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "pin-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Operational invariant",
		Content:       "Never run destructive migrations without a backup.",
		Tags:          []string{"invariant"},
		SourceHarness: "test",
		Pinned:        boolPtr(true),
		ExpiresAt:     strPtr("2026-05-01T00:00:00Z"), // already expired for DeleteExpired check
	})
	if err != nil || !isNew {
		t.Fatalf("UpsertMemory pinned create: isNew=%v err=%v", isNew, err)
	}
	if !created.Pinned || created.LockedUntil != nil {
		t.Fatalf("unexpected pinned fields on create: %+v", created)
	}

	// Non-forced overwrite by explicit ID is rejected with *ProtectedError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:            "pin-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Overwritten",
		Content:       "Should fail.",
		SourceHarness: "test",
	})
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("expected ErrProtected on non-forced overwrite, got %v", err)
	}
	var protErr *ProtectedError
	if !errors.As(err, &protErr) || protErr.MemoryID != "pin-1" || !protErr.Pinned || protErr.LockedUntil != "" {
		t.Fatalf("unexpected ProtectedError details: %+v", protErr)
	}

	// Non-forced DeleteMemory and DeleteMemoryReturning are rejected.
	deleted, err := st.DeleteMemory(ctx, "pin-1")
	if deleted || !errors.Is(err, ErrProtected) {
		t.Fatalf("expected ErrProtected on DeleteMemory, got deleted=%v err=%v", deleted, err)
	}
	_, deleted, err = st.DeleteMemoryReturning(ctx, "pin-1")
	if deleted || !errors.Is(err, ErrProtected) {
		t.Fatalf("expected ErrProtected on DeleteMemoryReturning, got deleted=%v err=%v", deleted, err)
	}

	// UpdateMemoryConsolidated is rejected on pinned record.
	_, err = st.UpdateMemoryConsolidated(ctx, "pin-1", "Rewritten", "Rewritten content", []string{"x"}, 2, 1, nil)
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("expected ErrProtected on UpdateMemoryConsolidated, got %v", err)
	}

	// DeleteExpired never deletes a pinned record even if expires_at is in the past.
	expiredDeleted, err := st.DeleteExpired(ctx)
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if expiredDeleted != 0 {
		t.Fatalf("expected 0 expired deleted for pinned record, got %d", expiredDeleted)
	}

	// Verify row is still completely intact in DB.
	var title string
	if err := st.DB().QueryRowContext(ctx, "SELECT title FROM memories WHERE id = 'pin-1'").Scan(&title); err != nil {
		t.Fatalf("query pinned row: %v", err)
	}
	if title != "Operational invariant" {
		t.Fatalf("pinned row was modified: title=%q", title)
	}

	// Passive semantic deduplication (no ID, identical vector) must NOT overwrite pin-1.
	newRec, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Similar operational note",
		Content:       "Never run destructive migrations without a backup and verification.",
		Tags:          []string{"ops"},
		SourceHarness: "agent",
	})
	if err != nil {
		t.Fatalf("passive dedup write against pinned: %v", err)
	}
	if !isNew || newRec.Deduplicated || newRec.ID == "pin-1" {
		t.Fatalf("expected passive dedup to create new record instead of merging into pinned: isNew=%v res=%+v", isNew, newRec)
	}
	// A second unprotected write with the same vector merges into newRec, still leaving pin-1 untouched.
	merged, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Another similar note",
		Content:       "Never run destructive migrations without a backup and verification.",
		Tags:          []string{"extra"},
		SourceHarness: "agent",
	})
	if err != nil {
		t.Fatalf("second passive dedup write: %v", err)
	}
	if isNew || !merged.Deduplicated || merged.ID != newRec.ID {
		t.Fatalf("expected dedup merge into unprotected %q, got isNew=%v res=%+v", newRec.ID, isNew, merged)
	}
}

func TestCorrectionLockLifecycleAndExpiration(t *testing.T) {
	ctx := context.Background()
	day0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	current := day0

	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{0.0, 1.0, 0.0}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetNowFunc(func() time.Time { return current })

	wantLockUntil := day0.Add(DefaultCorrectionLockDuration).Format(time.RFC3339)
	res, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:             "lock-1",
		Bucket:         "team",
		Scope:          "backend",
		Title:          "Corrected config",
		Content:        "Production port is 8443.",
		Tags:           []string{"config"},
		SourceHarness:  "test",
		CorrectionLock: true,
	})
	if err != nil || !created {
		t.Fatalf("create correction_lock memory: created=%v err=%v", created, err)
	}
	if res.Pinned || res.LockedUntil == nil || *res.LockedUntil != wantLockUntil {
		t.Fatalf("expected locked_until=%q, got %+v", wantLockUntil, res)
	}

	// Day 0: non-forced overwrite, delete, consolidated update, and passive dedup are blocked/skipped.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "lock-1", Bucket: "team", Scope: "backend", Title: "Bad", Content: "Bad",
	}); !errors.Is(err, ErrProtected) {
		t.Fatalf("day 0 overwrite: expected ErrProtected, got %v", err)
	} else {
		var pe *ProtectedError
		if !errors.As(err, &pe) || pe.MemoryID != "lock-1" || pe.Pinned || pe.LockedUntil != wantLockUntil {
			t.Fatalf("unexpected ProtectedError on locked record: %+v", pe)
		}
	}
	if _, err := st.DeleteMemory(ctx, "lock-1"); !errors.Is(err, ErrProtected) {
		t.Fatalf("day 0 delete: expected ErrProtected, got %v", err)
	}
	if _, err := st.UpdateMemoryConsolidated(ctx, "lock-1", "X", "Y", nil, 1, 0, nil); !errors.Is(err, ErrProtected) {
		t.Fatalf("day 0 consolidated update: expected ErrProtected, got %v", err)
	}

	// Passive dedup skips actively locked candidate.
	separate, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "backend", Title: "Corrected config copy", Content: "Production port is 8443.",
	})
	if err != nil || !isNew || separate.ID == "lock-1" {
		t.Fatalf("expected passive dedup to skip locked record, got isNew=%v res=%+v err=%v", isNew, separate, err)
	}
	// Clean up the separate record so it doesn't interfere later.
	if _, err := st.DeleteMemory(ctx, separate.ID); err != nil {
		t.Fatalf("cleanup separate: %v", err)
	}

	// Day 6d23h59m: lock is still active.
	current = day0.Add(DefaultCorrectionLockDuration - time.Minute)
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "lock-1", Bucket: "team", Scope: "backend", Title: "Still locked", Content: "Nope",
	}); !errors.Is(err, ErrProtected) {
		t.Fatalf("day 6d23h59m overwrite: expected ErrProtected, got %v", err)
	}
	if _, err := st.DeleteMemory(ctx, "lock-1"); !errors.Is(err, ErrProtected) {
		t.Fatalf("day 6d23h59m delete: expected ErrProtected, got %v", err)
	}

	// Explicit LockedUntil also protects against DeleteExpired while active.
	explicitLock := day0.Add(10 * 24 * time.Hour).Format(time.RFC3339)
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:          "lock-exp",
		Bucket:      "team",
		Scope:       "backend",
		Title:       "Locked expiring memory",
		Content:     "Protected from DeleteExpired until lock ends.",
		ExpiresAt:   strPtr(day0.Add(2 * 24 * time.Hour).Format(time.RFC3339)),
		LockedUntil: strPtr(explicitLock),
	})
	if err != nil {
		t.Fatalf("create lock-exp: %v", err)
	}
	if n, err := st.DeleteExpired(ctx); err != nil || n != 0 {
		t.Fatalf("expected DeleteExpired to skip actively locked record, got n=%d err=%v", n, err)
	}

	// Exact boundary (now == locked_until): 7-day lock has expired!
	current = day0.Add(DefaultCorrectionLockDuration)
	updated, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "lock-1",
		Bucket:  "team",
		Scope:   "backend",
		Title:   "Updated after lock expiry",
		Content: "Port changed to 9443.",
	})
	if err != nil || isNew {
		t.Fatalf("expected non-forced overwrite to succeed at lock boundary, got isNew=%v err=%v", isNew, err)
	}
	if updated.Title != "Updated after lock expiry" {
		t.Fatalf("unexpected updated title: %q", updated.Title)
	}

	// Non-forced delete also succeeds once lock expires.
	deleted, err := st.DeleteMemory(ctx, "lock-1")
	if err != nil || !deleted {
		t.Fatalf("expected non-forced delete to succeed after lock expiry, got deleted=%v err=%v", deleted, err)
	}

	// Once lock-exp's explicit lock expires, DeleteExpired removes it.
	current = day0.Add(10 * 24 * time.Hour)
	if n, err := st.DeleteExpired(ctx); err != nil || n != 1 {
		t.Fatalf("expected DeleteExpired to delete lock-exp after lock expiry, got n=%d err=%v", n, err)
	}
}

func TestForceOverrideAndFlagTransitions(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetNowFunc(func() time.Time { return now })

	// Create a pinned + correction-locked memory.
	orig, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:             "force-1",
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Original",
		Content:        "Initial protected content.",
		Pinned:         boolPtr(true),
		CorrectionLock: true,
	})
	if err != nil {
		t.Fatalf("create force-1: %v", err)
	}
	if !orig.Pinned || orig.LockedUntil == nil {
		t.Fatalf("expected pinned and locked_until set: %+v", orig)
	}

	// Forced update omitting Pinned and LockedUntil preserves both.
	preserved, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "force-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Forced v2",
		Content: "Updated while keeping protection.",
		Force:   true,
	})
	if err != nil || isNew {
		t.Fatalf("forced update preserving flags: isNew=%v err=%v", isNew, err)
	}
	if !preserved.Pinned || preserved.LockedUntil == nil || *preserved.LockedUntil != *orig.LockedUntil {
		t.Fatalf("expected pinned and locked_until preserved, got %+v", preserved)
	}

	// Forced update unpinning and clearing lock with empty string.
	cleared, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:          "force-1",
		Bucket:      "team",
		Scope:       "ops",
		Title:       "Forced v3",
		Content:     "Unpinned and unlocked.",
		Pinned:      boolPtr(false),
		LockedUntil: strPtr(""),
		Force:       true,
	})
	if err != nil {
		t.Fatalf("forced update clearing protection: %v", err)
	}
	if cleared.Pinned || cleared.LockedUntil != nil {
		t.Fatalf("expected pinned=false and locked_until=nil, got %+v", cleared)
	}

	// Now non-forced overwrite succeeds.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "force-1", Bucket: "team", Scope: "ops", Title: "Unprotected v4", Content: "Allowed now.",
	}); err != nil {
		t.Fatalf("expected unprotected update to succeed, got %v", err)
	}

	// Re-pin and test DeleteMemory / DeleteMemoryReturning with WithForce(true).
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "force-del-1", Bucket: "team", Scope: "ops", Title: "Pinned delete", Content: "Pinned.", Pinned: boolPtr(true),
	}); err != nil {
		t.Fatalf("create force-del-1: %v", err)
	}
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "force-del-2", Bucket: "team", Scope: "ops", Title: "Locked delete", Content: "Locked.", CorrectionLock: true,
	}); err != nil {
		t.Fatalf("create force-del-2: %v", err)
	}

	ok, err := st.DeleteMemory(ctx, "force-del-1", WithForce(true))
	if err != nil || !ok {
		t.Fatalf("DeleteMemory WithForce(true) failed: ok=%v err=%v", ok, err)
	}
	mem, ok, err := st.DeleteMemoryReturning(ctx, "force-del-2", WithForce(true))
	if err != nil || !ok || mem.ID != "force-del-2" || mem.LockedUntil == nil {
		t.Fatalf("DeleteMemoryReturning WithForce(true) failed: mem=%+v ok=%v err=%v", mem, ok, err)
	}

	// Validation error for malformed locked_until.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "ops", Title: "Bad lock", Content: "Bad timestamp",
		LockedUntil: strPtr("not-a-timestamp"),
	})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid locked_until, got %v", err)
	}
}

func TestProtectionFieldsReturnedBySearchIndexAndList(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetNowFunc(func() time.Time { return now })

	wantLock := now.Add(DefaultCorrectionLockDuration).Format(time.RFC3339)
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID:             "vis-1",
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Critical runbook invariant",
		Content:        "Always verify backups before failover.",
		Tags:           []string{"runbook"},
		Pinned:         boolPtr(true),
		CorrectionLock: true,
	})
	if err != nil {
		t.Fatalf("upsert vis-1: %v", err)
	}

	// GetMemory
	got, err := st.GetMemory(ctx, "vis-1", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if !got.Pinned || got.LockedUntil == nil || *got.LockedUntil != wantLock {
		t.Fatalf("GetMemory missing protection fields: %+v", got)
	}

	// Search (ranked FTS5)
	sr, err := st.Search(ctx, SearchParams{Query: "failover invariant", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil || sr.Count != 1 {
		t.Fatalf("Search ranked: res=%+v err=%v", sr, err)
	}
	if !sr.Results[0].Pinned || sr.Results[0].LockedUntil == nil || *sr.Results[0].LockedUntil != wantLock {
		t.Fatalf("Search ranked missing protection fields: %+v", sr.Results[0])
	}

	// Search (recent empty query)
	recent, err := st.Search(ctx, SearchParams{Query: "", Bucket: "team", Limit: 5})
	if err != nil || recent.Count != 1 {
		t.Fatalf("Search recent: res=%+v err=%v", recent, err)
	}
	if !recent.Results[0].Pinned || recent.Results[0].LockedUntil == nil || *recent.Results[0].LockedUntil != wantLock {
		t.Fatalf("Search recent missing protection fields: %+v", recent.Results[0])
	}

	// Index (ranked and recent)
	idxRanked, err := st.Index(ctx, IndexParams{Query: "failover", Bucket: "team", Limit: 5})
	if err != nil || idxRanked.Count != 1 {
		t.Fatalf("Index ranked: res=%+v err=%v", idxRanked, err)
	}
	if !idxRanked.Items[0].Pinned || idxRanked.Items[0].LockedUntil == nil || *idxRanked.Items[0].LockedUntil != wantLock {
		t.Fatalf("Index ranked missing protection fields: %+v", idxRanked.Items[0])
	}
	idxRecent, err := st.Index(ctx, IndexParams{Bucket: "team", Limit: 5})
	if err != nil || idxRecent.Count != 1 {
		t.Fatalf("Index recent: res=%+v err=%v", idxRecent, err)
	}
	if !idxRecent.Items[0].Pinned || idxRecent.Items[0].LockedUntil == nil || *idxRecent.Items[0].LockedUntil != wantLock {
		t.Fatalf("Index recent missing protection fields: %+v", idxRecent.Items[0])
	}

	// ListMemoriesWithEmbeddings
	listed, err := st.ListMemoriesWithEmbeddings(ctx, "team")
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListMemoriesWithEmbeddings: len=%d err=%v", len(listed), err)
	}
	if !listed[0].Pinned || listed[0].LockedUntil == nil || *listed[0].LockedUntil != wantLock {
		t.Fatalf("ListMemoriesWithEmbeddings missing protection fields: %+v", listed[0])
	}
}

func TestSchemaV4ToV5Migration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v4.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open v4 db: %v", err)
	}

	v4DDL := []string{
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
			mentions TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, embedding_json, created_at, updated_at, mentions)
		 VALUES ('v4-1', 'team', 'ops', 'Existing v4 record', 'Pre-migration content.', '["ops"]', 'cli', NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '[]')`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions)
		 VALUES ('v4-1', 'Existing v4 record', 'Pre-migration content.', 'ops', 'ops', '')`,
	}
	for _, stmt := range v4DDL {
		if _, err := rawDB.Exec(stmt); err != nil {
			t.Fatalf("exec v4 ddl: %v", err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close v4 db: %v", err)
	}

	ctx := context.Background()
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open migrated v5 db: %v", err)
	}
	defer st.Close()

	if st.SchemaVersion() != SchemaVersion || SchemaVersion < 7 {
		t.Fatalf("expected SchemaVersion>=7 matching constant, got %d (const %d)", st.SchemaVersion(), SchemaVersion)
	}

	mem, err := st.GetMemory(ctx, "v4-1", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory v4-1: %v", err)
	}
	if mem.Pinned || mem.LockedUntil != nil {
		t.Fatalf("expected default pinned=false and locked_until=nil after migration, got %+v", mem)
	}

	// Pin the migrated record and verify protection is enforced.
	updated, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "v4-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Existing v4 record",
		Content: "Now pinned.",
		Pinned:  boolPtr(true),
	})
	if err != nil || created || !updated.Pinned {
		t.Fatalf("pin migrated record: created=%v res=%+v err=%v", created, updated, err)
	}
	if _, err := st.DeleteMemory(ctx, "v4-1"); !errors.Is(err, ErrProtected) {
		t.Fatalf("expected ErrProtected on pinned migrated record, got %v", err)
	}
}
