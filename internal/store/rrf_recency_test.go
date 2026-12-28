package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRRFScoringHybrid(t *testing.T) {
	ctx := context.Background()
	vectors := map[string][]float64{
		"rrf-query":    {1.0, 0.0, 0.0},
		"doc-both":     {0.8, 0.6, 0.0}, // vector rank 2 (cos 0.8)
		"doc-vec-only": {1.0, 0.0, 0.0}, // vector rank 1 (cos 1.0)
		"doc-fts-only": {0.0, 1.0, 0.0}, // orthogonal (sim 0)
		"doc-neither":  {0.0, 0.0, 1.0}, // orthogonal (sim 0)
	}
	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if text == "cobalt" {
			return vectors["rrf-query"], nil
		}
		for key, vec := range vectors {
			if strings.Contains(text, key) {
				return vec, nil
			}
		}
		return []float64{0.0, 0.0, 1.0}, nil
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	seeds := []UpsertInput{
		{ID: "doc-both", Bucket: "team", Scope: "s", Title: "cobalt cobalt doc-both", Content: "cobalt exact triple hit"},
		{ID: "doc-fts-only", Bucket: "team", Scope: "s", Title: "doc-fts-only", Content: "single cobalt reference"},
		{ID: "doc-vec-only", Bucket: "team", Scope: "s", Title: "doc-vec-only", Content: "semantic match without keyword"},
		{ID: "doc-neither", Bucket: "team", Scope: "s", Title: "doc-neither", Content: "completely unrelated entry"},
	}
	for _, in := range seeds {
		if _, _, err := st.UpsertMemory(ctx, in); err != nil {
			t.Fatalf("seed %s: %v", in.ID, err)
		}
	}

	res, err := st.Search(ctx, SearchParams{Query: "cobalt", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Mode != "hybrid" {
		t.Fatalf("expected hybrid mode, got %q", res.Mode)
	}
	if res.Count != 3 {
		t.Fatalf("expected 3 matched results, got %d: %+v", res.Count, res.Results)
	}

	wantBoth := round6(1.0/float64(60+1) + 1.0/float64(60+2))
	wantVecOnly := round6(1.0 / float64(60+1))
	wantFTSOnly := round6(1.0 / float64(60+2))

	if res.Results[0].ID != "doc-both" || res.Results[0].Score != wantBoth {
		t.Fatalf("result[0] = (%s, %.6f), want (doc-both, %.6f)", res.Results[0].ID, res.Results[0].Score, wantBoth)
	}
	if res.Results[1].ID != "doc-vec-only" || res.Results[1].Score != wantVecOnly {
		t.Fatalf("result[1] = (%s, %.6f), want (doc-vec-only, %.6f)", res.Results[1].ID, res.Results[1].Score, wantVecOnly)
	}
	if res.Results[2].ID != "doc-fts-only" || res.Results[2].Score != wantFTSOnly {
		t.Fatalf("result[2] = (%s, %.6f), want (doc-fts-only, %.6f)", res.Results[2].ID, res.Results[2].Score, wantFTSOnly)
	}
	if res.Results[0].FTSScore <= 0 || res.Results[0].VectorScore <= 0 {
		t.Fatalf("expected both component scores populated on dual hit: %+v", res.Results[0])
	}
	if res.Results[1].FTSScore != 0 || res.Results[1].VectorScore <= 0 {
		t.Fatalf("expected vector-only component scores: %+v", res.Results[1])
	}
	if res.Results[2].FTSScore <= 0 || res.Results[2].VectorScore != 0 {
		t.Fatalf("expected fts-only component scores: %+v", res.Results[2])
	}
}

func TestRRFScoringBM25OnlyFallback(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return nil, errors.New("offline")
	}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "fts-1", Bucket: "team", Scope: "s", Title: "zephyr zephyr", Content: "zephyr primary match",
	})
	if err != nil {
		t.Fatalf("seed fts-1: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "fts-2", Bucket: "team", Scope: "s", Title: "secondary", Content: "one zephyr mention in a longer descriptive paragraph",
	})
	if err != nil {
		t.Fatalf("seed fts-2: %v", err)
	}

	res, err := st.Search(ctx, SearchParams{Query: "zephyr", Bucket: "team", Limit: 10, NoTrack: true})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Mode != "fts5_only" || res.Count != 2 {
		t.Fatalf("unexpected fallback search: %+v", res)
	}
	want1 := round6(1.0 / float64(60+1))
	want2 := round6(1.0 / float64(60+2))
	if res.Results[0].ID != "fts-1" || res.Results[0].Score != want1 || res.Results[0].VectorScore != 0 {
		t.Fatalf("result[0] = %+v, want id=fts-1 score=%.6f vec=0", res.Results[0], want1)
	}
	if res.Results[1].ID != "fts-2" || res.Results[1].Score != want2 || res.Results[1].VectorScore != 0 {
		t.Fatalf("result[1] = %+v, want id=fts-2 score=%.6f vec=0", res.Results[1], want2)
	}
}

func TestRRFCustomKEnvSetterAndQueryOverride(t *testing.T) {
	t.Setenv("HOLT_RRF_K", "10")

	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if st.RRFK() != 10 {
		t.Fatalf("expected RRFK()=10 from HOLT_RRF_K, got %d", st.RRFK())
	}

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "k-1", Bucket: "team", Scope: "s", Title: "quartz quartz", Content: "quartz high rank",
	})
	if err != nil {
		t.Fatalf("seed k-1: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "k-2", Bucket: "team", Scope: "s", Title: "other", Content: "single quartz mention inside longer text body",
	})
	if err != nil {
		t.Fatalf("seed k-2: %v", err)
	}

	resEnv, err := st.Search(ctx, SearchParams{Query: "quartz", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil {
		t.Fatalf("Search env k=10: %v", err)
	}
	if want := round6(1.0 / float64(10+1)); resEnv.Results[0].Score != want {
		t.Fatalf("env k=10 score = %.6f, want %.6f", resEnv.Results[0].Score, want)
	}

	// Setter updates default, non-positive resets to DefaultRRFK.
	st.SetRRFK(5)
	resSetter, err := st.Search(ctx, SearchParams{Query: "quartz", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil {
		t.Fatalf("Search setter k=5: %v", err)
	}
	if want := round6(1.0 / float64(5+1)); resSetter.Results[0].Score != want {
		t.Fatalf("setter k=5 score = %.6f, want %.6f", resSetter.Results[0].Score, want)
	}
	st.SetRRFK(0)
	if st.RRFK() != DefaultRRFK {
		t.Fatalf("expected SetRRFK(0) to reset to %d, got %d", DefaultRRFK, st.RRFK())
	}

	// Per-query override changes score and rank1/rank2 ratio.
	resK1, err := st.Search(ctx, SearchParams{Query: "quartz", Bucket: "team", Limit: 5, NoTrack: true, RRFK: 1})
	if err != nil {
		t.Fatalf("Search override k=1: %v", err)
	}
	resK60, err := st.Search(ctx, SearchParams{Query: "quartz", Bucket: "team", Limit: 5, NoTrack: true, RRFK: 60})
	if err != nil {
		t.Fatalf("Search override k=60: %v", err)
	}
	if resK1.Results[0].Score != round6(0.5) || resK1.Results[1].Score != round6(1.0/3.0) {
		t.Fatalf("unexpected k=1 scores: %+v", resK1.Results)
	}
	ratioK1 := resK1.Results[0].Score / resK1.Results[1].Score
	ratioK60 := resK60.Results[0].Score / resK60.Results[1].Score
	if ratioK1 <= ratioK60 {
		t.Fatalf("expected smaller k to amplify rank gap: ratio(k=1)=%.4f <= ratio(k=60)=%.4f", ratioK1, ratioK60)
	}

	// Negative RRFK returns ValidationError.
	_, err = st.Search(ctx, SearchParams{Query: "quartz", Limit: 5, RRFK: -1})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for negative RRFK, got %v", err)
	}
}

func TestRecencyDecayFormula(t *testing.T) {
	cases := []struct {
		age      float64
		halfLife float64
		want     float64
	}{
		{0, 30, 1.0},
		{30, 30, 0.5},
		{60, 30, 0.25},
		{-5, 30, 1.0},
		{30, 0, 1.0},
		{30, -10, 1.0},
	}
	for _, tc := range cases {
		got := RecencyDecay(tc.age, tc.halfLife)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("RecencyDecay(%v, %v) = %.9f, want %.9f", tc.age, tc.halfLife, got, tc.want)
		}
	}
}

func TestRecencyWeightingDisabledByDefaultAndEnabled(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	emb := mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		switch {
		case text == "obsidian":
			return []float64{1.0, 0.0}, nil
		case strings.Contains(text, "new-weak"):
			return []float64{0.0, 1.0}, nil
		default:
			return []float64{1.0, 0.0}, nil
		}
	}}

	st, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	st.SetDedupThreshold(0)

	if st.RecencyHalfLifeDays() != 0 {
		t.Fatalf("expected recency disabled by default (0), got %v", st.RecencyHalfLifeDays())
	}

	// Insert equal-relevance old (90 days ago) and new (0 days ago) memories.
	st.SetNowFunc(func() time.Time { return now.Add(-90 * 24 * time.Hour) })
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "old-rel", Bucket: "team", Scope: "s", Title: "obsidian guide", Content: "obsidian guide entry",
	})
	if err != nil {
		t.Fatalf("seed old-rel: %v", err)
	}

	st.SetNowFunc(func() time.Time { return now })
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "new-rel", Bucket: "team", Scope: "s", Title: "obsidian guide", Content: "obsidian guide entry",
	})
	if err != nil {
		t.Fatalf("seed new-rel: %v", err)
	}

	// Disabled by default: identical relevance produces identical RRF scores.
	resOff, err := st.Search(ctx, SearchParams{Query: "obsidian", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil {
		t.Fatalf("Search disabled: %v", err)
	}
	if resOff.Count != 2 {
		t.Fatalf("expected 2 results, got %d", resOff.Count)
	}
	wantTie := round6(1.0/float64(60+1) + 1.0/float64(60+1))
	if resOff.Results[0].Score != wantTie || resOff.Results[1].Score != wantTie {
		t.Fatalf("expected identical RRF scores when recency disabled: %+v (want %.6f)", resOff.Results, wantTie)
	}

	// Enable via per-query option (half_life_days = 30).
	hl := 30.0
	resOn, err := st.Search(ctx, SearchParams{
		Query: "obsidian", Bucket: "team", Limit: 5, NoTrack: true, RecencyHalfLifeDays: &hl,
	})
	if err != nil {
		t.Fatalf("Search recency=30: %v", err)
	}
	rrfTie := 1.0/float64(60+1) + 1.0/float64(60+1)
	wantNew := round6(rrfTie * (0.5 + 0.5*RecencyDecay(0, 30)))
	wantOld := round6(rrfTie * (0.5 + 0.5*RecencyDecay(90, 30)))
	if resOn.Results[0].ID != "new-rel" || resOn.Results[0].Score != wantNew {
		t.Fatalf("expected new-rel first with %.6f, got %+v", wantNew, resOn.Results[0])
	}
	if resOn.Results[1].ID != "old-rel" || resOn.Results[1].Score != wantOld {
		t.Fatalf("expected old-rel second with %.6f, got %+v", wantOld, resOn.Results[1])
	}

	// Index respects RRF k and recency half-life.
	idx, err := st.Index(ctx, IndexParams{
		Query: "obsidian", Bucket: "team", Limit: 5, RRFK: 10, RecencyHalfLifeDays: &hl,
	})
	if err != nil {
		t.Fatalf("Index with rrf_k and recency: %v", err)
	}
	rrfK10 := 1.0/float64(10+1) + 1.0/float64(10+1)
	wantIdxNew := round6(rrfK10 * (0.5 + 0.5*RecencyDecay(0, 30)))
	if idx.Count != 2 || idx.Items[0].ID != "new-rel" || idx.Items[0].Score == nil || *idx.Items[0].Score != wantIdxNew {
		t.Fatalf("unexpected index result with rrf_k/recency: %+v (want score=%.6f)", idx.Items, wantIdxNew)
	}

	// Env var enables store default; explicit &0.0 disables for a single query.
	t.Setenv("HOLT_RECENCY_HALF_LIFE_DAYS", "30")
	stEnv, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open stEnv: %v", err)
	}
	defer stEnv.Close()
	stEnv.SetDedupThreshold(0)
	if stEnv.RecencyHalfLifeDays() != 30 {
		t.Fatalf("expected RecencyHalfLifeDays()=30 from env, got %v", stEnv.RecencyHalfLifeDays())
	}

	stEnv.SetNowFunc(func() time.Time { return now.Add(-90 * 24 * time.Hour) })
	_, _, err = stEnv.UpsertMemory(ctx, UpsertInput{
		ID: "old-strong", Bucket: "team", Scope: "s", Title: "obsidian guide", Content: "obsidian guide entry",
	})
	if err != nil {
		t.Fatalf("seed old-strong: %v", err)
	}
	stEnv.SetNowFunc(func() time.Time { return now })
	_, _, err = stEnv.UpsertMemory(ctx, UpsertInput{
		ID: "new-weak", Bucket: "team", Scope: "s", Title: "new-weak", Content: "mentions obsidian once in a very long unrelated footnote",
	})
	if err != nil {
		t.Fatalf("seed new-weak: %v", err)
	}

	// Dual-mode rank-1 old memory still outranks single-mode weak new memory.
	resStrong, err := stEnv.Search(ctx, SearchParams{Query: "obsidian", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil {
		t.Fatalf("Search strong vs weak: %v", err)
	}
	if resStrong.Results[0].ID != "old-strong" {
		t.Fatalf("expected strongly relevant old-strong to beat weak new-weak, got %+v", resStrong.Results)
	}

	// Negative recency returns ValidationError.
	neg := -5.0
	_, err = stEnv.Search(ctx, SearchParams{Query: "obsidian", Limit: 5, RecencyHalfLifeDays: &neg})
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for negative recency_half_life_days, got %v", err)
	}

	// Explicit 0.0 override disables store default recency.
	stEnv.SetNowFunc(func() time.Time { return now })
	st.SetRecencyHalfLifeDays(30)
	zero := 0.0
	resOverrideOff, err := st.Search(ctx, SearchParams{
		Query: "obsidian", Bucket: "team", Limit: 5, NoTrack: true, RecencyHalfLifeDays: &zero,
	})
	if err != nil {
		t.Fatalf("Search override recency=0: %v", err)
	}
	if resOverrideOff.Results[0].Score != resOverrideOff.Results[1].Score {
		t.Fatalf("expected explicit recency=0 to disable decay: %+v", resOverrideOff.Results)
	}
}
