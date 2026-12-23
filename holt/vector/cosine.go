package vector

import "math"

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
