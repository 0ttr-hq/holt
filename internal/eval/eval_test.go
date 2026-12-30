package eval

import (
	"context"
	"math"
	"strings"
	"testing"
)

func almostEqual(a, b, eps float64) bool {
	return math.Abs(a-b) <= eps
}

func TestComputeReciprocalRank(t *testing.T) {
	tests := []struct {
		name     string
		got      []string
		expected []string
		want     float64
	}{
		{
			name:     "rank 1 hit",
			got:      []string{"m1", "m2", "m3"},
			expected: []string{"m1"},
			want:     1.0,
		},
		{
			name:     "rank 3 hit",
			got:      []string{"m1", "m2", "m3"},
			expected: []string{"m3"},
			want:     1.0 / 3.0,
		},
		{
			name:     "multi expected takes earliest rank",
			got:      []string{"m9", "m2", "m5", "m1"},
			expected: []string{"m1", "m2"},
			want:     0.5,
		},
		{
			name:     "no hit",
			got:      []string{"m1", "m2"},
			expected: []string{"m9"},
			want:     0.0,
		},
		{
			name:     "empty retrieved",
			got:      nil,
			expected: []string{"m1"},
			want:     0.0,
		},
		{
			name:     "empty expected",
			got:      []string{"m1"},
			expected: nil,
			want:     0.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeReciprocalRank(tc.got, tc.expected)
			if !almostEqual(got, tc.want, 1e-9) {
				t.Fatalf("ComputeReciprocalRank(%v, %v) = %v, want %v", tc.got, tc.expected, got, tc.want)
			}
		})
	}
}

func TestComputeRecallAtK(t *testing.T) {
	tests := []struct {
		name     string
		got      []string
		expected []string
		k        int
		want     float64
	}{
		{
			name:     "full recall single hit",
			got:      []string{"m2", "m1", "m3"},
			expected: []string{"m1"},
			k:        5,
			want:     1.0,
		},
		{
			name:     "partial recall multi hit",
			got:      []string{"m1", "m3", "m4", "m5", "m6", "m2"},
			expected: []string{"m1", "m2"},
			k:        5,
			want:     0.5,
		},
		{
			name:     "full recall multi hit inside k",
			got:      []string{"m1", "m3", "m2", "m4", "m5"},
			expected: []string{"m1", "m2"},
			k:        5,
			want:     1.0,
		},
		{
			name:     "duplicate got IDs do not inflate recall",
			got:      []string{"m1", "m1", "m1"},
			expected: []string{"m1", "m2"},
			k:        5,
			want:     0.5,
		},
		{
			name:     "zero k returns 0",
			got:      []string{"m1"},
			expected: []string{"m1"},
			k:        0,
			want:     0.0,
		},
		{
			name:     "negative k returns 0",
			got:      []string{"m1"},
			expected: []string{"m1"},
			k:        -1,
			want:     0.0,
		},
		{
			name:     "empty expected returns 0",
			got:      []string{"m1"},
			expected: nil,
			k:        5,
			want:     0.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeRecallAtK(tc.got, tc.expected, tc.k)
			if !almostEqual(got, tc.want, 1e-9) {
				t.Fatalf("ComputeRecallAtK(%v, %v, %d) = %v, want %v", tc.got, tc.expected, tc.k, got, tc.want)
			}
		})
	}
}

func cloneDataset(t *testing.T) *Dataset {
	t.Helper()
	ds, err := DefaultDataset()
	if err != nil {
		t.Fatalf("DefaultDataset() failed: %v", err)
	}
	return ds
}

func TestDatasetValidate(t *testing.T) {
	t.Run("default dataset is valid", func(t *testing.T) {
		ds := cloneDataset(t)
		if err := ds.Validate(); err != nil {
			t.Fatalf("expected valid default dataset, got: %v", err)
		}
		if len(ds.Queries) < MinQueryCount {
			t.Fatalf("expected >= %d queries, got %d", MinQueryCount, len(ds.Queries))
		}
	})

	t.Run("missing expected ID fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Queries[0].ExpectedIDs = []string{"non-existent-id"}
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "unknown expected_id") {
			t.Fatalf("expected unknown expected_id error, got: %v", err)
		}
	})

	t.Run("too few queries fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Queries = ds.Queries[:MinQueryCount-1]
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "minimum required") {
			t.Fatalf("expected minimum required error, got: %v", err)
		}
	})

	t.Run("duplicate memory ID fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Memories[1].ID = ds.Memories[0].ID
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "duplicate memory id") {
			t.Fatalf("expected duplicate memory id error, got: %v", err)
		}
	})

	t.Run("duplicate query ID fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Queries[1].ID = ds.Queries[0].ID
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "duplicate query id") {
			t.Fatalf("expected duplicate query id error, got: %v", err)
		}
	})

	t.Run("empty query text fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Queries[0].Query = "   "
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "empty query text") {
			t.Fatalf("expected empty query text error, got: %v", err)
		}
	})

	t.Run("empty expected_ids fails", func(t *testing.T) {
		ds := cloneDataset(t)
		ds.Queries[0].ExpectedIDs = nil
		err := ds.Validate()
		if err == nil || !strings.Contains(err.Error(), "expected_id") {
			t.Fatalf("expected missing expected_id error, got: %v", err)
		}
	})

	t.Run("invalid thresholds fail", func(t *testing.T) {
		cases := []func(*Dataset){
			func(d *Dataset) { d.Thresholds.FTS5Only.MinMRR = 0 },
			func(d *Dataset) { d.Thresholds.FTS5Only.MinRecallAt5 = 1.1 },
			func(d *Dataset) { d.Thresholds.Hybrid.MinMRR = -0.2 },
			func(d *Dataset) { d.Thresholds.Hybrid.MinRecallAt5 = math.NaN() },
		}
		for i, mutate := range cases {
			ds := cloneDataset(t)
			mutate(ds)
			if err := ds.Validate(); err == nil {
				t.Fatalf("case %d: expected threshold validation error, got nil", i)
			}
		}
	})
}

func TestGoldenSearchQuality(t *testing.T) {
	ctx := context.Background()
	ds, err := DefaultDataset()
	if err != nil {
		t.Fatalf("DefaultDataset() failed: %v", err)
	}

	ftsReport, err := Evaluate(ctx, ds, ModeFTS5Only, nil, EvalOptions{})
	if err != nil {
		t.Fatalf("Evaluate(fts5_only) failed: %v", err)
	}
	t.Logf("\n%s", FormatReport(ftsReport))

	if !ftsReport.Passed {
		t.Errorf(
			"fts5_only failed thresholds: MRR=%.4f (min %.4f), Recall@5=%.4f (min %.4f)",
			ftsReport.MRR, ftsReport.MinMRR, ftsReport.RecallAt5, ftsReport.MinRecallAt5,
		)
	}

	emb := NewBenchmarkEmbedder()
	hybridReport, err := Evaluate(ctx, ds, ModeHybrid, emb, EvalOptions{})
	if err != nil {
		t.Fatalf("Evaluate(hybrid) failed: %v", err)
	}
	t.Logf("\n%s", FormatReport(hybridReport))

	if !hybridReport.Passed {
		t.Errorf(
			"hybrid failed thresholds: MRR=%.4f (min %.4f), Recall@5=%.4f (min %.4f)",
			hybridReport.MRR, hybridReport.MinMRR, hybridReport.RecallAt5, hybridReport.MinRecallAt5,
		)
	}

	ftsPara, okFTS := ftsReport.ByCategory["paraphrase_semantic"]
	hybPara, okHyb := hybridReport.ByCategory["paraphrase_semantic"]
	if !okFTS || !okHyb {
		t.Fatalf("expected paraphrase_semantic category in both reports")
	}
	if hybPara.MRR <= ftsPara.MRR {
		t.Errorf(
			"expected hybrid paraphrase_semantic MRR (%.4f) > fts5_only MRR (%.4f)",
			hybPara.MRR, ftsPara.MRR,
		)
	}
	if hybPara.RecallAt5 <= ftsPara.RecallAt5 {
		t.Errorf(
			"expected hybrid paraphrase_semantic Recall@5 (%.4f) > fts5_only Recall@5 (%.4f)",
			hybPara.RecallAt5, ftsPara.RecallAt5,
		)
	}
}
