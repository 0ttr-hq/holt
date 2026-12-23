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
	"github.com/0ttr-hq/holt/internal/vector"
	_ "modernc.org/sqlite"
)

const (
	// SchemaVersion identifies the current Holt SQLite schema revision.
	SchemaVersion = 2

	// MaxBatchIDs is the maximum number of memory IDs accepted by BatchGet.
	MaxBatchIDs = 100

	// MaxBulkItems is the maximum number of items accepted by bulk operations.
	MaxBulkItems = 500

	// DefaultDedupThreshold is the cosine similarity threshold above which
	// passive deduplication merges a new write into an existing memory.
	DefaultDedupThreshold = 0.92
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

// MemoryWithEmbedding pairs a stored Memory with its parsed embedding vector.
type MemoryWithEmbedding struct {
	Memory
	Embedding []float64 `json:"embedding,omitempty"`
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
	Deduplicated    bool     `json:"deduplicated,omitempty"`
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

// BulkUpsertItemResult is the per-item result for a bulk upsert operation.
type BulkUpsertItemResult struct {
	Index  int           `json:"index"`
	Status string        `json:"status"` // "created", "updated", or "error"
	ID     string        `json:"id,omitempty"`
	Error  string        `json:"error,omitempty"`
	Memory *UpsertResult `json:"memory,omitempty"`
}

// BulkUpsertResult is returned by POST /memories/bulk.
type BulkUpsertResult struct {
	Total     int                    `json:"total"`
	Succeeded int                    `json:"succeeded"`
	Failed    int                    `json:"failed"`
	Results   []BulkUpsertItemResult `json:"results"`
}

// BulkDeleteItemResult is the per-item result for a bulk delete operation.
type BulkDeleteItemResult struct {
	Index  int    `json:"index"`
	ID     string `json:"id"`
	Status string `json:"status"` // "deleted", "not_found", or "error"
	Error  string `json:"error,omitempty"`
}

// BulkDeleteResult is returned by DELETE /memories/bulk.
type BulkDeleteResult struct {
	Total    int                    `json:"total"`
	Deleted  int                    `json:"deleted"`
	NotFound int                    `json:"not_found"`
	Failed   int                    `json:"failed"`
	Results  []BulkDeleteItemResult `json:"results"`
}

type bucketScope struct {
	bucket string
	scope  string
}

type cachedEmbedding struct {
	id   string
	vec  []float64
	norm float64
}

// Store provides thread-safe SQLite + FTS5 + vector hybrid memory storage.
type Store struct {
	db              *sql.DB
	dbPath          string
	embedder        embed.Embedder
	dedupThreshold  float64
	vecCache        map[bucketScope]map[string]cachedEmbedding
	vecCacheByID    map[string]bucketScope
	vecCacheVersion int64
	vecCacheLoaded  bool
	mu              sync.RWMutex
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
		db:             db,
		dbPath:         dbPath,
		embedder:       embedder,
		dedupThreshold: DefaultDedupThreshold,
		vecCache:       make(map[bucketScope]map[string]cachedEmbedding),
		vecCacheByID:   make(map[string]bucketScope),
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

// SetDedupThreshold sets the cosine similarity threshold for passive dedup on write.
// A value <= 0 disables passive deduplication.
func (s *Store) SetDedupThreshold(threshold float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dedupThreshold = threshold
}

// DedupThreshold returns the current passive deduplication cosine threshold.
func (s *Store) DedupThreshold() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dedupThreshold
}

// Embedder returns the configured embedder (may be nil).
func (s *Store) Embedder() embed.Embedder { return s.embedder }

func (s *Store) queryDataVersionLocked(ctx context.Context) (int64, bool) {
	var ver int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA data_version").Scan(&ver); err != nil {
		return 0, false
	}
	return ver, true
}

func (s *Store) ensureVectorCacheLocked(ctx context.Context) error {
	ver, hasVer := s.queryDataVersionLocked(ctx)
	if s.vecCacheLoaded && hasVer && ver == s.vecCacheVersion {
		return nil
	}

	rows, err := s.db.QueryContext(
		ctx,
		"SELECT id, bucket, scope, embedding_json FROM memories WHERE embedding_json IS NOT NULL",
	)
	if err != nil {
		return fmt.Errorf("load vector cache: %w", err)
	}
	defer rows.Close()

	cache := make(map[bucketScope]map[string]cachedEmbedding)
	byID := make(map[string]bucketScope)

	for rows.Next() {
		var (
			id      string
			bucket  string
			scope   string
			embJSON sql.NullString
		)
		if err := rows.Scan(&id, &bucket, &scope, &embJSON); err != nil {
			return fmt.Errorf("scan vector cache row: %w", err)
		}
		if !embJSON.Valid || embJSON.String == "" {
			continue
		}
		var vec []float64
		if err := json.Unmarshal([]byte(embJSON.String), &vec); err != nil || len(vec) == 0 {
			continue
		}
		norm := vector.Norm(vec)
		if norm <= 0 {
			continue
		}
		bs := bucketScope{bucket: bucket, scope: scope}
		if cache[bs] == nil {
			cache[bs] = make(map[string]cachedEmbedding)
		}
		cache[bs][id] = cachedEmbedding{id: id, vec: vec, norm: norm}
		byID[id] = bs
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate vector cache rows: %w", err)
	}

	s.vecCache = cache
	s.vecCacheByID = byID
	s.vecCacheVersion = ver
	s.vecCacheLoaded = true
	return nil
}

func (s *Store) putVectorCacheLocked(id, bucket, scope string, vec []float64) {
	if !s.vecCacheLoaded {
		return
	}
	if oldBS, exists := s.vecCacheByID[id]; exists {
		if m := s.vecCache[oldBS]; m != nil {
			delete(m, id)
		}
		delete(s.vecCacheByID, id)
	}
	if len(vec) == 0 {
		return
	}
	norm := vector.Norm(vec)
	if norm <= 0 {
		return
	}
	bs := bucketScope{bucket: bucket, scope: scope}
	if s.vecCache[bs] == nil {
		s.vecCache[bs] = make(map[string]cachedEmbedding)
	}
	copied := make([]float64, len(vec))
	copy(copied, vec)
	s.vecCache[bs][id] = cachedEmbedding{id: id, vec: copied, norm: norm}
	s.vecCacheByID[id] = bs
}

func (s *Store) deleteVectorCacheLocked(id string) {
	if !s.vecCacheLoaded {
		return
	}
	if oldBS, exists := s.vecCacheByID[id]; exists {
		if m := s.vecCache[oldBS]; m != nil {
			delete(m, id)
		}
		delete(s.vecCacheByID, id)
	}
}

func (s *Store) findBestDedupMatchLocked(ctx context.Context, bucket, scope string, vec []float64) (string, float64, error) {
	if s.dedupThreshold <= 0 || len(vec) == 0 {
		return "", 0, nil
	}
	queryNorm := vector.Norm(vec)
	if queryNorm <= 0 {
		return "", 0, nil
	}
	if err := s.ensureVectorCacheLocked(ctx); err != nil {
		return "", 0, err
	}

	candidates := s.vecCache[bucketScope{bucket: bucket, scope: scope}]
	if len(candidates) == 0 {
		return "", 0, nil
	}

	var (
		bestID  string
		bestSim float64
	)
	for _, entry := range candidates {
		sim := vector.CosineSimilarityWithNorms(vec, queryNorm, entry.vec, entry.norm)
		if sim > s.dedupThreshold && (sim > bestSim || (sim == bestSim && (bestID == "" || entry.id < bestID))) {
			bestSim = sim
			bestID = entry.id
		}
	}
	return bestID, bestSim, nil
}

func mergeTags(existing, incoming []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	out := make([]string, 0, len(existing)+len(incoming))
	for _, t := range existing {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, t := range incoming {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func buildEmbedText(title, content string, tags []string) string {
	embedText := title + "\n\n" + content
	if len(tags) > 0 {
		embedText += "\n\n" + strings.Join(tags, " ")
	}
	return embedText
}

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
// When ID is empty and embeddings are available, passive deduplication checks
// existing memories in the same bucket and scope and merges into the best match
// whose cosine similarity exceeds the configured threshold (default 0.92).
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

	explicitID := strings.TrimSpace(in.ID)
	embedText := buildEmbedText(titleClean, contentClean, tagsClean)

	var (
		embedVec      []float64
		embeddingJSON sql.NullString
		embedded      bool
	)
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, embedText)
		if err == nil && len(vec) > 0 {
			if raw, merr := json.Marshal(vec); merr == nil {
				embedVec = vec
				embeddingJSON = sql.NullString{String: string(raw), Valid: true}
				embedded = true
			}
		}
	}

	now := UTCNowISO()

	s.mu.Lock()
	defer s.mu.Unlock()

	memID := explicitID
	deduped := false
	if memID == "" && len(embedVec) > 0 && s.dedupThreshold > 0 {
		if matchID, _, err := s.findBestDedupMatchLocked(ctx, in.Bucket, scopeClean, embedVec); err == nil && matchID != "" {
			memID = matchID
			deduped = true
		}
	}
	if memID == "" {
		var err error
		memID, err = generateID()
		if err != nil {
			return UpsertResult{}, false, err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("begin upsert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingTitle     string
		existingContent   string
		existingTagsJSON  string
		existingHarness   string
		existingEmbJSON   sql.NullString
		existingCreatedAt string
		existingOcc       int
		created           bool
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT title, content, tags_json, source_harness, embedding_json, created_at, occurrence_count
		 FROM memories WHERE id = ?`,
		memID,
	).Scan(
		&existingTitle,
		&existingContent,
		&existingTagsJSON,
		&existingHarness,
		&existingEmbJSON,
		&existingCreatedAt,
		&existingOcc,
	)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		created = true
		deduped = false
	case err != nil:
		return UpsertResult{}, false, fmt.Errorf("query existing memory: %w", err)
	}

	finalTitle := titleClean
	finalContent := contentClean
	finalTags := tagsClean
	finalHarness := harnessClean
	finalEmbJSON := embeddingJSON
	finalVec := embedVec
	finalEmbedded := embedded
	logAction := "upsert"

	if !created && deduped {
		logAction = "dedup_merge"
		existingTags := decodeTags(existingTagsJSON)
		finalTags = mergeTags(existingTags, tagsClean)
		if harnessClean == "unknown" && existingHarness != "" {
			finalHarness = existingHarness
		}
		if strings.EqualFold(existingContent, contentClean) || strings.Contains(existingContent, contentClean) {
			finalContent = existingContent
			if existingTitle != "" {
				finalTitle = existingTitle
			}
			if existingEmbJSON.Valid && existingEmbJSON.String != "" {
				finalEmbJSON = existingEmbJSON
				var prevVec []float64
				if uerr := json.Unmarshal([]byte(existingEmbJSON.String), &prevVec); uerr == nil && len(prevVec) > 0 {
					finalVec = prevVec
					finalEmbedded = true
				}
			}
		}
	}

	tagsJSONBytes, err := json.Marshal(finalTags)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("marshal tags: %w", err)
	}
	tagsJSON := string(tagsJSONBytes)
	tagsText := strings.Join(finalTags, " ")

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
			memID, in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, createdAt, now,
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
			in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, now, memID,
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
		memID, finalTitle, finalContent, tagsText, scopeClean,
	); err != nil {
		return UpsertResult{}, false, fmt.Errorf("insert fts row: %w", err)
	}

	if err := logAccessTx(ctx, tx, memID, logAction, "", finalHarness, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return UpsertResult{}, false, fmt.Errorf("commit upsert tx: %w", err)
	}

	s.putVectorCacheLocked(memID, in.Bucket, scopeClean, finalVec)

	return UpsertResult{
		ID:              memID,
		Bucket:          in.Bucket,
		Scope:           scopeClean,
		Title:           finalTitle,
		Content:         finalContent,
		Tags:            finalTags,
		SourceHarness:   finalHarness,
		Embedded:        finalEmbedded,
		Deduplicated:    deduped,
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

// DeleteMemory deletes a memory from both memories and memories_fts.
func (s *Store) DeleteMemory(ctx context.Context, id string) (bool, error) {
	_, deleted, err := s.DeleteMemoryReturning(ctx, id)
	return deleted, err
}

// DeleteMemoryReturning deletes a memory and returns its metadata before deletion.
func (s *Store) DeleteMemoryReturning(ctx context.Context, id string) (Memory, bool, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, false, fmt.Errorf("begin delete tx: %w", err)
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
		return Memory{}, false, nil
	}
	if err != nil {
		return Memory{}, false, fmt.Errorf("query memory before delete: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id = ?", memID); err != nil {
		return Memory{}, false, fmt.Errorf("delete memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return Memory{}, false, fmt.Errorf("delete fts row: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, false, fmt.Errorf("commit delete tx: %w", err)
	}

	s.deleteVectorCacheLocked(memID)
	return mem, true, nil
}

// ListMemoriesWithEmbeddings returns all stored memories (optionally filtered by
// bucket) along with their parsed embedding vectors.
func (s *Store) ListMemoriesWithEmbeddings(ctx context.Context, bucket string) ([]MemoryWithEmbedding, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}

	query := `SELECT id, bucket, scope, title, content, tags_json, source_harness,
	                 occurrence_count, access_count, last_accessed_at, created_at, updated_at,
	                 embedding_json
	          FROM memories`
	var args []any
	if bucket != "" {
		query += " WHERE bucket = ?"
		args = append(args, bucket)
	}
	query += " ORDER BY updated_at DESC, id ASC"

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list memories with embeddings: %w", err)
	}
	defer rows.Close()

	var result []MemoryWithEmbedding
	for rows.Next() {
		var (
			m              Memory
			tagsJSON       string
			lastAccessedAt sql.NullString
			embJSON        sql.NullString
		)
		if err := rows.Scan(
			&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
			&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
			&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &embJSON,
		); err != nil {
			return nil, fmt.Errorf("scan memory with embedding: %w", err)
		}
		m.Tags = decodeTags(tagsJSON)
		if lastAccessedAt.Valid && lastAccessedAt.String != "" {
			val := lastAccessedAt.String
			m.LastAccessedAt = &val
		}
		var vec []float64
		if embJSON.Valid && embJSON.String != "" {
			_ = json.Unmarshal([]byte(embJSON.String), &vec)
		}
		result = append(result, MemoryWithEmbedding{
			Memory:    m,
			Embedding: vec,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memories with embeddings: %w", err)
	}
	return result, nil
}

// UpdateMemoryConsolidated updates a memory's text, tags, embedding, FTS index,
// and frequency counters in place during distillation.
func (s *Store) UpdateMemoryConsolidated(
	ctx context.Context,
	id, title, content string,
	tags []string,
	occurrenceCount, accessCount int,
	lastAccessedAt *string,
) (Memory, error) {
	memID := strings.TrimSpace(id)
	titleClean := strings.TrimSpace(title)
	contentClean := strings.TrimSpace(content)
	if memID == "" || titleClean == "" || contentClean == "" {
		return Memory{}, validationErr("id, title, and content must be non-empty")
	}
	if occurrenceCount < 1 {
		occurrenceCount = 1
	}
	if accessCount < 0 {
		accessCount = 0
	}

	tagsClean := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		tagsClean = append(tagsClean, trimmed)
	}

	var (
		newVec     []float64
		newEmbJSON sql.NullString
		hasNewEmb  bool
	)
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, buildEmbedText(titleClean, contentClean, tagsClean))
		if err == nil && len(vec) > 0 {
			if raw, merr := json.Marshal(vec); merr == nil {
				newVec = vec
				newEmbJSON = sql.NullString{String: string(raw), Valid: true}
				hasNewEmb = true
			}
		}
	}

	tagsJSONBytes, err := json.Marshal(tagsClean)
	if err != nil {
		return Memory{}, fmt.Errorf("marshal tags: %w", err)
	}
	tagsJSON := string(tagsJSONBytes)
	tagsText := strings.Join(tagsClean, " ")
	now := UTCNowISO()

	var lastAcc sql.NullString
	if lastAccessedAt != nil && strings.TrimSpace(*lastAccessedAt) != "" {
		lastAcc = sql.NullString{String: strings.TrimSpace(*lastAccessedAt), Valid: true}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, fmt.Errorf("begin consolidated update tx: %w", err)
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
		return Memory{}, fmt.Errorf("query memory for consolidation: %w", err)
	}

	if hasNewEmb {
		_, err = tx.ExecContext(
			ctx,
			`UPDATE memories SET
				title = ?,
				content = ?,
				tags_json = ?,
				embedding_json = ?,
				occurrence_count = ?,
				access_count = ?,
				last_accessed_at = ?,
				updated_at = ?
			WHERE id = ?`,
			titleClean, contentClean, tagsJSON, newEmbJSON,
			occurrenceCount, accessCount, lastAcc, now, memID,
		)
	} else {
		_, err = tx.ExecContext(
			ctx,
			`UPDATE memories SET
				title = ?,
				content = ?,
				tags_json = ?,
				occurrence_count = ?,
				access_count = ?,
				last_accessed_at = ?,
				updated_at = ?
			WHERE id = ?`,
			titleClean, contentClean, tagsJSON,
			occurrenceCount, accessCount, lastAcc, now, memID,
		)
	}
	if err != nil {
		return Memory{}, fmt.Errorf("update consolidated memory: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return Memory{}, fmt.Errorf("delete fts row: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES (?, ?, ?, ?, ?)",
		memID, titleClean, contentClean, tagsText, mem.Scope,
	); err != nil {
		return Memory{}, fmt.Errorf("insert fts row: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit consolidated update tx: %w", err)
	}

	if hasNewEmb {
		s.putVectorCacheLocked(memID, mem.Bucket, mem.Scope, newVec)
	}

	mem.Title = titleClean
	mem.Content = contentClean
	mem.Tags = tagsClean
	mem.OccurrenceCount = occurrenceCount
	mem.AccessCount = accessCount
	if lastAcc.Valid {
		val := lastAcc.String
		mem.LastAccessedAt = &val
	} else {
		mem.LastAccessedAt = nil
	}
	mem.UpdatedAt = now
	return mem, nil
}

// UpdateMemoryAccessCount updates a memory's access_count in place without
// modifying updated_at or last_accessed_at (used for staleness decay).
func (s *Store) UpdateMemoryAccessCount(ctx context.Context, id string, accessCount int) error {
	if accessCount < 0 {
		accessCount = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(
		ctx,
		"UPDATE memories SET access_count = ? WHERE id = ?",
		accessCount, strings.TrimSpace(id),
	)
	if err != nil {
		return fmt.Errorf("update access_count: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check access_count rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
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

// BulkUpsertMemories inserts or updates up to MaxBulkItems memories.
// Each item is processed independently; a failure on one item does not
// roll back successful items.
func (s *Store) BulkUpsertMemories(ctx context.Context, inputs []UpsertInput) (BulkUpsertResult, error) {
	if len(inputs) > MaxBulkItems {
		return BulkUpsertResult{}, validationErr(fmt.Sprintf("bulk upsert cannot exceed %d items", MaxBulkItems))
	}
	if len(inputs) == 0 {
		return BulkUpsertResult{}, validationErr("items must be a non-empty array")
	}

	// Pre-compute embeddings outside the lock.
	type precomputed struct {
		embeddingJSON sql.NullString
		embedded      bool
	}
	embeds := make([]precomputed, len(inputs))
	for i, in := range inputs {
		titleClean := strings.TrimSpace(in.Title)
		contentClean := strings.TrimSpace(in.Content)
		if s.embedder != nil && titleClean != "" && contentClean != "" {
			embedText := titleClean + "\n\n" + contentClean
			tagsClean := make([]string, 0, len(in.Tags))
			for _, t := range in.Tags {
				if trimmed := strings.TrimSpace(t); trimmed != "" {
					tagsClean = append(tagsClean, trimmed)
				}
			}
			if len(tagsClean) > 0 {
				embedText += "\n\n" + strings.Join(tagsClean, " ")
			}
			vec, err := s.embedder.Embed(ctx, embedText)
			if err == nil && len(vec) > 0 {
				if raw, merr := json.Marshal(vec); merr == nil {
					embeds[i] = precomputed{
						embeddingJSON: sql.NullString{String: string(raw), Valid: true},
						embedded:      true,
					}
				}
			}
		}
	}

	results := make([]BulkUpsertItemResult, len(inputs))
	succeeded := 0
	failed := 0

	s.mu.Lock()
	defer s.mu.Unlock()

	for i, in := range inputs {
		res, created, err := s.bulkUpsertOneLocked(ctx, in, embeds[i].embeddingJSON, embeds[i].embedded)
		if err != nil {
			var valErr *ValidationError
			errMsg := err.Error()
			if errors.As(err, &valErr) {
				errMsg = valErr.Message
			}
			results[i] = BulkUpsertItemResult{
				Index:  i,
				Status: "error",
				Error:  errMsg,
			}
			failed++
			continue
		}
		status := "updated"
		if created {
			status = "created"
		}
		results[i] = BulkUpsertItemResult{
			Index:  i,
			Status: status,
			ID:     res.ID,
			Memory: &res,
		}
		succeeded++
	}

	return BulkUpsertResult{
		Total:     len(inputs),
		Succeeded: succeeded,
		Failed:    failed,
		Results:   results,
	}, nil
}

// bulkUpsertOneLocked performs a single upsert within an already-locked store.
func (s *Store) bulkUpsertOneLocked(ctx context.Context, in UpsertInput, embeddingJSON sql.NullString, embedded bool) (UpsertResult, bool, error) {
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

	tagsJSONBytes, err := json.Marshal(tagsClean)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("marshal tags: %w", err)
	}
	tagsJSON := string(tagsJSONBytes)
	tagsText := strings.Join(tagsClean, " ")
	now := UTCNowISO()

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

// BulkDeleteMemories deletes up to MaxBulkItems memories by ID.
// Each item is processed independently; a failure on one item does not
// roll back successful deletes.
func (s *Store) BulkDeleteMemories(ctx context.Context, ids []string) (BulkDeleteResult, error) {
	if len(ids) > MaxBulkItems {
		return BulkDeleteResult{}, validationErr(fmt.Sprintf("bulk delete cannot exceed %d items", MaxBulkItems))
	}
	if len(ids) == 0 {
		return BulkDeleteResult{}, validationErr("ids must be a non-empty array")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	results := make([]BulkDeleteItemResult, len(ids))
	deleted := 0
	notFound := 0
	failed := 0

	for i, rawID := range ids {
		memID := strings.TrimSpace(rawID)
		if memID == "" {
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     rawID,
				Status: "error",
				Error:  "id must not be empty",
			}
			failed++
			continue
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "error",
				Error:  err.Error(),
			}
			failed++
			continue
		}

		res, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id = ?", memID)
		if err != nil {
			_ = tx.Rollback()
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "error",
				Error:  err.Error(),
			}
			failed++
			continue
		}

		if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
			_ = tx.Rollback()
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "error",
				Error:  err.Error(),
			}
			failed++
			continue
		}

		affected, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "error",
				Error:  err.Error(),
			}
			failed++
			continue
		}

		if err := tx.Commit(); err != nil {
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "error",
				Error:  err.Error(),
			}
			failed++
			continue
		}

		if affected > 0 {
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "deleted",
			}
			deleted++
		} else {
			results[i] = BulkDeleteItemResult{
				Index:  i,
				ID:     memID,
				Status: "not_found",
			}
			notFound++
		}
	}

	return BulkDeleteResult{
		Total:    len(ids),
		Deleted:  deleted,
		NotFound: notFound,
		Failed:   failed,
		Results:  results,
	}, nil
}
