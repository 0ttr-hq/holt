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
		Content:       "Holt runs on db-01.example.internal port 8792.",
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
		Content:       "Holt runs on db-01.example.internal port 8792 with nomic-embed-text.",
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

	richContent := "Holt runs on db-01.example.internal port 8792 behind Caddy with SQLite WAL mode, synchronous=NORMAL, and nomic-embed-text embeddings served by local Ollama on port 11434."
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

func TestIDFuncNamesOnlyNewMemories(t *testing.T) {
	ctx := context.Background()
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		switch {
		case strings.HasPrefix(text, "Relay"):
			return []float64{1, 0, 0}, nil
		case strings.HasPrefix(text, "Gate"):
			return []float64{0, 1, 0}, nil
		}
		return []float64{0, 0, 1}, nil
	}}
	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	made := 0
	st.SetIDFunc(func() string {
		made++
		return strings.Repeat("a", made)
	})
	write := func(id, title string) UpsertResult {
		t.Helper()
		res, _, err := st.UpsertMemory(ctx, UpsertInput{ID: id, Bucket: "team", Scope: "ops", Title: title, Content: title + " for the yard."})
		if err != nil {
			t.Fatalf("upsert %q: %v", title, err)
		}
		return res
	}
	if got := write("", "Relay limit"); got.ID != "a" {
		t.Fatalf("a new memory got id %q, want a", got.ID)
	}
	if got := write("", "Relay limit again"); got.ID != "a" || !got.Deduplicated || made != 1 {
		t.Fatalf("a duplicate must merge before an id is made: %+v after %d ids", got, made)
	}
	if got := write("mine", "Gate hours"); got.ID != "mine" || made != 1 {
		t.Fatalf("an explicit id must win: %+v after %d ids", got, made)
	}
	st.SetIDFunc(nil)
	if got := write("", "Crane load"); got.Deduplicated || len(got.ID) < 8 || made != 1 {
		t.Fatalf("nil must restore random ids: %+v after %d ids", got, made)
	}
}
