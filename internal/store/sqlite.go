package store

import (
	"context"
	"crypto/rand"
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
	SchemaVersion = 2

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
	Embedded        bool     `json:"embedded"`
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
	}

	for _, m := range migrations {
		if !existing[m.column] {
			if _, err := s.db.Exec(m.stmt); err != nil {
				return fmt.Errorf("migrate memories add column %s: %w", m.column, err)
			}
		}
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

// UpsertMemory inserts a new memory or updates an existing memory by ID.
// It returns the stored record, a boolean indicating whether a new row was
// created, and any error.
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
	)
	err = tx.QueryRowContext(
		ctx,
		"SELECT created_at, occurrence_count FROM memories WHERE id = ?",
		memID,
	).Scan(&existingCreatedAt, &existingOcc)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		created = true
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
				source_harness, embedding_json, occurrence_count,
				access_count, last_accessed_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?)`,
			memID, in.Bucket, scopeClean, titleClean, contentClean, tagsJSON,
			harnessClean, embeddingJSON, createdAt, now,
		)
	} else {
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
				occurrence_count = occurrence_count + 1,
				updated_at = ?
			WHERE id = ?`,
			in.Bucket, scopeClean, titleClean, contentClean, tagsJSON,
			harnessClean, embeddingJSON, now, memID,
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
		Embedded:        embedded,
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
		        occurrence_count, access_count, last_accessed_at, created_at, updated_at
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
			        occurrence_count, access_count, last_accessed_at, created_at, updated_at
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

// PatchInput contains optional fields for a partial memory update.
// Only non-nil fields are applied. At least one field must be non-nil.
type PatchInput struct {
	Title   *string
	Content *string
	Tags    *[]string
	Scope   *string
	Bucket  *string
}

// PatchResult is returned by PATCH /memories/{id}.
type PatchResult struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	Embedded        bool     `json:"embedded"`
	OccurrenceCount int      `json:"occurrence_count"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// PatchMemory applies a partial update to an existing memory by ID.
// Only non-nil fields in PatchInput are changed. It increments occurrence_count,
// re-indexes FTS5, and re-embeds only if content changed.
func (s *Store) PatchMemory(ctx context.Context, id string, in PatchInput) (PatchResult, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return PatchResult{}, ErrNotFound
	}

	// Validate bucket if provided.
	if in.Bucket != nil && !IsValidBucket(*in.Bucket) {
		return PatchResult{}, validationErr("bucket must be 'personal' or 'team'")
	}

	// Validate title/content if provided.
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return PatchResult{}, validationErr("title must be a non-empty string")
	}
	if in.Content != nil && strings.TrimSpace(*in.Content) == "" {
		return PatchResult{}, validationErr("content must be a non-empty string")
	}

	// Phase 1: read existing record under the lock.
	s.mu.Lock()
	var (
		existing       Memory
		tagsJSON       string
		lastAccessedAt sql.NullString
		oldEmbedJSON   sql.NullString
	)
	err := s.db.QueryRowContext(
		ctx,
		`SELECT id, bucket, scope, title, content, tags_json, source_harness,
		        embedding_json, occurrence_count, access_count, last_accessed_at,
		        created_at, updated_at
		 FROM memories WHERE id = ?`,
		memID,
	).Scan(
		&existing.ID, &existing.Bucket, &existing.Scope,
		&existing.Title, &existing.Content, &tagsJSON,
		&existing.SourceHarness, &oldEmbedJSON,
		&existing.OccurrenceCount, &existing.AccessCount,
		&lastAccessedAt, &existing.CreatedAt, &existing.UpdatedAt,
	)
	s.mu.Unlock()

	if errors.Is(err, sql.ErrNoRows) {
		return PatchResult{}, ErrNotFound
	}
	if err != nil {
		return PatchResult{}, fmt.Errorf("query memory for patch: %w", err)
	}
	existing.Tags = decodeTags(tagsJSON)

	// Apply patches.
	contentChanged := false
	if in.Title != nil {
		existing.Title = strings.TrimSpace(*in.Title)
	}
	if in.Content != nil {
		newContent := strings.TrimSpace(*in.Content)
		if newContent != existing.Content {
			contentChanged = true
		}
		existing.Content = newContent
	}
	if in.Tags != nil {
		cleaned := make([]string, 0, len(*in.Tags))
		for _, t := range *in.Tags {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		existing.Tags = cleaned
	}
	if in.Scope != nil {
		scopeClean := strings.TrimSpace(*in.Scope)
		if scopeClean == "" {
			scopeClean = "global"
		}
		existing.Scope = scopeClean
	}
	if in.Bucket != nil {
		existing.Bucket = *in.Bucket
	}

	// Embed outside the lock (HTTP call with 5s timeout).
	var (
		embeddingJSON sql.NullString
		embedded      bool
	)
	if contentChanged {
		// Content changed: clear stale embedding, then re-embed if possible.
		if s.embedder != nil {
			embedText := existing.Title + "\n\n" + existing.Content
			if len(existing.Tags) > 0 {
				embedText += "\n\n" + strings.Join(existing.Tags, " ")
			}
			vec, embedErr := s.embedder.Embed(ctx, embedText)
			if embedErr == nil && len(vec) > 0 {
				if raw, merr := json.Marshal(vec); merr == nil {
					embeddingJSON = sql.NullString{String: string(raw), Valid: true}
					embedded = true
				}
			}
		}
		// If embedder is nil or failed, embeddingJSON stays NULL (stale cleared).
	} else if oldEmbedJSON.Valid {
		// Content unchanged: preserve existing embedding.
		embeddingJSON = oldEmbedJSON
		embedded = true
	}

	newTagsJSONBytes, err := json.Marshal(existing.Tags)
	if err != nil {
		return PatchResult{}, fmt.Errorf("marshal tags: %w", err)
	}
	now := UTCNowISO()

	// Phase 2: write under the lock.
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PatchResult{}, fmt.Errorf("begin patch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE memories SET
			bucket = ?,
			scope = ?,
			title = ?,
			content = ?,
			tags_json = ?,
			embedding_json = ?,
			occurrence_count = occurrence_count + 1,
			updated_at = ?
		WHERE id = ?`,
		existing.Bucket, existing.Scope, existing.Title, existing.Content,
		string(newTagsJSONBytes), embeddingJSON, now, memID,
	)
	if err != nil {
		return PatchResult{}, fmt.Errorf("update memory row: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return PatchResult{}, fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		return PatchResult{}, ErrNotFound
	}

	// Re-index FTS5.
	tagsText := strings.Join(existing.Tags, " ")
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return PatchResult{}, fmt.Errorf("delete fts row: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES (?, ?, ?, ?, ?)",
		memID, existing.Title, existing.Content, tagsText, existing.Scope,
	); err != nil {
		return PatchResult{}, fmt.Errorf("insert fts row: %w", err)
	}

	if err := logAccessTx(ctx, tx, memID, "patch", "", "", now); err != nil {
		return PatchResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return PatchResult{}, fmt.Errorf("commit patch tx: %w", err)
	}

	return PatchResult{
		ID:              memID,
		Bucket:          existing.Bucket,
		Scope:           existing.Scope,
		Title:           existing.Title,
		Content:         existing.Content,
		Tags:            existing.Tags,
		SourceHarness:   existing.SourceHarness,
		Embedded:        embedded,
		OccurrenceCount: existing.OccurrenceCount + 1,
		CreatedAt:       existing.CreatedAt,
		UpdatedAt:       now,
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
