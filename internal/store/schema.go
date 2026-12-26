package store

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
)

const (
	derivedVersion    = 3
	backfillBatchSize = 20
)

var derivedDDL = []string{
	`CREATE TABLE IF NOT EXISTS memory_revisions (
		rev_id INTEGER PRIMARY KEY AUTOINCREMENT,
		memory_id TEXT NOT NULL,
		bucket TEXT NOT NULL,
		scope TEXT NOT NULL,
		title TEXT NOT NULL,
		content TEXT NOT NULL,
		tags_json TEXT NOT NULL,
		source_harness TEXT NOT NULL,
		occurrence_count INTEGER NOT NULL DEFAULT 1,
		access_count INTEGER NOT NULL DEFAULT 0,
		last_accessed_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		expires_at TEXT,
		reason TEXT NOT NULL,
		superseded_by TEXT,
		archived_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_memory_revisions_memory_id ON memory_revisions(memory_id)`,
	`CREATE INDEX IF NOT EXISTS idx_memory_revisions_superseded_by ON memory_revisions(superseded_by)`,
	`CREATE TABLE IF NOT EXISTS claims (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		memory_id TEXT NOT NULL,
		bucket TEXT NOT NULL,
		scope TEXT NOT NULL,
		slot_key TEXT NOT NULL,
		value TEXT NOT NULL,
		prev_value TEXT NOT NULL DEFAULT '',
		valid_from TEXT,
		valid_to TEXT,
		authority INTEGER NOT NULL DEFAULT 3,
		transition INTEGER NOT NULL DEFAULT 0,
		source TEXT NOT NULL DEFAULT 'rule',
		recorded_at TEXT NOT NULL,
		superseded_by INTEGER,
		conflict_group TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_claims_memory_id ON claims(memory_id)`,
	`CREATE INDEX IF NOT EXISTS idx_claims_slot ON claims(bucket, scope, slot_key)`,
	`CREATE INDEX IF NOT EXISTS idx_claims_current ON claims(bucket, scope, slot_key) WHERE superseded_by IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_claims_conflict_group ON claims(conflict_group)`,
	`CREATE TABLE IF NOT EXISTS entities (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		bucket TEXT NOT NULL,
		name TEXT NOT NULL,
		kind TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		UNIQUE(bucket, name)
	)`,
	`CREATE TABLE IF NOT EXISTS memory_entities (
		memory_id TEXT NOT NULL,
		entity_id INTEGER NOT NULL,
		PRIMARY KEY (memory_id, entity_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_memory_entities_entity_id ON memory_entities(entity_id)`,
	`CREATE TABLE IF NOT EXISTS causal_edges (
		src_memory_id TEXT NOT NULL,
		dst_memory_id TEXT NOT NULL,
		relation TEXT NOT NULL,
		key TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (src_memory_id, dst_memory_id, relation)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_causal_edges_dst ON causal_edges(dst_memory_id)`,
	`CREATE TABLE IF NOT EXISTS statement_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		bucket TEXT NOT NULL,
		scope TEXT NOT NULL,
		old_memory_id TEXT NOT NULL,
		new_memory_id TEXT NOT NULL,
		old_quote TEXT NOT NULL,
		new_quote TEXT NOT NULL,
		state TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		old_hash TEXT NOT NULL,
		new_hash TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT 'llm',
		decided_at TEXT NOT NULL,
		UNIQUE(old_memory_id, new_memory_id, old_quote)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_statement_links_new ON statement_links(new_memory_id)`,
}

var memoryColumnIndexes = []string{
	"CREATE INDEX IF NOT EXISTS idx_memories_expires_at ON memories(expires_at)",
	"CREATE INDEX IF NOT EXISTS idx_memories_superseded_by ON memories(superseded_by)",
	"DROP INDEX IF EXISTS idx_memories_derived_version",
	"CREATE INDEX IF NOT EXISTS idx_memories_pending ON memories(derived_version, id)",
	"CREATE INDEX IF NOT EXISTS idx_memories_superseded_scope ON memories(bucket, scope) WHERE superseded_by IS NOT NULL",
}

// prepareBackfillLocked queues memories whose derived rows are missing or were
// built from an older text, which happens when an older binary rewrote them,
// and drops derived rows of memories it deleted. It reports whether any
// memory is queued.
func (s *Store) prepareBackfillLocked(ctx context.Context) (bool, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE memories SET derived_version = 0
		WHERE derived_version <> 0 AND (derived_version < ? OR derived_from IS NOT updated_at)`,
		derivedVersion); err != nil {
		return false, fmt.Errorf("queue stale derived rows: %w", err)
	}
	if err := s.sweepOrphansLocked(ctx); err != nil {
		return false, err
	}
	var pending bool
	if err := s.db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM memories WHERE derived_version = 0)").Scan(&pending); err != nil {
		return false, fmt.Errorf("check pending derivations: %w", err)
	}
	return pending, nil
}

// beforeBackfillBatch lets tests pause the backfill between batches.
var beforeBackfillBatch = func() {}

func (s *Store) startBackfill(pending bool) {
	ctx, cancel := context.WithCancel(context.Background())
	s.backfillStop, s.backfillDone = cancel, make(chan struct{})
	if !pending {
		close(s.backfillDone)
		return
	}
	go func() {
		defer close(s.backfillDone)
		if err := s.backfill(ctx); err != nil {
			slog.Warn("derived data backfill stopped", "err", err)
		}
	}()
}

func (s *Store) stopBackfill() {
	if s.backfillStop != nil {
		s.backfillStop()
		<-s.backfillDone
	}
}

// WaitBackfill blocks until memories written by older versions have their
// derived data, or ctx ends. Until then they are found by text and vector
// search but carry no claims, entities, causal links, or salience.
func (s *Store) WaitBackfill(ctx context.Context) error {
	select {
	case <-s.backfillDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// backfill derives queued memories in small batches, each under the store
// lock, so reads and writes proceed in between. Close stops it between batches.
func (s *Store) backfill(stop context.Context) error {
	ctx := context.Background()
	after, cutoff, started := "", "", false
	for {
		beforeBackfillBatch()
		s.mu.Lock()
		if stop.Err() != nil {
			s.mu.Unlock()
			return nil
		}
		var (
			last string
			err  error
		)
		if !started {
			cutoff, err = inboundCutoffLocked(ctx, s.db)
			started = true
		}
		if err == nil {
			last, err = s.backfillBatchLocked(ctx, after, cutoff)
		}
		s.mu.Unlock()
		if err != nil || last == "" {
			return err
		}
		after = last
	}
}

// inboundCutoffLocked returns when the oldest derivation still in place was
// made. A queued memory written before then is visible to every derived
// memory's outbound lookup, so it needs no inbound scan of its own.
func inboundCutoffLocked(ctx context.Context, db *sql.DB) (string, error) {
	var cutoff sql.NullString
	if err := db.QueryRowContext(ctx,
		"SELECT MIN(derived_at) FROM memories WHERE derived_version <> 0").Scan(&cutoff); err != nil {
		return "", fmt.Errorf("query derivation cutoff: %w", err)
	}
	return cutoff.String, nil
}

// sweepOrphansLocked drops derived rows left behind when another binary
// deleted a memory without knowing about the derived tables.
func (s *Store) sweepOrphansLocked(ctx context.Context) error {
	for _, stmt := range []string{
		"DELETE FROM claims WHERE memory_id NOT IN (SELECT id FROM memories)",
		`DELETE FROM statement_links WHERE old_memory_id NOT IN (SELECT id FROM memories)
			OR new_memory_id NOT IN (SELECT id FROM memories)`,
		"DELETE FROM memory_entities WHERE memory_id NOT IN (SELECT id FROM memories)",
		"DELETE FROM entities WHERE id NOT IN (SELECT entity_id FROM memory_entities)",
		`DELETE FROM causal_edges WHERE src_memory_id NOT IN (SELECT id FROM memories)
			OR dst_memory_id NOT IN (SELECT id FROM memories)`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sweep orphaned derived rows: %w", err)
		}
	}

	slots := make(slotSet)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT bucket, scope, slot_key FROM claims
		WHERE superseded_by IS NOT NULL AND superseded_by NOT IN (SELECT id FROM claims)`)
	if err != nil {
		return fmt.Errorf("query dangling claims: %w", err)
	}
	if err := slots.scan(rows); err != nil {
		return err
	}
	refresh := make(idSet)
	ids, err := queryIDs(ctx, s.db, `SELECT id FROM memories
		WHERE superseded_by IS NOT NULL AND superseded_by NOT IN (SELECT id FROM memories)`)
	if err != nil {
		return fmt.Errorf("query dangling superseded memories: %w", err)
	}
	refresh.add(ids...)
	if len(slots) == 0 && len(refresh) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sweep tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := settleTx(ctx, tx, slots, refresh); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sweep tx: %w", err)
	}
	return nil
}

func (s *Store) backfillBatchLocked(ctx context.Context, after, cutoff string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin backfill tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	batch, err := loadBackfillBatchTx(ctx, tx, after, cutoff)
	if err != nil || len(batch) == 0 {
		return "", err
	}

	slots := make(slotSet)
	refresh := make(idSet)
	var derived []deriveInput
	for _, in := range batch {
		memSlots := make(slotSet)
		memRefresh := make(idSet)
		if guarded(ctx, tx, "backfill", in.id, func() error {
			moved, err := movedTx(ctx, tx, in)
			if err != nil {
				return err
			}
			in.moved = moved
			return deriveTx(ctx, tx, in, memSlots, memRefresh)
		}) {
			slots.merge(memSlots)
			refresh.merge(memRefresh)
			derived = append(derived, in)
		}
	}
	guarded(ctx, tx, "backfill reconcile", "", func() error {
		if err := settleTx(ctx, tx, slots, refresh); err != nil {
			return err
		}
		for _, in := range derived {
			if err := markDerivedTx(ctx, tx, in); err != nil {
				return err
			}
		}
		return nil
	})

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit backfill tx: %w", err)
	}
	return batch[len(batch)-1].id, nil
}

func loadBackfillBatchTx(ctx context.Context, tx *sql.Tx, after, cutoff string) ([]deriveInput, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, bucket, scope, title, content, tags_json,
			occurred_at, created_at, updated_at, authority, derived_hash
		FROM memories WHERE derived_version = 0 AND id > ? ORDER BY id ASC LIMIT ?`,
		after, backfillBatchSize)
	if err != nil {
		return nil, fmt.Errorf("query backfill batch: %w", err)
	}
	defer rows.Close()

	var batch []deriveInput
	for rows.Next() {
		var (
			in                   deriveInput
			tagsJSON             string
			occurred, hash       sql.NullString
			createdAt, updatedAt string
		)
		if err := rows.Scan(&in.id, &in.bucket, &in.scope, &in.title, &in.content, &tagsJSON,
			&occurred, &createdAt, &updatedAt, &in.authority, &hash); err != nil {
			return nil, fmt.Errorf("scan backfill row: %w", err)
		}
		in.tags = decodeTags(tagsJSON)
		in.keepPrior = true
		in.textChanged = hash.Valid && hash.String != textHash(in.title, in.content)
		in.validFrom = validTime(occurred.String, createdAt)
		if in.textChanged {
			in.validFrom = validTime(updatedAt, createdAt)
		}
		in.outboundOnly = cutoff == "" || updatedAt < cutoff
		batch = append(batch, in)
	}
	return batch, rows.Err()
}

// movedTx reports whether another binary moved a memory to a different bucket
// or scope since its derived rows were built.
func movedTx(ctx context.Context, tx *sql.Tx, in deriveInput) (bool, error) {
	var moved bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM claims WHERE memory_id = ? AND (bucket <> ? OR scope <> ?)) OR
		EXISTS (SELECT 1 FROM causal_edges e JOIN memories o
			ON o.id = CASE WHEN e.src_memory_id = ? THEN e.dst_memory_id ELSE e.src_memory_id END
			WHERE (e.src_memory_id = ? OR e.dst_memory_id = ?) AND (o.bucket <> ? OR o.scope <> ?))`,
		in.id, in.bucket, in.scope, in.id, in.id, in.id, in.bucket, in.scope).Scan(&moved)
	if err != nil {
		return false, fmt.Errorf("check moved memory: %w", err)
	}
	return moved, nil
}

func textHash(title, content string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(title))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(content))
	return strconv.FormatUint(h.Sum64(), 16)
}

func markDerivedTx(ctx context.Context, tx *sql.Tx, in deriveInput) error {
	if _, err := tx.ExecContext(ctx, `UPDATE memories SET derived_version = ?, derived_from = updated_at,
		derived_hash = ?, derived_at = ?, adjudicated_at = CASE WHEN ? THEN NULL ELSE adjudicated_at END WHERE id = ?`,
		derivedVersion, textHash(in.title, in.content), UTCNowISO(), in.textChanged, in.id); err != nil {
		return fmt.Errorf("mark derived version: %w", err)
	}
	return nil
}

func markUnderivedTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE memories SET derived_version = 0 WHERE id = ?", id); err != nil {
		return fmt.Errorf("mark derived version: %w", err)
	}
	return nil
}

// guarded runs fn inside a savepoint so that a failure or panic in derivation
// is logged and undone without aborting the surrounding write.
func guarded(ctx context.Context, tx *sql.Tx, op, memoryID string, fn func() error) bool {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT holt_derive"); err != nil {
		slog.Warn("derivation skipped", "op", op, "memory_id", memoryID, "err", err)
		return false
	}
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return fn()
	}()
	if err != nil {
		slog.Warn("derivation failed", "op", op, "memory_id", memoryID, "err", err)
		if _, rerr := tx.ExecContext(ctx, "ROLLBACK TO holt_derive"); rerr != nil {
			slog.Warn("derivation rollback failed", "op", op, "memory_id", memoryID, "err", rerr)
		}
	}
	if _, rerr := tx.ExecContext(ctx, "RELEASE holt_derive"); rerr != nil {
		slog.Warn("derivation release failed", "op", op, "memory_id", memoryID, "err", rerr)
	}
	return err == nil
}
