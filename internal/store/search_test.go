package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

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
