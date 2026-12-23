package vector

import (
	"math"
	"testing"
)

func TestCosineSimilarity(t *testing.T) {
	tests := []struct {
		name string
		a    []float64
		b    []float64
		want float64
	}{
		{
			name: "identical unit vectors",
			a:    []float64{1, 0},
			b:    []float64{1, 0},
			want: 1.0,
		},
		{
			name: "orthogonal vectors",
			a:    []float64{1, 0},
			b:    []float64{0, 1},
			want: 0.0,
		},
		{
			name: "opposite vectors",
			a:    []float64{1, 0},
			b:    []float64{-1, 0},
			want: -1.0,
		},
		{
			name: "scaled identical vectors",
			a:    []float64{1, 2, 3},
			b:    []float64{2, 4, 6},
			want: 1.0,
		},
		{
			name: "zero vector",
			a:    []float64{0, 0},
			b:    []float64{1, 1},
			want: 0.0,
		},
		{
			name: "mismatched lengths",
			a:    []float64{1},
			b:    []float64{1, 2},
			want: 0.0,
		},
		{
			name: "empty slices",
			a:    nil,
			b:    []float64{},
			want: 0.0,
		},
		{
			name: "nan input",
			a:    []float64{math.NaN(), 1},
			b:    []float64{1, 1},
			want: 0.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CosineSimilarity(tc.a, tc.b)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("CosineSimilarity(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			gotPre := CosineSimilarityWithNorms(tc.a, Norm(tc.a), tc.b, Norm(tc.b))
			if math.Abs(gotPre-tc.want) > 1e-9 {
				t.Fatalf("CosineSimilarityWithNorms(%v, %v) = %v, want %v", tc.a, tc.b, gotPre, tc.want)
			}
		})
	}
}

func TestNorm(t *testing.T) {
	if got := Norm([]float64{3, 4}); math.Abs(got-5.0) > 1e-9 {
		t.Fatalf("Norm([3,4]) = %v, want 5", got)
	}
	if got := Norm(nil); got != 0 {
		t.Fatalf("Norm(nil) = %v, want 0", got)
	}
	if got := Norm([]float64{0, 0}); got != 0 {
		t.Fatalf("Norm([0,0]) = %v, want 0", got)
	}
	if got := Norm([]float64{math.NaN(), 1}); got != 0 {
		t.Fatalf("Norm([NaN,1]) = %v, want 0", got)
	}
}
