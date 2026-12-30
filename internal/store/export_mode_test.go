package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type fixedVecEmbedder map[string][]float64

func (f fixedVecEmbedder) Embed(_ context.Context, text string) ([]float64, error) {
	if v, ok := f[text]; ok {
		return v, nil
	}
	return []float64{1, 0, 0}, nil
}

func TestSearchModesFTSAndVector(t *testing.T) {
	emb := fixedVecEmbedder{
		"Alpha title\n\nAlpha content": {1, 0, 0},
		"Beta title\n\nBeta content":   {0, 1, 0},
		"Alpha":                        {0, 1, 0}, // query vector points at Beta while text matches Alpha
	}
	st, err := Open(filepath.Join(t.TempDir(), "modes.db"), emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "a1", Bucket: "team", Scope: "s", Title: "Alpha title", Content: "Alpha content",
	}); err != nil {
		t.Fatalf("upsert a1: %v", err)
	}
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "b1", Bucket: "team", Scope: "s", Title: "Beta title", Content: "Beta content",
	}); err != nil {
		t.Fatalf("upsert b1: %v", err)
	}

	ftsRes, err := st.Search(ctx, SearchParams{Query: "Alpha", Mode: "fts", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search fts: %v", err)
	}
	if ftsRes.Mode != "fts5_only" || len(ftsRes.Results) != 1 || ftsRes.Results[0].ID != "a1" {
		t.Fatalf("unexpected fts result: %+v", ftsRes)
	}

	vecRes, err := st.Search(ctx, SearchParams{Query: "Alpha", Mode: "vector", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search vector: %v", err)
	}
	if vecRes.Mode != "vector" || len(vecRes.Results) != 1 || vecRes.Results[0].ID != "b1" {
		t.Fatalf("unexpected vector result: %+v", vecRes)
	}

	if _, err := st.Search(ctx, SearchParams{Query: "Alpha", Mode: "bogus", Limit: 10}); err == nil {
		t.Fatalf("expected validation error for invalid mode")
	}
}

func TestExportNonExpiredMemoriesDeterministicOrder(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "export.db"), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	now := base
	st.SetNowFunc(func() time.Time { return now })

	ctx := context.Background()
	past := base.Add(-time.Hour).Format(time.RFC3339)
	future := base.Add(24 * time.Hour).Format(time.RFC3339)

	// Same created_at tie-broken by id ASC.
	for _, in := range []UpsertInput{
		{ID: "id-b", Bucket: "team", Scope: "s", Title: "B", Content: "content B"},
		{ID: "id-a", Bucket: "team", Scope: "s", Title: "A", Content: "content A"},
		{ID: "id-exp", Bucket: "team", Scope: "s", Title: "Expired", Content: "old", ExpiresAt: &past},
	} {
		if _, _, err := st.UpsertMemory(ctx, in); err != nil {
			t.Fatalf("seed %s: %v", in.ID, err)
		}
	}

	now = base.Add(time.Minute)
	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID: "id-c", Bucket: "team", Scope: "s", Title: "C", Content: "content C", ExpiresAt: &future,
	}); err != nil {
		t.Fatalf("seed id-c: %v", err)
	}

	exported, err := st.ExportNonExpiredMemories(ctx)
	if err != nil {
		t.Fatalf("ExportNonExpiredMemories: %v", err)
	}
	if len(exported) != 3 {
		t.Fatalf("exported len=%d want 3", len(exported))
	}
	wantOrder := []string{"id-a", "id-b", "id-c"}
	for i, want := range wantOrder {
		if exported[i].ID != want {
			t.Fatalf("exported[%d].ID=%q want %q", i, exported[i].ID, want)
		}
	}
}
