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

func TestToFloat32(t *testing.T) {
	if got := ToFloat32(nil); got != nil {
		t.Fatalf("ToFloat32(nil) = %v, want nil", got)
	}
	if got := ToFloat32([]float64{}); got != nil {
		t.Fatalf("ToFloat32([]) = %v, want nil", got)
	}

	in := []float64{1.5, -2.25, 0, 3.125}
	got := ToFloat32(in)
	if len(got) != len(in) {
		t.Fatalf("len(ToFloat32) = %d, want %d", len(got), len(in))
	}
	for i, want := range in {
		if got[i] != float32(want) {
			t.Fatalf("ToFloat32[%d] = %v, want %v", i, got[i], float32(want))
		}
	}
}

func TestNorm32(t *testing.T) {
	if got := Norm32([]float32{3, 4}); math.Abs(float64(got)-5.0) > 1e-6 {
		t.Fatalf("Norm32([3,4]) = %v, want 5", got)
	}
	if got := Norm32(nil); got != 0 {
		t.Fatalf("Norm32(nil) = %v, want 0", got)
	}
	if got := Norm32([]float32{}); got != 0 {
		t.Fatalf("Norm32([]) = %v, want 0", got)
	}
	if got := Norm32([]float32{0, 0}); got != 0 {
		t.Fatalf("Norm32([0,0]) = %v, want 0", got)
	}
	if got := Norm32([]float32{float32(math.NaN()), 1}); got != 0 {
		t.Fatalf("Norm32([NaN,1]) = %v, want 0", got)
	}
	if got := Norm32([]float32{float32(math.Inf(1)), 1}); got != 0 {
		t.Fatalf("Norm32([+Inf,1]) = %v, want 0", got)
	}
	if got := Norm32([]float32{float32(math.Inf(-1)), 1}); got != 0 {
		t.Fatalf("Norm32([-Inf,1]) = %v, want 0", got)
	}
	if got := Norm32([]float32{math.MaxFloat32, math.MaxFloat32}); got != 0 {
		t.Fatalf("Norm32([MaxFloat32,MaxFloat32]) = %v, want 0 on float32 overflow", got)
	}
}

func TestCosineSimilarity32(t *testing.T) {
	tests := []struct {
		name string
		a    []float32
		b    []float32
		want float64
	}{
		{
			name: "identical unit vectors",
			a:    []float32{1, 0},
			b:    []float32{1, 0},
			want: 1.0,
		},
		{
			name: "orthogonal vectors",
			a:    []float32{1, 0},
			b:    []float32{0, 1},
			want: 0.0,
		},
		{
			name: "opposite vectors",
			a:    []float32{1, 0},
			b:    []float32{-1, 0},
			want: -1.0,
		},
		{
			name: "scaled identical vectors",
			a:    []float32{1, 2, 3},
			b:    []float32{2, 4, 6},
			want: 1.0,
		},
		{
			name: "zero vector",
			a:    []float32{0, 0},
			b:    []float32{1, 1},
			want: 0.0,
		},
		{
			name: "mismatched lengths",
			a:    []float32{1},
			b:    []float32{1, 2},
			want: 0.0,
		},
		{
			name: "empty slices",
			a:    nil,
			b:    []float32{},
			want: 0.0,
		},
		{
			name: "nan input",
			a:    []float32{float32(math.NaN()), 1},
			b:    []float32{1, 1},
			want: 0.0,
		},
		{
			name: "pos inf input",
			a:    []float32{float32(math.Inf(1)), 1},
			b:    []float32{1, 1},
			want: 0.0,
		},
		{
			name: "neg inf input",
			a:    []float32{float32(math.Inf(-1)), 1},
			b:    []float32{1, 1},
			want: 0.0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CosineSimilarity32(tc.a, tc.b)
			if math.Abs(got-tc.want) > 1e-6 {
				t.Fatalf("CosineSimilarity32(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			gotPre := CosineSimilarityWithNorms32(tc.a, Norm32(tc.a), tc.b, Norm32(tc.b))
			if math.Abs(gotPre-tc.want) > 1e-6 {
				t.Fatalf("CosineSimilarityWithNorms32(%v, %v) = %v, want %v", tc.a, tc.b, gotPre, tc.want)
			}
		})
	}

	// Explicit invalid norm arguments to CosineSimilarityWithNorms32.
	v := []float32{1, 0}
	if got := CosineSimilarityWithNorms32(v, 0, v, 1); got != 0 {
		t.Fatalf("zero normA = %v, want 0", got)
	}
	if got := CosineSimilarityWithNorms32(v, -1, v, 1); got != 0 {
		t.Fatalf("negative normA = %v, want 0", got)
	}
	if got := CosineSimilarityWithNorms32(v, float32(math.NaN()), v, 1); got != 0 {
		t.Fatalf("NaN normA = %v, want 0", got)
	}
	if got := CosineSimilarityWithNorms32(v, float32(math.Inf(1)), v, 1); got != 0 {
		t.Fatalf("Inf normA = %v, want 0", got)
	}
	if got := CosineSimilarityWithNorms32([]float32{float32(math.Inf(1)), 1}, 1, v, 1); got != 0 {
		t.Fatalf("Inf element with valid norm = %v, want 0", got)
	}
}
