package store

import (
	"context"
	"fmt"
	"time"
)

// IndexStats reports active record counts and FTS5-vs-vector index alignment.
type IndexStats struct {
	ActiveCount    int `json:"active_count"`
	FTS5Count      int `json:"fts5_count"`
	VectorCount    int `json:"vector_count"`
	FTSVectorDrift int `json:"fts_vector_drift"`
}

// IndexStats computes read-only active memory, FTS5, and vector counts along
// with FTS5-minus-vector drift under a consistent read lock.
func (s *Store) IndexStats(ctx context.Context) (IndexStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := UTCNowISO()
	if s.now != nil {
		now = s.now().UTC().Format(time.RFC3339)
	}

	var stats IndexStats

	if err := s.readDB.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM memories
		 WHERE (expires_at IS NULL OR expires_at = '' OR expires_at > ?)
		   AND (invalid_at IS NULL OR invalid_at = '' OR invalid_at > ?)
		   AND (archived_at IS NULL OR archived_at = '')`,
		now, now,
	).Scan(&stats.ActiveCount); err != nil {
		return IndexStats{}, fmt.Errorf("count active memories: %w", err)
	}

	if err := s.readDB.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories_fts",
	).Scan(&stats.FTS5Count); err != nil {
		return IndexStats{}, fmt.Errorf("count fts5 rows: %w", err)
	}

	if err := s.readDB.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories WHERE embedding_json IS NOT NULL AND TRIM(embedding_json) != ''",
	).Scan(&stats.VectorCount); err != nil {
		return IndexStats{}, fmt.Errorf("count vector rows: %w", err)
	}

	stats.FTSVectorDrift = stats.FTS5Count - stats.VectorCount
	return stats, nil
}
