package vector

import "math"

// Norm computes the L2 (Euclidean) norm of v.
// It returns 0 when v is empty, zero, or contains non-finite values.
func Norm(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	if sum <= 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0
	}
	n := math.Sqrt(sum)
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	return n
}

// CosineSimilarityWithNorms computes the cosine similarity between two vectors
// using precomputed L2 norms to avoid repeated square roots on hot paths.
func CosineSimilarityWithNorms(a []float64, normA float64, b []float64, normB float64) float64 {
	if len(a) == 0 || len(a) != len(b) || normA <= 0 || normB <= 0 {
		return 0
	}
	var dot float64
	for i, va := range a {
		dot += va * b[i]
	}
	sim := dot / (normA * normB)
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return sim
}

// CosineSimilarity computes the cosine similarity between two vectors.
// It returns 0 when either slice is empty, lengths differ, norms are zero,
// or any result is not finite.
func CosineSimilarity(a, b []float64) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}

	var dot, normA, normB float64
	for i := range a {
		va := a[i]
		vb := b[i]
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}

	if normA <= 0 || normB <= 0 {
		return 0
	}

	sim := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return sim
}
