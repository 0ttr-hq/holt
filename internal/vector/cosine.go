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

// ToFloat32 converts a float64 slice to a newly allocated float32 slice.
// It returns nil for empty input.
func ToFloat32(v []float64) []float32 {
	if len(v) == 0 {
		return nil
	}
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x)
	}
	return out
}

// Norm32 computes the L2 (Euclidean) norm of a float32 slice using a float64
// accumulator to avoid precision drift.
// It returns 0 when v is empty, zero, or contains non-finite values.
func Norm32(v []float32) float32 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		f := float64(x)
		sum += f * f
	}
	if sum <= 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0
	}
	n := math.Sqrt(sum)
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	res := float32(n)
	if res <= 0 || math.IsNaN(float64(res)) || math.IsInf(float64(res), 0) {
		return 0
	}
	return res
}

// CosineSimilarityWithNorms32 computes the cosine similarity between two
// float32 vectors using precomputed L2 norms and a float64 accumulator.
// It returns 0 on empty/mismatched lengths, non-positive or non-finite norms,
// or non-finite results.
func CosineSimilarityWithNorms32(a []float32, normA float32, b []float32, normB float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	normA64 := float64(normA)
	normB64 := float64(normB)
	if normA64 <= 0 || normB64 <= 0 ||
		math.IsNaN(normA64) || math.IsInf(normA64, 0) ||
		math.IsNaN(normB64) || math.IsInf(normB64, 0) {
		return 0
	}
	denom := normA64 * normB64
	if denom <= 0 || math.IsNaN(denom) || math.IsInf(denom, 0) {
		return 0
	}
	var dot float64
	for i, va := range a {
		dot += float64(va) * float64(b[i])
	}
	sim := dot / denom
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return sim
}

// CosineSimilarity32 computes the cosine similarity between two float32 vectors.
// It returns 0 when either slice is empty, lengths differ, norms are zero,
// or any result is not finite.
func CosineSimilarity32(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}

	var dot, normA, normB float64
	for i := range a {
		va := float64(a[i])
		vb := float64(b[i])
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}

	if normA <= 0 || normB <= 0 ||
		math.IsNaN(normA) || math.IsInf(normA, 0) ||
		math.IsNaN(normB) || math.IsInf(normB, 0) {
		return 0
	}

	sim := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	return sim
}
