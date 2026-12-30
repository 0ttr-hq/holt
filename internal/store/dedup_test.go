package store

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestPassiveDedupMergesAboveThreshold(t *testing.T) {
	ctx := context.Background()

	// Vector lookup keyed by title for exact cosine control.
	// cos([1,0,0], [0.95, sqrt(1-0.95^2), 0]) = 0.95 > 0.92 (dedup!)
	// cos([0.95, 0.312, 0], [0.91, 0, sqrt(1-0.91^2)]) = 0.8645 <= 0.92 (distinct!)
	vectors := map[string][]float64{
		"Deploy port config":          {1.0, 0.0, 0.0},
		"Deployment port note":        {0.95, math.Sqrt(1 - 0.95*0.95), 0.0},
		"Unrelated borderline memory": {0.91, 0.0, math.Sqrt(1 - 0.91*0.91)},
	}

	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for title, vec := range vectors {
			if strings.HasPrefix(text, title) {
				return vec, nil
			}
		}
		return []float64{0, 0, 1}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// First write creates a new memory.
	first, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Deploy port config",
		Content:       "Holt runs on memory.example.local port 8792.",
		Tags:          []string{"deploy", "ports"},
		SourceHarness: "agent-a",
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if !created || first.Deduplicated || first.OccurrenceCount != 1 {
		t.Fatalf("unexpected first result: created=%v res=%+v", created, first)
	}

	// Second write without ID has cosine 0.95 > 0.92: should merge into first.
	second, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Deployment port note",
		Content:       "Holt runs on memory.example.local port 8792 with nomic-embed-text.",
		Tags:          []string{"ports", "ollama"},
		SourceHarness: "agent-b",
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if created {
		t.Fatalf("expected passive dedup to return created=false, got true")
	}
	if !second.Deduplicated {
		t.Fatalf("expected Deduplicated=true, got %+v", second)
	}
	if second.ID != first.ID {
		t.Fatalf("expected merged ID %q, got %q", first.ID, second.ID)
	}
	if second.OccurrenceCount != 2 {
		t.Fatalf("expected occurrence_count=2, got %d", second.OccurrenceCount)
	}
	if second.CreatedAt != first.CreatedAt {
		t.Fatalf("expected created_at preserved (%s), got %s", first.CreatedAt, second.CreatedAt)
	}
	for _, wantTag := range []string{"deploy", "ports", "ollama"} {
		if !slices.Contains(second.Tags, wantTag) {
			t.Fatalf("expected merged tags to contain %q, got %v", wantTag, second.Tags)
		}
	}

	// Store count should still be 1.
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 1 {
		t.Fatalf("expected 1 memory after dedup merge, got cnt=%d err=%v", cnt, err)
	}

	// Third write has cosine 0.91 <= 0.92: should create a distinct memory.
	third, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "backend",
		Title:         "Unrelated borderline memory",
		Content:       "Distinct fact just below 0.92 threshold.",
		Tags:          []string{"misc"},
		SourceHarness: "agent-c",
	})
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	if !created || third.Deduplicated || third.ID == first.ID {
		t.Fatalf("expected new distinct memory for cosine=0.91, got created=%v res=%+v", created, third)
	}

	cnt, err = st.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 memories, got cnt=%d err=%v", cnt, err)
	}
}

func TestPassiveDedupRespectsBucketAndScopeIsolation(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	r1, c1, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "personal", Scope: "global", Title: "Note", Content: "Shared text.",
	})
	if err != nil || !c1 {
		t.Fatalf("r1: created=%v err=%v", c1, err)
	}
	r2, c2, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "global", Title: "Note", Content: "Shared text.",
	})
	if err != nil || !c2 || r2.ID == r1.ID {
		t.Fatalf("team/global must not dedup into personal/global: c2=%v r2=%+v err=%v", c2, r2, err)
	}
	r3, c3, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "backend", Title: "Note", Content: "Shared text.",
	})
	if err != nil || !c3 || r3.ID == r2.ID {
		t.Fatalf("team/backend must not dedup into team/global: c3=%v r3=%+v err=%v", c3, r3, err)
	}

	cnt, err := st.Count(ctx)
	if err != nil || cnt != 3 {
		t.Fatalf("expected 3 isolated memories, got %d (err=%v)", cnt, err)
	}
}

func TestPassiveDedupPreservesRicherContentAndExplicitID(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	rich, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "SQLite WAL config",
		Content:       "Enable WAL mode and synchronous=NORMAL for concurrent reads.",
		Tags:          []string{"sqlite"},
		SourceHarness: "agent-a",
	})
	if err != nil || !created {
		t.Fatalf("rich insert: created=%v err=%v", created, err)
	}

	// Shorter subset duplicate should keep richer existing content while merging tags.
	dup, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "ops",
		Title:         "WAL note",
		Content:       "Enable WAL mode",
		Tags:          []string{"wal"},
		SourceHarness: "unknown",
	})
	if err != nil || created || !dup.Deduplicated || dup.ID != rich.ID {
		t.Fatalf("expected dedup merge into rich: created=%v res=%+v err=%v", created, dup, err)
	}
	if dup.Content != rich.Content {
		t.Fatalf("expected richer content preserved, got %q", dup.Content)
	}
	if dup.SourceHarness != "agent-a" {
		t.Fatalf("expected existing harness preserved when incoming is unknown, got %q", dup.SourceHarness)
	}
	if !slices.Contains(dup.Tags, "sqlite") || !slices.Contains(dup.Tags, "wal") {
		t.Fatalf("expected merged tags, got %v", dup.Tags)
	}

	// Explicit distinct ID bypasses passive dedup.
	explicit, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "explicit-custom-id",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Explicit ID entry",
		Content: "Separate record with caller-managed ID.",
	})
	if err != nil || !created || explicit.Deduplicated || explicit.ID != "explicit-custom-id" {
		t.Fatalf("expected explicit ID create, got created=%v res=%+v err=%v", created, explicit, err)
	}
}

func TestPassiveDedupShorterParaphraseDoesNotOverwriteLonger(t *testing.T) {
	ctx := context.Background()

	// All three variants share cosine > 0.92 so passive dedup triggers on each write.
	vectors := map[string][]float64{
		"Holt production deployment": {1.0, 0.0, 0.0},
		"Deploy note":                {0.96, math.Sqrt(1 - 0.96*0.96), 0.0},
		"Expanded Holt deployment":   {0.97, 0.0, math.Sqrt(1 - 0.97*0.97)},
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for prefix, vec := range vectors {
			if strings.HasPrefix(text, prefix) {
				return vec, nil
			}
		}
		return []float64{0, 0, 1}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	richContent := "Holt runs on memory.example.local port 8792 behind Caddy with SQLite WAL mode, synchronous=NORMAL, and nomic-embed-text embeddings served by local Ollama on port 11434."
	original, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Holt production deployment",
		Content:       richContent,
		Tags:          []string{"holt", "deploy"},
		SourceHarness: "agent-a",
	})
	if err != nil || !created {
		t.Fatalf("original upsert: created=%v err=%v", created, err)
	}

	// Shorter near-duplicate paraphrase (NOT a substring of original) must NOT overwrite richContent.
	shorterParaphrase := "Service listens on 8792 with WAL SQLite and local Ollama."
	if strings.Contains(richContent, shorterParaphrase) {
		t.Fatalf("test setup error: paraphrase must not be a literal substring")
	}
	merged, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Deploy note",
		Content:       shorterParaphrase,
		Tags:          []string{"ollama"},
		SourceHarness: "agent-b",
	})
	if err != nil {
		t.Fatalf("paraphrase upsert: %v", err)
	}
	if created || !merged.Deduplicated || merged.ID != original.ID {
		t.Fatalf("expected dedup merge into %q, got created=%v res=%+v", original.ID, created, merged)
	}
	if merged.Content != richContent {
		t.Fatalf("shorter paraphrase overwrote longer memory:\ngot:  %q\nwant: %q", merged.Content, richContent)
	}
	if merged.Title != original.Title {
		t.Fatalf("expected original title %q preserved, got %q", original.Title, merged.Title)
	}
	if merged.OccurrenceCount != 2 {
		t.Fatalf("expected occurrence_count=2, got %d", merged.OccurrenceCount)
	}
	for _, tag := range []string{"holt", "deploy", "ollama"} {
		if !slices.Contains(merged.Tags, tag) {
			t.Fatalf("expected merged tags to contain %q, got %v", tag, merged.Tags)
		}
	}

	// Verify persisted DB row also preserved the richer content.
	persisted, err := st.GetMemory(ctx, original.ID, "verify", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if persisted.Content != richContent {
		t.Fatalf("persisted content was overwritten: got %q", persisted.Content)
	}

	// A strictly longer paraphrase should still upgrade the stored memory.
	evenRicher := richContent + " Nightly distillation runs at 03:00 UTC and prunes stale memories after 30 days."
	upgraded, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Expanded Holt deployment",
		Content:       evenRicher,
		Tags:          []string{"distill"},
		SourceHarness: "agent-c",
	})
	if err != nil {
		t.Fatalf("longer paraphrase upsert: %v", err)
	}
	if created || !upgraded.Deduplicated || upgraded.ID != original.ID {
		t.Fatalf("expected dedup merge into %q, got created=%v res=%+v", original.ID, created, upgraded)
	}
	if upgraded.Content != evenRicher {
		t.Fatalf("expected longer incoming content to upgrade memory, got %q", upgraded.Content)
	}
	if upgraded.OccurrenceCount != 3 {
		t.Fatalf("expected occurrence_count=3, got %d", upgraded.OccurrenceCount)
	}
}

func TestPassiveDedupCacheRefreshesAfterExternalWrite(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "external.db")
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}

	st, err := Open(dbPath, emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	first, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "global",
		Title:   "External test",
		Content: "Initial memory.",
	})
	if err != nil || !created {
		t.Fatalf("first insert failed: %v", err)
	}

	// Delete the row through a separate SQLite connection (simulating holt distill).
	extDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open external sqlite: %v", err)
	}
	if _, err := extDB.Exec("DELETE FROM memories WHERE id = ?", first.ID); err != nil {
		extDB.Close()
		t.Fatalf("external delete: %v", err)
	}
	if err := extDB.Close(); err != nil {
		t.Fatalf("close external sqlite: %v", err)
	}

	// Next write must detect external change via PRAGMA data_version and create fresh row.
	second, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "global",
		Title:   "External test",
		Content: "Initial memory.",
	})
	if err != nil {
		t.Fatalf("second insert: %v", err)
	}
	if !created || second.Deduplicated || second.ID == first.ID {
		t.Fatalf("expected fresh insert after external delete, got created=%v res=%+v", created, second)
	}
}

func TestPassiveDedupFastInlineLatency(t *testing.T) {
	ctx := context.Background()
	// Generate 200 distinct 64-dim unit vectors so each write scans the vector cache.
	const dim = 64
	counter := 0
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		v := make([]float64, dim)
		idx := counter % dim
		angle := float64(counter/dim) * 0.7
		v[idx] = math.Cos(angle)
		v[(idx+1)%dim] = math.Sin(angle)
		counter++
		return v, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	start := time.Now()
	for range 100 {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "bench",
			Title:   "Bench entry",
			Content: "Fast inline dedup benchmark content.",
		})
		if err != nil {
			t.Fatalf("upsert failed: %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("100 inline dedup writes took %v, expected well under 5s", elapsed)
	}
}

func floatPtr(v float64) *float64 {
	return &v
}

func TestPerWriteDedupThresholdOverrideAndValidation(t *testing.T) {
	ctx := context.Background()

	// Anchor content is longer than "Similar 0.85 a" so anchor retains its [1,0,0] vector
	// on merge, while "Similar 0.85 b" also has cosine=0.85 with [1,0,0].
	vectors := map[string][]float64{
		"Anchor entry":     {1.0, 0.0, 0.0},
		"Similar 0.85 a":   {0.85, math.Sqrt(1 - 0.85*0.85), 0.0},
		"Similar 0.85 b":   {0.85, 0.0, math.Sqrt(1 - 0.85*0.85)},
		"Identical no-dup": {1.0, 0.0, 0.0},
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for prefix, vec := range vectors {
			if strings.HasPrefix(text, prefix) {
				return vec, nil
			}
		}
		return []float64{0.0, 1.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	anchor, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Anchor entry",
		Content: "Primary service port configuration with full operational details.",
	})
	if err != nil || !created {
		t.Fatalf("anchor upsert: created=%v err=%v", created, err)
	}

	// Lower per-write threshold (0.80) merges cosine=0.85 into anchor.
	merged, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Similar 0.85 a",
		Content:        "Primary service port config note.",
		DedupThreshold: floatPtr(0.80),
	})
	if err != nil {
		t.Fatalf("merge with lower threshold: %v", err)
	}
	if created || !merged.Deduplicated || merged.ID != anchor.ID {
		t.Fatalf("expected merge into %q, got created=%v res=%+v", anchor.ID, created, merged)
	}
	if merged.DedupSimilarity <= 0.80 {
		t.Fatalf("expected DedupSimilarity > 0.80, got %v", merged.DedupSimilarity)
	}

	// Higher per-write threshold (0.95) does not merge cosine=0.85.
	distinct, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Similar 0.85 b",
		Content:        "Distinct note above default mismatch.",
		DedupThreshold: floatPtr(0.95),
	})
	if err != nil {
		t.Fatalf("distinct with higher threshold: %v", err)
	}
	if !created || distinct.Deduplicated || distinct.ID == anchor.ID {
		t.Fatalf("expected distinct creation, got created=%v res=%+v", created, distinct)
	}

	// Threshold 0 disables dedup even for identical vector (cosine=1.0).
	noDedup, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Identical no-dup",
		Content:        "Exact same vector but dedup disabled.",
		DedupThreshold: floatPtr(0),
	})
	if err != nil {
		t.Fatalf("upsert with threshold=0: %v", err)
	}
	if !created || noDedup.Deduplicated || noDedup.ID == anchor.ID {
		t.Fatalf("expected threshold=0 to bypass dedup, got created=%v res=%+v", created, noDedup)
	}

	// Out-of-range and non-finite thresholds return ValidationError.
	for _, bad := range []float64{-0.01, 1.01, math.NaN(), math.Inf(1), math.Inf(-1)} {
		_, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:         "team",
			Scope:          "ops",
			Title:          "Invalid threshold",
			Content:        "Should fail validation.",
			DedupThreshold: floatPtr(bad),
		})
		var valErr *ValidationError
		if err == nil || !strings.Contains(err.Error(), "dedup_threshold") {
			t.Fatalf("expected validation error for threshold=%v, got %v", bad, err)
		}
		if _, ok := err.(*ValidationError); !ok && valErr == nil {
			t.Fatalf("expected *ValidationError for threshold=%v, got %T", bad, err)
		}
	}
}

func TestDedupModeLinkAndValidation(t *testing.T) {
	ctx := context.Background()
	vectors := map[string][]float64{
		"Base memory":   {1.0, 0.0},
		"Linked memory": {0.96, math.Sqrt(1 - 0.96*0.96)},
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for prefix, vec := range vectors {
			if strings.HasPrefix(text, prefix) {
				return vec, nil
			}
		}
		return []float64{0.0, 1.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	base, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Base memory",
		Content:       "Database runs in WAL mode.",
		SourceRef:     "docs/db.md",
		AuthorProfile: "alice",
	})
	if err != nil || !created {
		t.Fatalf("base upsert: created=%v err=%v", created, err)
	}

	linked, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:        "team",
		Scope:         "infra",
		Title:         "Linked memory",
		Content:       "SQLite WAL mode is enabled for concurrency.",
		SourceRef:     "docs/ops.md",
		AuthorProfile: "bob",
		DedupMode:     DedupModeLink,
	})
	if err != nil {
		t.Fatalf("link upsert: %v", err)
	}
	if !created {
		t.Fatalf("expected link mode to create a new memory (created=true)")
	}
	if !linked.Deduplicated {
		t.Fatalf("expected Deduplicated=true in link mode, got %+v", linked)
	}
	if linked.DedupSimilarity <= DefaultDedupThreshold {
		t.Fatalf("expected DedupSimilarity > %v, got %v", DefaultDedupThreshold, linked.DedupSimilarity)
	}
	if linked.ID == base.ID {
		t.Fatalf("expected new ID distinct from base %q", base.ID)
	}
	if linked.RelatedID == nil || *linked.RelatedID != base.ID {
		t.Fatalf("expected RelatedID=%q, got %v", base.ID, linked.RelatedID)
	}

	// Both records persisted and linked memory retains related_id on GetMemory and Search.
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 persisted memories, got cnt=%d err=%v", cnt, err)
	}
	got, err := st.GetMemory(ctx, linked.ID, "verify", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory linked: %v", err)
	}
	if got.RelatedID == nil || *got.RelatedID != base.ID {
		t.Fatalf("expected persisted RelatedID=%q, got %v", base.ID, got.RelatedID)
	}

	// Verify access_log recorded dedup_link.
	var action string
	if err := st.DB().QueryRowContext(
		ctx,
		"SELECT action FROM access_log WHERE memory_id = ? ORDER BY id DESC LIMIT 1",
		linked.ID,
	).Scan(&action); err != nil {
		t.Fatalf("query access_log: %v", err)
	}
	if action != "dedup_link" {
		t.Fatalf("expected access_log action=dedup_link, got %q", action)
	}

	// Invalid dedup_mode returns ValidationError.
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		Bucket:    "team",
		Scope:     "infra",
		Title:     "Bad mode",
		Content:   "Should fail.",
		DedupMode: "replace",
	})
	if err == nil {
		t.Fatalf("expected error for invalid dedup_mode")
	}
	if _, ok := err.(*ValidationError); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}
}

func TestPassiveDedupSkipsExpiredVectorCacheEntries(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return now })

	expiredAt := "2026-06-01T11:00:00Z"
	exp, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:    "team",
		Scope:     "ops",
		Title:     "Expired entry",
		Content:   "Already expired record.",
		ExpiresAt: &expiredAt,
	})
	if err != nil || !created {
		t.Fatalf("expired insert: created=%v err=%v", created, err)
	}

	// Identical vector should NOT merge into or link to the expired record.
	fresh, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Fresh entry",
		Content: "New active record.",
	})
	if err != nil {
		t.Fatalf("fresh insert: %v", err)
	}
	if !created || fresh.Deduplicated || fresh.ID == exp.ID {
		t.Fatalf("expected fresh record not deduped against expired entry, got created=%v res=%+v", created, fresh)
	}
}

func TestDedupEnvInitialization(t *testing.T) {
	// Valid custom env values.
	t.Setenv("HOLT_DEDUP_THRESHOLD", "0.85")
	t.Setenv("HOLT_DEDUP_MODE", "LINK")
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open custom env: %v", err)
	}
	if st.DedupThreshold() != 0.85 {
		t.Fatalf("DedupThreshold()=%v want 0.85", st.DedupThreshold())
	}
	if st.DedupMode() != DedupModeLink {
		t.Fatalf("DedupMode()=%q want %q", st.DedupMode(), DedupModeLink)
	}
	_ = st.Close()

	// Zero threshold disables dedup.
	t.Setenv("HOLT_DEDUP_THRESHOLD", "0")
	t.Setenv("HOLT_DEDUP_MODE", "merge")
	stZero, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open zero threshold: %v", err)
	}
	if stZero.DedupThreshold() != 0 {
		t.Fatalf("DedupThreshold()=%v want 0", stZero.DedupThreshold())
	}
	if stZero.DedupMode() != DedupModeMerge {
		t.Fatalf("DedupMode()=%q want %q", stZero.DedupMode(), DedupModeMerge)
	}
	_ = stZero.Close()

	// Invalid values fall back to defaults.
	for _, bad := range []string{"-0.5", "1.5", "NaN", "Inf", "bogus"} {
		t.Setenv("HOLT_DEDUP_THRESHOLD", bad)
		t.Setenv("HOLT_DEDUP_MODE", "invalid-mode")
		stFallback, err := Open(":memory:", nil)
		if err != nil {
			t.Fatalf("Open fallback (%q): %v", bad, err)
		}
		if stFallback.DedupThreshold() != DefaultDedupThreshold {
			t.Fatalf("threshold %q: got %v want %v", bad, stFallback.DedupThreshold(), DefaultDedupThreshold)
		}
		if stFallback.DedupMode() != DefaultDedupMode {
			t.Fatalf("mode invalid: got %q want %q", stFallback.DedupMode(), DefaultDedupMode)
		}
		_ = stFallback.Close()
	}
}
