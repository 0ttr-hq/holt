package eval

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
)

const (
	// ModeFTS5Only evaluates lexical BM25 search without embeddings.
	ModeFTS5Only = "fts5_only"
	// ModeHybrid evaluates BM25 + vector cosine Reciprocal Rank Fusion search.
	ModeHybrid = "hybrid"

	defaultEvalLimit = 10
)

// EvalOptions configures an Evaluate run.
type EvalOptions struct {
	// Limit is the maximum number of search results fetched per query (defaults to 10).
	Limit int
	// MinMRR overrides the dataset's minimum MRR threshold when > 0.
	MinMRR float64
	// MinRecallAt5 overrides the dataset's minimum Recall@5 threshold when > 0.
	MinRecallAt5 float64
}

// QueryResult records the retrieval outcome for a single golden query.
type QueryResult struct {
	ID             string   `json:"id"`
	Query          string   `json:"query"`
	Category       string   `json:"category"`
	Bucket         string   `json:"bucket,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	ExpectedIDs    []string `json:"expected_ids"`
	RetrievedIDs   []string `json:"retrieved_ids"`
	FirstHitRank   int      `json:"first_hit_rank"`
	ReciprocalRank float64  `json:"reciprocal_rank"`
	RecallAt5      float64  `json:"recall_at_5"`
}

// CategoryMetrics aggregates MRR and Recall@5 for a single query category.
type CategoryMetrics struct {
	Category   string  `json:"category"`
	QueryCount int     `json:"query_count"`
	MRR        float64 `json:"mrr"`
	RecallAt5  float64 `json:"recall_at_5"`
}

// Report contains aggregate and per-query search quality metrics for one mode.
type Report struct {
	DatasetName  string                     `json:"dataset_name"`
	Mode         string                     `json:"mode"`
	CorpusSize   int                        `json:"corpus_size"`
	QueryCount   int                        `json:"query_count"`
	MRR          float64                    `json:"mrr"`
	RecallAt5    float64                    `json:"recall_at_5"`
	MinMRR       float64                    `json:"min_mrr"`
	MinRecallAt5 float64                    `json:"min_recall_at_5"`
	Passed       bool                       `json:"passed"`
	ByCategory   map[string]CategoryMetrics `json:"by_category"`
	QueryResults []QueryResult              `json:"query_results"`
}

// ComputeReciprocalRank returns 1/rank (1-indexed) for the first ID in gotIDs
// that appears in expectedIDs, or 0.0 if none matched.
func ComputeReciprocalRank(gotIDs []string, expectedIDs []string) float64 {
	if len(gotIDs) == 0 || len(expectedIDs) == 0 {
		return 0.0
	}
	expected := make(map[string]struct{}, len(expectedIDs))
	for _, id := range expectedIDs {
		expected[id] = struct{}{}
	}
	for i, id := range gotIDs {
		if _, ok := expected[id]; ok {
			return 1.0 / float64(i+1)
		}
	}
	return 0.0
}

// ComputeRecallAtK returns the fraction of unique expectedIDs found within the
// top k entries of gotIDs. Returns 0.0 if expectedIDs is empty or k <= 0.
func ComputeRecallAtK(gotIDs []string, expectedIDs []string, k int) float64 {
	if len(expectedIDs) == 0 || k <= 0 {
		return 0.0
	}
	expected := make(map[string]struct{}, len(expectedIDs))
	for _, id := range expectedIDs {
		expected[id] = struct{}{}
	}
	limit := k
	if limit > len(gotIDs) {
		limit = len(gotIDs)
	}
	hits := make(map[string]struct{}, len(expected))
	for _, id := range gotIDs[:limit] {
		if _, ok := expected[id]; ok {
			hits[id] = struct{}{}
		}
	}
	return float64(len(hits)) / float64(len(expected))
}

func firstHitRank(gotIDs []string, expectedIDs []string) int {
	expected := make(map[string]struct{}, len(expectedIDs))
	for _, id := range expectedIDs {
		expected[id] = struct{}{}
	}
	for i, id := range gotIDs {
		if _, ok := expected[id]; ok {
			return i + 1
		}
	}
	return 0
}

func normalizeMode(mode string, emb embed.Embedder) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "":
		if emb == nil {
			return ModeFTS5Only, nil
		}
		return ModeHybrid, nil
	case ModeFTS5Only, "fts5":
		if emb != nil {
			return "", errors.New("fts5_only mode requires a nil embedder")
		}
		return ModeFTS5Only, nil
	case ModeHybrid:
		if emb == nil {
			return "", errors.New("hybrid mode requires a non-nil embedder")
		}
		return ModeHybrid, nil
	default:
		return "", fmt.Errorf("unsupported evaluation mode %q (want %q or %q)", mode, ModeFTS5Only, ModeHybrid)
	}
}

// Evaluate seeds an in-memory Holt store with ds.Memories, executes every golden
// query in ds.Queries, computes MRR and Recall@5, and checks thresholds.
func Evaluate(ctx context.Context, ds *Dataset, mode string, emb embed.Embedder, opts EvalOptions) (Report, error) {
	if ds == nil {
		return Report{}, errors.New("dataset must not be nil")
	}
	if err := ds.Validate(); err != nil {
		return Report{}, fmt.Errorf("invalid dataset: %w", err)
	}

	expectedMode, err := normalizeMode(mode, emb)
	if err != nil {
		return Report{}, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultEvalLimit
	}

	st, err := store.Open(":memory:", emb)
	if err != nil {
		return Report{}, fmt.Errorf("open in-memory store: %w", err)
	}
	defer func() { _ = st.Close() }()

	st.SetDedupThreshold(0)
	st.SetRequireProvenance(false)

	for _, mem := range ds.Memories {
		harness := strings.TrimSpace(mem.SourceHarness)
		if harness == "" {
			harness = "eval"
		}
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID:            mem.ID,
			Bucket:        mem.Bucket,
			Scope:         mem.Scope,
			Title:         mem.Title,
			Content:       mem.Content,
			Tags:          mem.Tags,
			SourceHarness: harness,
		})
		if err != nil {
			return Report{}, fmt.Errorf("upsert memory %q: %w", mem.ID, err)
		}
	}

	type catAccum struct {
		count   int
		rrSum   float64
		rec5Sum float64
	}
	catStats := make(map[string]*catAccum)
	results := make([]QueryResult, 0, len(ds.Queries))
	var totalRR, totalRec5 float64

	for _, q := range ds.Queries {
		res, err := st.Search(ctx, store.SearchParams{
			Query:   q.Query,
			Bucket:  q.Bucket,
			Scope:   q.Scope,
			Limit:   limit,
			NoTrack: true,
		})
		if err != nil {
			return Report{}, fmt.Errorf("search query %q: %w", q.ID, err)
		}
		if res.Mode != expectedMode {
			return Report{}, fmt.Errorf("query %q returned search mode %q; expected %q", q.ID, res.Mode, expectedMode)
		}

		gotIDs := make([]string, 0, len(res.Results))
		for _, item := range res.Results {
			gotIDs = append(gotIDs, item.ID)
		}

		rr := ComputeReciprocalRank(gotIDs, q.ExpectedIDs)
		rec5 := ComputeRecallAtK(gotIDs, q.ExpectedIDs, 5)
		rank := firstHitRank(gotIDs, q.ExpectedIDs)

		cat := strings.TrimSpace(q.Category)
		if cat == "" {
			cat = "uncategorized"
		}
		acc := catStats[cat]
		if acc == nil {
			acc = &catAccum{}
			catStats[cat] = acc
		}
		acc.count++
		acc.rrSum += rr
		acc.rec5Sum += rec5

		totalRR += rr
		totalRec5 += rec5

		results = append(results, QueryResult{
			ID:             q.ID,
			Query:          q.Query,
			Category:       cat,
			Bucket:         q.Bucket,
			Scope:          q.Scope,
			ExpectedIDs:    append([]string(nil), q.ExpectedIDs...),
			RetrievedIDs:   gotIDs,
			FirstHitRank:   rank,
			ReciprocalRank: rr,
			RecallAt5:      rec5,
		})
	}

	queryCount := len(ds.Queries)
	mrr := totalRR / float64(queryCount)
	recall5 := totalRec5 / float64(queryCount)

	byCategory := make(map[string]CategoryMetrics, len(catStats))
	for cat, acc := range catStats {
		byCategory[cat] = CategoryMetrics{
			Category:   cat,
			QueryCount: acc.count,
			MRR:        acc.rrSum / float64(acc.count),
			RecallAt5:  acc.rec5Sum / float64(acc.count),
		}
	}

	var minMRR, minRecall5 float64
	if expectedMode == ModeHybrid {
		minMRR = ds.Thresholds.Hybrid.MinMRR
		minRecall5 = ds.Thresholds.Hybrid.MinRecallAt5
	} else {
		minMRR = ds.Thresholds.FTS5Only.MinMRR
		minRecall5 = ds.Thresholds.FTS5Only.MinRecallAt5
	}
	if opts.MinMRR > 0 {
		minMRR = opts.MinMRR
	}
	if opts.MinRecallAt5 > 0 {
		minRecall5 = opts.MinRecallAt5
	}

	passed := mrr >= minMRR && recall5 >= minRecall5

	return Report{
		DatasetName:  ds.Name,
		Mode:         expectedMode,
		CorpusSize:   len(ds.Memories),
		QueryCount:   queryCount,
		MRR:          mrr,
		RecallAt5:    recall5,
		MinMRR:       minMRR,
		MinRecallAt5: minRecall5,
		Passed:       passed,
		ByCategory:   byCategory,
		QueryResults: results,
	}, nil
}

// FormatReport renders a human-readable summary table of benchmark metrics,
// per-category scores, thresholds, pass/fail status, and any misses.
func FormatReport(r Report) string {
	var b strings.Builder

	status := "PASS"
	if !r.Passed {
		status = "FAIL"
	}

	mrrStatus := "PASS"
	if r.MRR < r.MinMRR {
		mrrStatus = "FAIL"
	}
	recStatus := "PASS"
	if r.RecallAt5 < r.MinRecallAt5 {
		recStatus = "FAIL"
	}

	fmt.Fprintf(&b, "=== Holt Search Quality Benchmark [%s] (%s) ===\n", r.Mode, status)
	if r.DatasetName != "" {
		fmt.Fprintf(&b, "Dataset:   %s (%d memories, %d queries)\n", r.DatasetName, r.CorpusSize, r.QueryCount)
	} else {
		fmt.Fprintf(&b, "Corpus:    %d memories, %d queries\n", r.CorpusSize, r.QueryCount)
	}
	fmt.Fprintf(&b, "MRR:       %.4f (min %.4f) [%s]\n", r.MRR, r.MinMRR, mrrStatus)
	fmt.Fprintf(&b, "Recall@5:  %.4f (min %.4f) [%s]\n", r.RecallAt5, r.MinRecallAt5, recStatus)

	if len(r.ByCategory) > 0 {
		cats := make([]string, 0, len(r.ByCategory))
		for c := range r.ByCategory {
			cats = append(cats, c)
		}
		sort.Strings(cats)

		b.WriteString("\nCategory Breakdown:\n")
		fmt.Fprintf(&b, "  %-22s %7s %9s %10s\n", "Category", "Queries", "MRR", "Recall@5")
		fmt.Fprintf(&b, "  %-22s %7s %9s %10s\n", "----------------------", "-------", "---------", "----------")
		for _, c := range cats {
			cm := r.ByCategory[c]
			fmt.Fprintf(&b, "  %-22s %7d %9.4f %10.4f\n", cm.Category, cm.QueryCount, cm.MRR, cm.RecallAt5)
		}
	}

	var misses []QueryResult
	for _, qr := range r.QueryResults {
		if qr.RecallAt5 < 1.0 || qr.FirstHitRank == 0 || qr.FirstHitRank > 5 {
			misses = append(misses, qr)
		}
	}
	if len(misses) > 0 {
		b.WriteString("\nMisses / Partial Hits (Recall@5 < 1.0):\n")
		for _, qr := range misses {
			top := qr.RetrievedIDs
			if len(top) > 5 {
				top = top[:5]
			}
			fmt.Fprintf(
				&b,
				"  - %s [%s] rank=%d rr=%.3f r@5=%.3f expected=%v top5=%v query=%q\n",
				qr.ID, qr.Category, qr.FirstHitRank, qr.ReciprocalRank, qr.RecallAt5,
				qr.ExpectedIDs, top, qr.Query,
			)
		}
	} else {
		b.WriteString("\nMisses / Partial Hits: none\n")
	}

	return b.String()
}
