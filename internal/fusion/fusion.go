// Package fusion holds pure rank-fusion and budget-packing helpers.
package fusion

import "sort"

// Ranked is one fused result with its reciprocal-rank score.
type Ranked struct {
	ID    string
	Score float64
}

// RRF fuses ranked ID lists by summing 1/(k+rank) with ranks starting at 1.
// Results are ordered by score descending, then ID ascending. Empty arms are
// ignored and an ID repeated within one arm counts only at its first rank.
func RRF(arms [][]string, k float64) []Ranked {
	scores := make(map[string]float64)
	for _, arm := range arms {
		if len(arm) == 0 {
			continue
		}
		seen := make(map[string]struct{}, len(arm))
		rank := 0
		for _, id := range arm {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			rank++
			scores[id] += 1 / (k + float64(rank))
		}
	}
	out := make([]Ranked, 0, len(scores))
	for id, score := range scores {
		out = append(out, Ranked{ID: id, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Pack walks items in order and keeps each one that still fits the token
// budget, skipping those that do not. The first item is always kept. A limit
// of zero or less means no item cap, and maxTokens of zero or less means no
// token budget.
func Pack[T any](items []T, tokens func(T) int, limit, maxTokens int) []T {
	out := make([]T, 0, len(items))
	used := 0
	for _, item := range items {
		if limit > 0 && len(out) >= limit {
			break
		}
		cost := tokens(item)
		if len(out) == 0 {
			out = append(out, item)
			used += cost
			continue
		}
		if maxTokens > 0 && used+cost > maxTokens {
			continue
		}
		out = append(out, item)
		used += cost
	}
	return out
}
