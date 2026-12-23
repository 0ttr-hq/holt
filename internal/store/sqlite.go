package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	_ "modernc.org/sqlite"
)

const (
	// SchemaVersion identifies the current Holt SQLite schema revision.
	SchemaVersion = 3

	// MaxBatchIDs is the maximum number of memory IDs accepted by BatchGet.
	MaxBatchIDs = 100
)

// ErrNotFound indicates a requested memory does not exist.
var ErrNotFound = errors.New("memory not found")

// ValidationError indicates invalid caller-supplied input.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

func validationErr(msg string) error {
	return &ValidationError{Message: msg}
}

// IsValidBucket reports whether bucket is one of the allowed memory buckets.
func IsValidBucket(bucket string) bool {
	return bucket == "personal" || bucket == "team"
}

// UTCNowISO returns the current UTC timestamp in RFC3339 format (YYYY-MM-DDTHH:MM:SSZ).
func UTCNowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func generateID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// Memory represents a full stored memory record.
type Memory struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	ContentHash     string   `json:"content_hash"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// UpsertInput contains the fields for creating or updating a memory.
type UpsertInput struct {
	ID            string
	Bucket        string
	Scope         string
	Title         string
	Content       string
	Tags          []string
	SourceHarness string
}

// UpsertResult is returned by POST /memories.
type UpsertResult struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	ContentHash     string   `json:"content_hash"`
	Embedded        bool     `json:"embedded"`
	Deduplicated    bool     `json:"deduplicated"`
	OccurrenceCount int      `json:"occurrence_count"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// BatchResult is returned by POST /memories/batch.
type BatchResult struct {
	Count    int      `json:"count"`
	Memories []Memory `json:"memories"`
	Missing  []string `json:"missing"`
}

// Store provides thread-safe SQLite + FTS5 + vector hybrid memory storage.
type Store struct {
	db       *sql.DB
	dbPath   string
	embedder embed.Embedder
	mu       sync.RWMutex
}

// Open initializes a SQLite-backed memory store, creating parent directories
// and migrating legacy schemas as needed.
func Open(dbPath string, embedder embed.Embedder) (*Store, error) {
	if dbPath == "" {
		return nil, validationErr("db path must not be empty")
	}

	if dbPath != ":memory:" {
		absPath, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	// Single connection guarantees per-connection pragmas persist and prevents
	// in-process SQLITE_BUSY contention under concurrent HTTP requests.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &Store{
		db:       db,
		dbPath:   dbPath,
		embedder: embedder,
	}

	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initSchema() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dbPath != ":memory:" {
		if _, err := s.db.Exec("PRAGMA journal_mode=WAL;"); err != nil {
			return fmt.Errorf("enable WAL mode: %w", err)
		}
	}
	pragmas := []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS memories (
			id TEXT PRIMARY KEY,
			bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
			scope TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			tags_json TEXT NOT NULL,
			source_harness TEXT NOT NULL,
			embedding_json TEXT,
			content_hash TEXT,
			occurrence_count INTEGER NOT NULL DEFAULT 1,
			access_count INTEGER NOT NULL DEFAULT 0,
			last_accessed_at TEXT,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_bucket_scope ON memories(bucket, scope)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_updated_at ON memories(updated_at DESC)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
			memory_id UNINDEXED,
			title,
			content,
			tags,
			scope
		)`,
		`CREATE TABLE IF NOT EXISTS access_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			memory_id TEXT NOT NULL,
			action TEXT NOT NULL,
			query TEXT NOT NULL DEFAULT '',
			caller TEXT NOT NULL DEFAULT '',
			accessed_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_access_log_memory_id ON access_log(memory_id)`,
		`CREATE INDEX IF NOT EXISTS idx_access_log_accessed_at ON access_log(accessed_at DESC)`,
	}

	for _, stmt := range ddl {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("initialize schema: %w", err)
		}
	}

	if err := s.migrateLegacyMemoriesLocked(); err != nil {
		return err
	}
	return nil
}

// migrateLegacyMemoriesLocked upgrades tables created by the Python service
// that predate occurrence_count, access_count, and last_accessed_at.
func (s *Store) migrateLegacyMemoriesLocked() error {
	rows, err := s.db.Query("PRAGMA table_info(memories)")
	if err != nil {
		return fmt.Errorf("inspect memories table_info: %w", err)
	}

	existing := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table_info: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate table_info: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close table_info: %w", err)
	}

	migrations := []struct {
		column string
		stmt   string
	}{
		{
			column: "occurrence_count",
			stmt:   "ALTER TABLE memories ADD COLUMN occurrence_count INTEGER NOT NULL DEFAULT 1",
		},
		{
			column: "access_count",
			stmt:   "ALTER TABLE memories ADD COLUMN access_count INTEGER NOT NULL DEFAULT 0",
		},
		{
			column: "last_accessed_at",
			stmt:   "ALTER TABLE memories ADD COLUMN last_accessed_at TEXT",
		},
		{
			column: "content_hash",
			stmt:   "ALTER TABLE memories ADD COLUMN content_hash TEXT",
		},
	}

	for _, m := range migrations {
		if !existing[m.column] {
			if _, err := s.db.Exec(m.stmt); err != nil {
				return fmt.Errorf("migrate memories add column %s: %w", m.column, err)
			}
		}
	}

	// Backfill content_hash for rows that predate the column, deduplicate
	// any legacy rows that share the same (bucket, scope, content_hash), and
	// create the partial unique index — all inside a transaction so a legacy
	// DB with pre-existing duplicates does not permanently brick Open().
	if !existing["content_hash"] {
		tx, txErr := s.db.Begin()
		if txErr != nil {
			return fmt.Errorf("begin backfill tx: %w", txErr)
		}
		defer func() { _ = tx.Rollback() }()

		rows2, err := tx.Query("SELECT id, bucket, scope, title, content FROM memories WHERE content_hash IS NULL")
		if err != nil {
			return fmt.Errorf("query backfill rows: %w", err)
		}
		type backfillRow struct {
			id, bucket, scope, title, content string
		}
		var pending []backfillRow
		for rows2.Next() {
			var r backfillRow
			if err := rows2.Scan(&r.id, &r.bucket, &r.scope, &r.title, &r.content); err != nil {
				_ = rows2.Close()
				return fmt.Errorf("scan backfill row: %w", err)
			}
			pending = append(pending, r)
		}
		if err := rows2.Err(); err != nil {
			_ = rows2.Close()
			return fmt.Errorf("iterate backfill rows: %w", err)
		}
		_ = rows2.Close()

		// Set content_hash on every row.
		for _, r := range pending {
			h := ContentHash(r.title, r.content)
			if _, err := tx.Exec("UPDATE memories SET content_hash = ? WHERE id = ?", h, r.id); err != nil {
				return fmt.Errorf("backfill content_hash for %s: %w", r.id, err)
			}
		}

		// Deduplicate: for each set of rows sharing (bucket, scope, content_hash),
		// keep the oldest row (MIN id as tiebreaker) and merge occurrence_count
		// from the duplicates, then delete the extras.
		dupRows, err := tx.Query(`
			SELECT bucket, scope, content_hash, COUNT(*) AS cnt
			FROM memories
			WHERE content_hash IS NOT NULL
			GROUP BY bucket, scope, content_hash
			HAVING cnt > 1`)
		if err != nil {
			return fmt.Errorf("query duplicate groups: %w", err)
		}
		type dupGroup struct {
			bucket, scope, hash string
		}
		var dups []dupGroup
		for dupRows.Next() {
			var g dupGroup
			var cnt int
			if err := dupRows.Scan(&g.bucket, &g.scope, &g.hash, &cnt); err != nil {
				_ = dupRows.Close()
				return fmt.Errorf("scan duplicate group: %w", err)
			}
			dups = append(dups, g)
		}
		if err := dupRows.Err(); err != nil {
			_ = dupRows.Close()
			return fmt.Errorf("iterate duplicate groups: %w", err)
		}
		_ = dupRows.Close()

		for _, g := range dups {
			// Pick the keeper (earliest created_at, then MIN(id) as tiebreaker).
			var keeperID string
			if err := tx.QueryRow(
				`SELECT id FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ? ORDER BY created_at ASC, id ASC LIMIT 1`,
				g.bucket, g.scope, g.hash,
			).Scan(&keeperID); err != nil {
				return fmt.Errorf("find keeper for dedup group: %w", err)
			}
			// Sum occurrence_count from all duplicates to merge into the keeper.
			var totalOcc int
			if err := tx.QueryRow(
				`SELECT COALESCE(SUM(occurrence_count), 0) FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ? AND id != ?`,
				g.bucket, g.scope, g.hash, keeperID,
			).Scan(&totalOcc); err != nil {
				return fmt.Errorf("sum duplicate occurrence_count: %w", err)
			}
			if _, err := tx.Exec(
				`UPDATE memories SET occurrence_count = occurrence_count + ? WHERE id = ?`,
				totalOcc, keeperID,
			); err != nil {
				return fmt.Errorf("merge occurrence_count into keeper: %w", err)
			}
			// Delete FTS rows for the duplicates.
			if _, err := tx.Exec(
				`DELETE FROM memories_fts WHERE memory_id IN (SELECT id FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ? AND id != ?)`,
				g.bucket, g.scope, g.hash, keeperID,
			); err != nil {
				return fmt.Errorf("delete duplicate fts rows: %w", err)
			}
			// Delete the duplicate rows.
			if _, err := tx.Exec(
				`DELETE FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ? AND id != ?`,
				g.bucket, g.scope, g.hash, keeperID,
			); err != nil {
				return fmt.Errorf("delete duplicate rows: %w", err)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit backfill tx: %w", err)
		}
	}

	// Always ensure the dedup index exists (safe with IF NOT EXISTS).
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_dedup ON memories(bucket, scope, content_hash) WHERE content_hash IS NOT NULL`); err != nil {
		return fmt.Errorf("create dedup index: %w", err)
	}

	return nil
}

// Close closes the underlying SQLite database handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for internal packages such as sync.
func (s *Store) DB() *sql.DB { return s.db }

// DBPath returns the configured SQLite database path.
func (s *Store) DBPath() string { return s.dbPath }

// SchemaVersion returns the current schema version integer.
func (s *Store) SchemaVersion() int { return SchemaVersion }

// Lock acquires the store's exclusive lock.
func (s *Store) Lock() { s.mu.Lock() }

// Unlock releases the store's exclusive lock.
func (s *Store) Unlock() { s.mu.Unlock() }

// RLock acquires the store's shared read lock.
func (s *Store) RLock() { s.mu.RLock() }

// RUnlock releases the store's shared read lock.
func (s *Store) RUnlock() { s.mu.RUnlock() }

// Count returns the total number of stored memories.
func (s *Store) Count(ctx context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cnt int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories").Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count memories: %w", err)
	}
	return cnt, nil
}

// ContentHash returns the SHA-256 hex digest of normalized title+content,
// used for content-based deduplication within a (bucket, scope) pair.
func ContentHash(title, content string) string {
	normalized := strings.ToLower(strings.TrimSpace(title)) + "\n" + strings.ToLower(strings.TrimSpace(content))
	h := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(h[:])
}

// UpsertMemory inserts a new memory or updates an existing memory by ID.
// When no ID is provided and the content hash matches an existing record in
// the same bucket+scope, the existing record's occurrence_count is incremented
// (content-based deduplication). It returns the stored record, a boolean
// indicating whether a new row was created, and any error.
func (s *Store) UpsertMemory(ctx context.Context, in UpsertInput) (UpsertResult, bool, error) {
	if !IsValidBucket(in.Bucket) {
		return UpsertResult{}, false, validationErr("bucket must be 'personal' or 'team'")
	}

	scopeClean := strings.TrimSpace(in.Scope)
	if scopeClean == "" {
		scopeClean = "global"
	}
	titleClean := strings.TrimSpace(in.Title)
	contentClean := strings.TrimSpace(in.Content)
	if titleClean == "" || contentClean == "" {
		return UpsertResult{}, false, validationErr("title and content must be non-empty strings")
	}

	tagsClean := make([]string, 0, len(in.Tags))
	for _, t := range in.Tags {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			tagsClean = append(tagsClean, trimmed)
		}
	}

	harnessClean := strings.TrimSpace(in.SourceHarness)
	if harnessClean == "" {
		harnessClean = "unknown"
	}

	memID := strings.TrimSpace(in.ID)
	if memID == "" {
		var err error
		memID, err = generateID()
		if err != nil {
			return UpsertResult{}, false, err
		}
	}

	hash := ContentHash(titleClean, contentClean)

	embedText := titleClean + "\n\n" + contentClean
	if len(tagsClean) > 0 {
		embedText += "\n\n" + strings.Join(tagsClean, " ")
	}

	var (
		embeddingJSON sql.NullString
		embedded      bool
	)
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, embedText)
		if err == nil && len(vec) > 0 {
			if raw, merr := json.Marshal(vec); merr == nil {
				embeddingJSON = sql.NullString{String: string(raw), Valid: true}
				embedded = true
			}
		}
	}

	tagsJSONBytes, err := json.Marshal(tagsClean)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("marshal tags: %w", err)
	}
	tagsJSON := string(tagsJSONBytes)
	tagsText := strings.Join(tagsClean, " ")
	now := UTCNowISO()

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("begin upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingCreatedAt string
		existingOcc       int
		created           bool
		deduplicated      bool
	)

	// First check by explicit ID.
	err = tx.QueryRowContext(
		ctx,
		"SELECT created_at, occurrence_count FROM memories WHERE id = ?",
		memID,
	).Scan(&existingCreatedAt, &existingOcc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No row with this ID. If the caller did NOT supply an explicit ID,
		// check for a content hash match in the same bucket+scope (dedup).
		if strings.TrimSpace(in.ID) == "" {
			var dupID string
			var dupCreatedAt string
			var dupOcc int
			dupErr := tx.QueryRowContext(
				ctx,
				"SELECT id, created_at, occurrence_count FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ?",
				in.Bucket, scopeClean, hash,
			).Scan(&dupID, &dupCreatedAt, &dupOcc)
			if dupErr == nil {
				// Found a duplicate — merge into the existing record.
				memID = dupID
				existingCreatedAt = dupCreatedAt
				existingOcc = dupOcc
				created = false
				deduplicated = true
			} else if !errors.Is(dupErr, sql.ErrNoRows) {
				return UpsertResult{}, false, fmt.Errorf("query dedup match: %w", dupErr)
			} else {
				created = true
			}
		} else {
			// Explicit ID for a new row. Check whether another row already
			// occupies this (bucket, scope, content_hash) slot so we don't
			// hit the unique index and return HTTP 500.
			var conflictID string
			conflictErr := tx.QueryRowContext(
				ctx,
				"SELECT id FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ?",
				in.Bucket, scopeClean, hash,
			).Scan(&conflictID)
			if conflictErr == nil {
				return UpsertResult{}, false, validationErr(
					fmt.Sprintf("content hash collision: memory %q in the same bucket+scope already has identical content", conflictID))
			} else if !errors.Is(conflictErr, sql.ErrNoRows) {
				return UpsertResult{}, false, fmt.Errorf("check hash collision: %w", conflictErr)
			}
			created = true
		}
	case err != nil:
		return UpsertResult{}, false, fmt.Errorf("query existing memory: %w", err)
	}

	var (
		createdAt       string
		occurrenceCount int
	)
	if created {
		createdAt = now
		occurrenceCount = 1
		_, err = tx.ExecContext(
			ctx,
			`INSERT INTO memories (
				id, bucket, scope, title, content, tags_json,
				source_harness, embedding_json, content_hash, occurrence_count,
				access_count, last_accessed_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?)`,
			memID, in.Bucket, scopeClean, titleClean, contentClean, tagsJSON,
			harnessClean, embeddingJSON, hash, createdAt, now,
		)
	} else {
		// Updating an existing row. If the content (and thus hash) changed,
		// verify the new hash doesn't collide with a *different* row in the
		// same (bucket, scope).
		var conflictID string
		conflictErr := tx.QueryRowContext(
			ctx,
			"SELECT id FROM memories WHERE bucket = ? AND scope = ? AND content_hash = ? AND id != ?",
			in.Bucket, scopeClean, hash, memID,
		).Scan(&conflictID)
		if conflictErr == nil {
			return UpsertResult{}, false, validationErr(
				fmt.Sprintf("content hash collision: memory %q in the same bucket+scope already has identical content", conflictID))
		} else if !errors.Is(conflictErr, sql.ErrNoRows) {
			return UpsertResult{}, false, fmt.Errorf("check update hash collision: %w", conflictErr)
		}

		createdAt = existingCreatedAt
		occurrenceCount = existingOcc + 1
		_, err = tx.ExecContext(
			ctx,
			`UPDATE memories SET
				bucket = ?,
				scope = ?,
				title = ?,
				content = ?,
				tags_json = ?,
				source_harness = ?,
				embedding_json = ?,
				content_hash = ?,
				occurrence_count = occurrence_count + 1,
				updated_at = ?
			WHERE id = ?`,
			in.Bucket, scopeClean, titleClean, contentClean, tagsJSON,
			harnessClean, embeddingJSON, hash, now, memID,
		)
	}
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("write memory row: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return UpsertResult{}, false, fmt.Errorf("delete fts row: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES (?, ?, ?, ?, ?)",
		memID, titleClean, contentClean, tagsText, scopeClean,
	); err != nil {
		return UpsertResult{}, false, fmt.Errorf("insert fts row: %w", err)
	}

	if err := logAccessTx(ctx, tx, memID, "upsert", "", harnessClean, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return UpsertResult{}, false, fmt.Errorf("commit upsert tx: %w", err)
	}

	return UpsertResult{
		ID:              memID,
		Bucket:          in.Bucket,
		Scope:           scopeClean,
		Title:           titleClean,
		Content:         contentClean,
		Tags:            tagsClean,
		SourceHarness:   harnessClean,
		ContentHash:     hash,
		Embedded:        embedded,
		Deduplicated:    deduplicated,
		OccurrenceCount: occurrenceCount,
		CreatedAt:       createdAt,
		UpdatedAt:       now,
	}, created, nil
}

// GetMemory fetches a single memory by ID and records a "get" access.
func (s *Store) GetMemory(ctx context.Context, id, caller string) (Memory, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, ErrNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, fmt.Errorf("begin get tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mem, err := scanMemoryRow(tx.QueryRowContext(
		ctx,
		`SELECT id, bucket, scope, title, content, tags_json, source_harness,
		        content_hash, occurrence_count, access_count, last_accessed_at, created_at, updated_at
		 FROM memories WHERE id = ?`,
		memID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory %q: %w", memID, err)
	}

	now := UTCNowISO()
	if err := touchMemoryAccessTx(ctx, tx, memID, now); err != nil {
		return Memory{}, err
	}
	if err := logAccessTx(ctx, tx, memID, "get", "", caller, now); err != nil {
		return Memory{}, err
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit get tx: %w", err)
	}

	mem.AccessCount++
	mem.LastAccessedAt = &now
	return mem, nil
}

// BatchGetMemories fetches up to MaxBatchIDs memories by ID and records "get" accesses.
func (s *Store) BatchGetMemories(ctx context.Context, ids []string, caller string) (BatchResult, error) {
	if len(ids) > MaxBatchIDs {
		return BatchResult{}, validationErr(fmt.Sprintf("ids cannot exceed %d items", MaxBatchIDs))
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BatchResult{}, fmt.Errorf("begin batch get tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	memories := make([]Memory, 0, len(ids))
	missing := make([]string, 0)
	seen := make(map[string]bool, len(ids))
	now := UTCNowISO()

	for _, rawID := range ids {
		memID := strings.TrimSpace(rawID)
		if memID == "" {
			continue
		}
		if seen[memID] {
			continue
		}
		seen[memID] = true

		mem, err := scanMemoryRow(tx.QueryRowContext(
			ctx,
			`SELECT id, bucket, scope, title, content, tags_json, source_harness,
			        content_hash, occurrence_count, access_count, last_accessed_at, created_at, updated_at
			 FROM memories WHERE id = ?`,
			memID,
		))
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, memID)
			continue
		}
		if err != nil {
			return BatchResult{}, fmt.Errorf("query memory %q: %w", memID, err)
		}

		if err := touchMemoryAccessTx(ctx, tx, memID, now); err != nil {
			return BatchResult{}, err
		}
		if err := logAccessTx(ctx, tx, memID, "get", "", caller, now); err != nil {
			return BatchResult{}, err
		}
		mem.AccessCount++
		mem.LastAccessedAt = &now
		memories = append(memories, mem)
	}

	if err := tx.Commit(); err != nil {
		return BatchResult{}, fmt.Errorf("commit batch get tx: %w", err)
	}

	return BatchResult{
		Count:    len(memories),
		Memories: memories,
		Missing:  missing,
	}, nil
}

// DeleteMemory deletes a memory from both memories and memories_fts.
func (s *Store) DeleteMemory(ctx context.Context, id string) (bool, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id = ?", memID)
	if err != nil {
		return false, fmt.Errorf("delete memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return false, fmt.Errorf("delete fts row: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit delete tx: %w", err)
	}
	return affected > 0, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMemoryRow(scanner rowScanner) (Memory, error) {
	var (
		m              Memory
		tagsJSON       string
		contentHash    sql.NullString
		lastAccessedAt sql.NullString
	)
	err := scanner.Scan(
		&m.ID,
		&m.Bucket,
		&m.Scope,
		&m.Title,
		&m.Content,
		&tagsJSON,
		&m.SourceHarness,
		&contentHash,
		&m.OccurrenceCount,
		&m.AccessCount,
		&lastAccessedAt,
		&m.CreatedAt,
		&m.UpdatedAt,
	)
	if err != nil {
		return Memory{}, err
	}
	m.Tags = decodeTags(tagsJSON)
	if contentHash.Valid {
		m.ContentHash = contentHash.String
	}
	if lastAccessedAt.Valid && lastAccessedAt.String != "" {
		val := lastAccessedAt.String
		m.LastAccessedAt = &val
	}
	return m, nil
}

func decodeTags(raw string) []string {
	var tags []string
	if err := json.Unmarshal([]byte(raw), &tags); err != nil || tags == nil {
		return []string{}
	}
	return tags
}

func touchMemoryAccessTx(ctx context.Context, tx *sql.Tx, memoryID, accessedAt string) error {
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE memories SET access_count = access_count + 1, last_accessed_at = ? WHERE id = ?",
		accessedAt, memoryID,
	); err != nil {
		return fmt.Errorf("update memory access_count: %w", err)
	}
	return nil
}

func logAccessTx(ctx context.Context, tx *sql.Tx, memoryID, action, query, caller, accessedAt string) error {
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO access_log (memory_id, action, query, caller, accessed_at) VALUES (?, ?, ?, ?, ?)",
		memoryID, action, query, caller, accessedAt,
	); err != nil {
		return fmt.Errorf("insert access_log: %w", err)
	}
	return nil
}
