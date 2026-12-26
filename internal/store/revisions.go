package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

const defaultRevisionLimit = 50

func validateReason(reason string) error {
	switch reason {
	case ReasonDedupMerge, ReasonOverwrite, ReasonNearDupMerge, ReasonTopicMerge,
		ReasonContradiction, ReasonRewrite, ReasonPrune:
		return nil
	}
	return validationErr("unknown revision reason: " + reason)
}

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

func archiveTx(ctx context.Context, tx *sql.Tx, m Memory, reason, supersededBy string) error {
	tagsJSON, err := json.Marshal(m.Tags)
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
		m.ExpiresAt, reason, nullable(supersededBy), UTCNowISO(),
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

// deleteRevisionsTx also removes texts that were merged into or replaced by
// the memory, since its history serves them. It reports whether any went.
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

// lastRevisionTx describes a memory that only survives in revisions. When
// only texts merged into it remain, just its ID and placement are known.
func lastRevisionTx(ctx context.Context, tx *sql.Tx, memoryID string) (Memory, error) {
	m := Memory{ID: memoryID}
	var tagsJSON string
	err := tx.QueryRowContext(ctx, `SELECT bucket, scope, title, content, tags_json, source_harness,
			occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
		FROM memory_revisions WHERE memory_id = ? ORDER BY rev_id DESC LIMIT 1`, memoryID).Scan(
		&m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON, &m.SourceHarness,
		&m.OccurrenceCount, &m.AccessCount, &m.LastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &m.ExpiresAt)
	if err == nil {
		m.Tags = decodeTags(tagsJSON)
		return m, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Memory{}, err
	}
	err = tx.QueryRowContext(ctx,
		"SELECT bucket, scope FROM memory_revisions WHERE superseded_by = ? ORDER BY rev_id DESC LIMIT 1",
		memoryID).Scan(&m.Bucket, &m.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return m, nil
	}
	return m, err
}

// ArchiveMemory moves a memory out of the live store into memory_revisions,
// recording why and, optionally, which memory replaced it. It returns false
// when the memory does not exist.
func (s *Store) ArchiveMemory(ctx context.Context, id, reason, supersededBy string) (bool, error) {
	if err := validateReason(reason); err != nil {
		return false, err
	}
	memID := strings.TrimSpace(id)

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin archive tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	m, err := loadMemoryTx(ctx, tx, memID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := archiveTx(ctx, tx, m, reason, strings.TrimSpace(supersededBy)); err != nil {
		return false, err
	}
	slots, refresh := make(slotSet), make(idSet)
	if err := removeDerivedTx(ctx, tx, memID, slots, refresh); err != nil {
		return false, err
	}
	if err := removeMemoryRowTx(ctx, tx, memID); err != nil {
		return false, err
	}
	guarded(ctx, tx, "archive", memID, func() error { return settleTx(ctx, tx, slots, refresh) })
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit archive tx: %w", err)
	}
	s.deleteVectorCacheLocked(memID)
	return true, nil
}

// ListRevisions returns archived versions of a memory and of texts merged into
// or replaced by it, newest first. A limit below 1 means 50.
func (s *Store) ListRevisions(ctx context.Context, memoryID string, limit int) ([]Revision, error) {
	if limit < 1 {
		limit = defaultRevisionLimit
	}
	id := strings.TrimSpace(memoryID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, `SELECT rev_id, memory_id, bucket, scope, title, content, tags_json,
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
			r            Revision
			tagsJSON     string
			supersededBy sql.NullString
		)
		if err := rows.Scan(&r.RevID, &r.MemoryID, &r.Bucket, &r.Scope, &r.Title, &r.Content, &tagsJSON,
			&r.SourceHarness, &r.OccurrenceCount, &r.AccessCount, &r.LastAccessedAt, &r.CreatedAt, &r.UpdatedAt,
			&r.ExpiresAt, &r.Reason, &supersededBy, &r.ArchivedAt); err != nil {
			return nil, fmt.Errorf("scan revision: %w", err)
		}
		r.Tags = decodeTags(tagsJSON)
		r.SupersededBy = supersededBy.String
		out = append(out, r)
	}
	return out, rows.Err()
}

// MergeMemories rewrites the survivor and absorbs the other memories into it in
// one transaction. Every replaced text is archived with the given reason, and
// causal edges of absorbed memories move to the survivor. Absorbed IDs that no
// longer exist are skipped; those in another bucket or scope are rejected.
func (s *Store) MergeMemories(
	ctx context.Context,
	survivorID, title, content string,
	tags []string,
	occurrenceCount, accessCount int,
	lastAccessedAt *string,
	absorbedIDs []string,
	reason string,
) (Memory, error) {
	return s.consolidate(ctx, survivorID, title, content, tags, occurrenceCount, accessCount,
		lastAccessedAt, absorbedIDs, reason)
}

func absorbTx(ctx context.Context, tx *sql.Tx, survivor Memory, ids []string, reason string, prior map[claimValue]string, slots slotSet, refresh idSet) error {
	for _, id := range ids {
		m, err := loadMemoryTx(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if m.Bucket != survivor.Bucket || m.Scope != survivor.Scope {
			return validationErr("absorbed memories must share the survivor's bucket and scope")
		}
		if err := archiveTx(ctx, tx, m, reason, survivor.ID); err != nil {
			return err
		}
		if err := loadPriorValidityTx(ctx, tx, id, prior); err != nil {
			return err
		}
		if err := removeDerivedTx(ctx, tx, id, slots, refresh); err != nil {
			return err
		}
		if err := removeMemoryRowTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}
