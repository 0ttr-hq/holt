package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIndexStatsEmpty(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	stats, err := st.IndexStats(ctx)
	if err != nil {
		t.Fatalf("IndexStats: %v", err)
	}
	if stats.ActiveCount != 0 || stats.FTS5Count != 0 || stats.VectorCount != 0 || stats.FTSVectorDrift != 0 {
		t.Fatalf("expected all zero stats on empty store, got %+v", stats)
	}
}

func TestIndexStatsActiveFilters(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		return deterministicVector(text), nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return fixedNow })

	past := fixedNow.Add(-24 * time.Hour).Format(time.RFC3339)
	future := fixedNow.Add(24 * time.Hour).Format(time.RFC3339)

	// 1. Standard active memory.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "active-plain",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Active plain memory",
		Content: "Always active because no expiry, invalidation, or archive.",
	}); err != nil {
		t.Fatalf("upsert active-plain: %v", err)
	}

	// 2. Active memory with future expires_at and future invalid_at.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:        "active-future",
		Bucket:    "team",
		Scope:     "ops",
		Title:     "Active future bounds",
		Content:   "Still active because expires_at and invalid_at are in the future.",
		ExpiresAt: &future,
		InvalidAt: &future,
	}); err != nil {
		t.Fatalf("upsert active-future: %v", err)
	}

	// 3. Expired memory.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:        "expired-1",
		Bucket:    "team",
		Scope:     "ops",
		Title:     "Expired memory",
		Content:   "This memory expired yesterday.",
		ExpiresAt: &past,
	}); err != nil {
		t.Fatalf("upsert expired-1: %v", err)
	}

	// 4. Superseded / invalidated memory via SupersedeMemory.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "superseded-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Superseded memory",
		Content: "Will be marked invalid via SupersedeMemory.",
		ValidAt: &past,
	}); err != nil {
		t.Fatalf("upsert superseded-1: %v", err)
	}
	if _, err := st.SupersedeMemory(ctx, "superseded-1", &past); err != nil {
		t.Fatalf("SupersedeMemory: %v", err)
	}

	// 5. Invalidated memory at exact now (invalid_at <= now is excluded).
	nowStr := fixedNow.Format(time.RFC3339)
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:        "invalid-now",
		Bucket:    "team",
		Scope:     "ops",
		Title:     "Invalidated at now",
		Content:   "Invalidated at current timestamp.",
		ValidAt:   &past,
		InvalidAt: &nowStr,
	}); err != nil {
		t.Fatalf("upsert invalid-now: %v", err)
	}

	// 6. Archived memory.
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "archived-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Archived memory",
		Content: "Will be soft-archived.",
	}); err != nil {
		t.Fatalf("upsert archived-1: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, "UPDATE memories SET archived_at = ? WHERE id = ?", past, "archived-1"); err != nil {
		t.Fatalf("mark archived-1: %v", err)
	}

	stats, err := st.IndexStats(ctx)
	if err != nil {
		t.Fatalf("IndexStats: %v", err)
	}
	if stats.ActiveCount != 2 {
		t.Fatalf("ActiveCount=%d want 2 (full stats=%+v)", stats.ActiveCount, stats)
	}
	if stats.FTS5Count != 6 {
		t.Fatalf("FTS5Count=%d want 6", stats.FTS5Count)
	}
	if stats.VectorCount != 6 {
		t.Fatalf("VectorCount=%d want 6", stats.VectorCount)
	}
	if stats.FTSVectorDrift != 0 {
		t.Fatalf("FTSVectorDrift=%d want 0", stats.FTSVectorDrift)
	}
}

func TestIndexStatsDriftCases(t *testing.T) {
	ctx := context.Background()

	t.Run("orphaned_fts5_row", func(t *testing.T) {
		emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
			return deterministicVector(text), nil
		}}
		st, err := Open(":memory:", emb)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		if _, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "mem-1",
			Bucket:  "team",
			Scope:   "backend",
			Title:   "Embedded memory",
			Content: "Stored with sqlite FTS5 and vector embedding.",
		}); err != nil {
			t.Fatalf("UpsertMemory: %v", err)
		}

		before, err := st.IndexStats(ctx)
		if err != nil {
			t.Fatalf("IndexStats before: %v", err)
		}
		if before.ActiveCount != 1 || before.FTS5Count != 1 || before.VectorCount != 1 || before.FTSVectorDrift != 0 {
			t.Fatalf("unexpected stats before mismatch: %+v", before)
		}

		if _, err := st.DB().ExecContext(
			ctx,
			"INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES (?, ?, ?, ?, ?, ?)",
			"orphan-1", "Orphan", "Orphaned FTS5 row", "", "backend", "",
		); err != nil {
			t.Fatalf("insert orphaned FTS5 row: %v", err)
		}

		after, err := st.IndexStats(ctx)
		if err != nil {
			t.Fatalf("IndexStats after: %v", err)
		}
		if after.ActiveCount != 1 || after.FTS5Count != 2 || after.VectorCount != 1 || after.FTSVectorDrift != 1 {
			t.Fatalf("expected drift=1 with orphaned FTS5 row, got %+v", after)
		}
	})

	t.Run("unembedded_memory", func(t *testing.T) {
		shouldFail := false
		emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
			if shouldFail {
				return nil, errors.New("ollama unavailable")
			}
			return deterministicVector(text), nil
		}}
		st, err := Open(":memory:", emb)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		st.SetDedupThreshold(0)

		res1, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "mem-embedded",
			Bucket:  "team",
			Scope:   "backend",
			Title:   "Embedded memory",
			Content: "Has vector embedding.",
		})
		if err != nil || !res1.Embedded {
			t.Fatalf("upsert embedded: res=%+v err=%v", res1, err)
		}

		shouldFail = true
		res2, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "mem-unembedded",
			Bucket:  "team",
			Scope:   "backend",
			Title:   "Unembedded memory",
			Content: "Stored while embedder was unavailable.",
		})
		if err != nil || res2.Embedded {
			t.Fatalf("upsert unembedded: res=%+v err=%v", res2, err)
		}

		stats, err := st.IndexStats(ctx)
		if err != nil {
			t.Fatalf("IndexStats: %v", err)
		}
		if stats.ActiveCount != 2 || stats.FTS5Count != 2 || stats.VectorCount != 1 || stats.FTSVectorDrift != 1 {
			t.Fatalf("expected active=2 fts5=2 vector=1 drift=1, got %+v", stats)
		}
	})

	t.Run("negative_drift_and_blank_embedding", func(t *testing.T) {
		emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
			return deterministicVector(text), nil
		}}
		st, err := Open(":memory:", emb)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		st.SetDedupThreshold(0)

		if _, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "mem-1",
			Bucket:  "team",
			Scope:   "backend",
			Title:   "First",
			Content: "First embedded memory.",
		}); err != nil {
			t.Fatalf("upsert mem-1: %v", err)
		}
		if _, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "mem-2",
			Bucket:  "team",
			Scope:   "backend",
			Title:   "Second",
			Content: "Second embedded memory.",
		}); err != nil {
			t.Fatalf("upsert mem-2: %v", err)
		}

		// Delete both FTS rows -> FTS5Count=0, VectorCount=2, drift=-2.
		if _, err := st.DB().ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", "mem-1"); err != nil {
			t.Fatalf("delete fts row: %v", err)
		}
		// Blank whitespace embedding_json should not count as a vector.
		if _, err := st.DB().ExecContext(ctx, "UPDATE memories SET embedding_json = '   ' WHERE id = ?", "mem-2"); err != nil {
			t.Fatalf("blank embedding: %v", err)
		}
		// Now: FTS5 has mem-2 (1), Vector has mem-1 (1) -> drift 0. Delete mem-2 FTS -> FTS5=0, Vector=1, drift=-1.
		if _, err := st.DB().ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", "mem-2"); err != nil {
			t.Fatalf("delete second fts row: %v", err)
		}

		stats, err := st.IndexStats(ctx)
		if err != nil {
			t.Fatalf("IndexStats: %v", err)
		}
		if stats.FTS5Count != 0 || stats.VectorCount != 1 || stats.FTSVectorDrift != -1 {
			t.Fatalf("expected fts5=0 vector=1 drift=-1, got %+v", stats)
		}
	})
}

func TestIndexStatsReadOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "readonly-check",
		Bucket:  "personal",
		Scope:   "global",
		Title:   "Read-only verification",
		Content: "IndexStats must never mutate access_log or access_count.",
	}); err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	var beforeAccessLogCount int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM access_log").Scan(&beforeAccessLogCount); err != nil {
		t.Fatalf("count access_log before: %v", err)
	}

	if _, err := st.IndexStats(ctx); err != nil {
		t.Fatalf("IndexStats: %v", err)
	}

	var afterAccessLogCount int
	if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM access_log").Scan(&afterAccessLogCount); err != nil {
		t.Fatalf("count access_log after: %v", err)
	}
	if afterAccessLogCount != beforeAccessLogCount {
		t.Fatalf("IndexStats mutated access_log: before=%d after=%d", beforeAccessLogCount, afterAccessLogCount)
	}

	mem, err := st.GetMemory(ctx, "readonly-check", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if mem.AccessCount != 0 || mem.LastAccessedAt != nil {
		t.Fatalf("expected unmodified access counters, got access_count=%d last_accessed_at=%v", mem.AccessCount, mem.LastAccessedAt)
	}
}
