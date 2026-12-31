package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// Reasons recorded on archived revisions.
const (
	ReasonDedupMerge    = "dedup_merge"
	ReasonOverwrite     = "overwrite"
	ReasonNearDupMerge  = "near_dup_merge"
	ReasonTopicMerge    = "topic_merge"
	ReasonContradiction = "contradiction"
	ReasonRewrite       = "rewrite"
	ReasonPrune         = "prune"
)

const (
	defaultRevisionLimit = 50
	maxRevisionLimit     = 500
)

// Revision is an archived copy of a memory's text and counters.
type Revision struct {
	RevID           int64    `json:"rev_id"`
	MemoryID        string   `json:"memory_id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
	Reason          string   `json:"reason"`
	SupersededBy    string   `json:"superseded_by,omitempty"`
	ArchivedAt      string   `json:"archived_at"`
}

func archiveTx(ctx context.Context, tx *sql.Tx, m Memory, reason, supersededBy, archivedAt string) error {
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	tagsJSON, err := json.Marshal(tags)
	if err != nil {
		return fmt.Errorf("marshal revision tags: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO memory_revisions (
			memory_id, bucket, scope, title, content, tags_json, source_harness,
			occurrence_count, access_count, last_accessed_at, created_at, updated_at,
			expires_at, reason, superseded_by, archived_at
		) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE ? <> 'dedup_merge' OR NOT EXISTS (
			SELECT 1 FROM memory_revisions WHERE memory_id = ? AND title = ? AND content = ?)`,
		m.ID, m.Bucket, m.Scope, m.Title, m.Content, string(tagsJSON), m.SourceHarness,
		m.OccurrenceCount, m.AccessCount, m.LastAccessedAt, m.CreatedAt, m.UpdatedAt,
		m.ExpiresAt, reason, nullableString(supersededBy), archivedAt,
		reason, m.ID, m.Title, m.Content,
	); err != nil {
		return fmt.Errorf("archive revision: %w", err)
	}
	return nil
}

// historyCTE collects a memory and every memory merged into or replaced by it,
// directly or through others, except one that is live again under its own ID.
const historyCTE = `WITH RECURSIVE history(id) AS (
		SELECT ?
		UNION
		SELECT r.memory_id FROM memory_revisions r JOIN history h ON r.superseded_by = h.id
		WHERE r.memory_id NOT IN (SELECT id FROM memories)
	)`

// historyQuery selects the revisions a memory's history shows: its own, and
// every text merged into or replaced by it.
const historyQuery = historyCTE + `
	SELECT rev_id FROM memory_revisions WHERE memory_id IN history OR superseded_by IN history`

// ownedHistoryQuery is historyQuery without the texts that a memory live again
// under the same ID also shows as its own.
const ownedHistoryQuery = historyCTE + `
	SELECT rev_id FROM memory_revisions
	WHERE memory_id IN history
		OR (superseded_by IN history AND memory_id NOT IN (SELECT id FROM memories))`

func deleteRevisionsTx(ctx context.Context, tx *sql.Tx, memoryID string) (bool, error) {
	res, err := tx.ExecContext(ctx,
		"DELETE FROM memory_revisions WHERE rev_id IN ("+ownedHistoryQuery+")", memoryID)
	if err != nil {
		return false, fmt.Errorf("delete revisions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count deleted revisions: %w", err)
	}
	return n > 0, nil
}

// ListRevisions returns archived revisions of a memory and of texts merged into
// or replaced by it, newest first. Limit defaults to 50 and is capped at 500.
func (s *Store) ListRevisions(ctx context.Context, memoryID string, limit int) ([]Revision, error) {
	if limit < 1 {
		limit = defaultRevisionLimit
	} else if limit > maxRevisionLimit {
		limit = maxRevisionLimit
	}
	id := strings.TrimSpace(memoryID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.readDB.QueryContext(ctx, `SELECT rev_id, memory_id, bucket, scope, title, content, tags_json,
			source_harness, occurrence_count, access_count, last_accessed_at, created_at, updated_at,
			expires_at, reason, superseded_by, archived_at
		FROM memory_revisions WHERE rev_id IN (`+historyQuery+`)
		ORDER BY rev_id DESC LIMIT ?`, id, limit)
	if err != nil {
		return nil, fmt.Errorf("query revisions: %w", err)
	}
	defer rows.Close()

	out := make([]Revision, 0)
	for rows.Next() {
		var (
			r              Revision
			tagsJSON       string
			lastAccessedAt sql.NullString
			expiresAt      sql.NullString
			supersededBy   sql.NullString
		)
		if err := rows.Scan(
			&r.RevID, &r.MemoryID, &r.Bucket, &r.Scope, &r.Title, &r.Content, &tagsJSON,
			&r.SourceHarness, &r.OccurrenceCount, &r.AccessCount, &lastAccessedAt,
			&r.CreatedAt, &r.UpdatedAt, &expiresAt, &r.Reason, &supersededBy, &r.ArchivedAt,
		); err != nil {
			return nil, fmt.Errorf("scan revision: %w", err)
		}
		r.Tags = decodeTags(tagsJSON)
		if lastAccessedAt.Valid && lastAccessedAt.String != "" {
			val := lastAccessedAt.String
			r.LastAccessedAt = &val
		}
		if expiresAt.Valid && expiresAt.String != "" {
			val := expiresAt.String
			r.ExpiresAt = &val
		}
		r.SupersededBy = supersededBy.String
		out = append(out, r)
	}
	return out, rows.Err()
}

func sameStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
