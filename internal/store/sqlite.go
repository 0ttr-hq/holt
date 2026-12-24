package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	SchemaVersion = 3

	// MaxBatchIDs is the maximum number of memory IDs accepted by BatchGet.
	MaxBatchIDs = 100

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

// IsValidKind reports whether kind is one of the allowed memory kinds.
func IsValidKind(kind string) bool {
	return kind == "world" || kind == "experience" || kind == "observation"
}

// IsValidEvidenceRelation reports whether relation is a valid memory_evidence edge type.
func IsValidEvidenceRelation(relation string) bool {
	switch relation {
	case "supports", "contradicts", "merged_from", "derived_from":
		return true
	default:
		return false
	}
}

// UTCNowISO returns the current UTC timestamp in RFC3339 format (YYYY-MM-DDTHH:MM:SSZ).
func UTCNowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func expiryFilter() string {
	return " AND (m.expires_at IS NULL OR m.expires_at > ?)"
}

func normalizeExpiresAt(raw string) (string, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", validationErr("expires_at must be an RFC3339 timestamp")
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
	Kind            string   `json:"kind,omitempty"`
	OccurredStart   *string  `json:"occurred_start,omitempty"`
	OccurredEnd     *string  `json:"occurred_end,omitempty"`
	SupersededBy    *string  `json:"superseded_by,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
}

// EvidenceEdge describes a directed provenance or contradiction link between memories.
type EvidenceEdge struct {
	TargetID  string `json:"target_id"`
	SourceID  string `json:"source_id"`
	Relation  string `json:"relation"`
	CreatedAt string `json:"created_at"`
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
	ExpiresAt     *string
	Kind          string
	OccurredStart string
	OccurredEnd   string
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
	Kind            string   `json:"kind,omitempty"`
	OccurredStart   *string  `json:"occurred_start,omitempty"`
	OccurredEnd     *string  `json:"occurred_end,omitempty"`
	SupersededBy    *string  `json:"superseded_by,omitempty"`
	Embedded        bool     `json:"embedded"`
	Deduplicated    bool     `json:"deduplicated,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
}

// BatchResult is returned by POST /memories/batch.
type BatchResult struct {
	Count    int      `json:"count"`
	Memories []Memory `json:"memories"`
	Missing  []string `json:"missing"`
}

type bucketScope struct {
	bucket string
	scope  string
}

type cachedEmbedding struct {
	id         string
	vec        []float64
	norm       float64
	superseded bool
	expiresAt  string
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
	now             func() time.Time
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
		now:            func() time.Time { return time.Now().UTC() },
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
			updated_at TEXT NOT NULL,
			expires_at TEXT,
			kind TEXT NOT NULL DEFAULT 'world' CHECK (kind IN ('world', 'experience', 'observation')),
			occurred_start TEXT,
			occurred_end TEXT,
			superseded_by TEXT REFERENCES memories(id) ON DELETE SET NULL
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
		`CREATE TABLE IF NOT EXISTS entities (
			id TEXT PRIMARY KEY,
			bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
			canonical_name TEXT NOT NULL,
			entity_type TEXT NOT NULL DEFAULT 'unknown',
			created_at TEXT NOT NULL,
			UNIQUE(bucket, canonical_name)
		)`,
		`CREATE TABLE IF NOT EXISTS memory_entities (
			memory_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
			entity_id TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
			role TEXT NOT NULL DEFAULT 'mention',
			PRIMARY KEY (memory_id, entity_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entities_entity ON memory_entities(entity_id, memory_id)`,
		`CREATE TABLE IF NOT EXISTS memory_evidence (
			target_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
			source_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
			relation TEXT NOT NULL CHECK (relation IN ('supports', 'contradicts', 'merged_from', 'derived_from')),
			created_at TEXT NOT NULL,
			PRIMARY KEY (target_id, source_id, relation)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_evidence_source ON memory_evidence(source_id)`,
	}

	for _, stmt := range ddl {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("initialize schema: %w", err)
		}
	}

	if err := s.migrateLegacyMemoriesLocked(); err != nil {
		return err
	}

	postMigrationIndexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_memories_expires_at ON memories(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(bucket, scope, kind, superseded_by)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_occurred ON memories(occurred_start, occurred_end)`,
	}
	for _, stmt := range postMigrationIndexes {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("initialize v3 index: %w", err)
		}
	}
	return nil
}

// migrateLegacyMemoriesLocked upgrades tables created by earlier Holt releases
// (v1/v2) in place without data loss.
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
			column: "expires_at",
			stmt:   "ALTER TABLE memories ADD COLUMN expires_at TEXT",
		},
		{
			column: "kind",
			stmt:   "ALTER TABLE memories ADD COLUMN kind TEXT NOT NULL DEFAULT 'world' CHECK (kind IN ('world', 'experience', 'observation'))",
		},
		{
			column: "occurred_start",
			stmt:   "ALTER TABLE memories ADD COLUMN occurred_start TEXT",
		},
		{
			column: "occurred_end",
			stmt:   "ALTER TABLE memories ADD COLUMN occurred_end TEXT",
		},
		{
			column: "superseded_by",
			stmt:   "ALTER TABLE memories ADD COLUMN superseded_by TEXT REFERENCES memories(id) ON DELETE SET NULL",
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

// SetNowFunc overrides the store's clock for deterministic temporal query testing.
func (s *Store) SetNowFunc(fn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn != nil {
		s.now = fn
	} else {
		s.now = func() time.Time { return time.Now().UTC() }
	}
}

func (s *Store) nowUTC() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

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
		"SELECT id, bucket, scope, embedding_json, superseded_by, expires_at FROM memories WHERE embedding_json IS NOT NULL",
	)
	if err != nil {
		return fmt.Errorf("load vector cache: %w", err)
	}
	defer rows.Close()

	cache := make(map[bucketScope]map[string]cachedEmbedding)
	byID := make(map[string]bucketScope)

	for rows.Next() {
		var (
			id           string
			bucket       string
			scope        string
			embJSON      sql.NullString
			supersededBy sql.NullString
			expiresAt    sql.NullString
		)
		if err := rows.Scan(&id, &bucket, &scope, &embJSON, &supersededBy, &expiresAt); err != nil {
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
		cache[bs][id] = cachedEmbedding{
			id:         id,
			vec:        vec,
			norm:       norm,
			superseded: supersededBy.Valid && supersededBy.String != "",
			expiresAt:  expiresAt.String,
		}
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

func (s *Store) putVectorCacheLocked(id, bucket, scope string, vec []float64, superseded bool, expiresAt string) {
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
	s.vecCache[bs][id] = cachedEmbedding{
		id:         id,
		vec:        copied,
		norm:       norm,
		superseded: superseded,
		expiresAt:  expiresAt,
	}
	s.vecCacheByID[id] = bs
}

func (s *Store) markVectorCacheSupersededLocked(id string, superseded bool) {
	if !s.vecCacheLoaded {
		return
	}
	if bs, exists := s.vecCacheByID[id]; exists {
		if m := s.vecCache[bs]; m != nil {
			if entry, ok := m[id]; ok {
				entry.superseded = superseded
				m[id] = entry
			}
		}
	}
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
		if entry.superseded {
			continue
		}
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

// Count returns the total number of active (non-expired) stored memories.
func (s *Store) Count(ctx context.Context) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var cnt int
	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories WHERE (expires_at IS NULL OR expires_at > ?)",
		UTCNowISO(),
	).Scan(&cnt); err != nil {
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

	kindClean := strings.TrimSpace(in.Kind)
	if kindClean != "" && !IsValidKind(kindClean) {
		return UpsertResult{}, false, validationErr("kind must be 'world', 'experience', or 'observation'")
	}

	var (
		occurredStartNull sql.NullString
		occurredEndNull   sql.NullString
		occurredStartT    time.Time
		occurredEndT      time.Time
	)
	if strings.TrimSpace(in.OccurredStart) != "" {
		t, norm, err := NormalizeTimestamp(in.OccurredStart, false)
		if err != nil {
			return UpsertResult{}, false, validationErr("occurred_start must be RFC3339 or YYYY-MM-DD")
		}
		occurredStartT = t
		occurredStartNull = sql.NullString{String: norm, Valid: true}
	}
	if strings.TrimSpace(in.OccurredEnd) != "" {
		t, norm, err := NormalizeTimestamp(in.OccurredEnd, false)
		if err != nil {
			return UpsertResult{}, false, validationErr("occurred_end must be RFC3339 or YYYY-MM-DD")
		}
		occurredEndT = t
		occurredEndNull = sql.NullString{String: norm, Valid: true}
	}
	if occurredStartNull.Valid && occurredEndNull.Valid && occurredEndT.Before(occurredStartT) {
		return UpsertResult{}, false, validationErr("occurred_end must not be earlier than occurred_start")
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

	var (
		expiresAtSQL sql.NullString
		expiresAtOut *string
	)
	if in.ExpiresAt != nil {
		if trimmed := strings.TrimSpace(*in.ExpiresAt); trimmed != "" {
			normalized, err := normalizeExpiresAt(trimmed)
			if err != nil {
				return UpsertResult{}, false, err
			}
			expiresAtSQL = sql.NullString{String: normalized, Valid: true}
			expiresAtOut = &normalized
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
		existingTitle         string
		existingContent       string
		existingTagsJSON      string
		existingHarness       string
		existingEmbJSON       sql.NullString
		existingCreatedAt     string
		existingOcc           int
		existingKind          string
		existingOccurredStart sql.NullString
		existingOccurredEnd   sql.NullString
		existingSupersededBy  sql.NullString
		created               bool
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT title, content, tags_json, source_harness, embedding_json,
		        created_at, occurrence_count, kind, occurred_start, occurred_end, superseded_by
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
		&existingKind,
		&existingOccurredStart,
		&existingOccurredEnd,
		&existingSupersededBy,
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
	finalKind := kindClean
	finalOccurredStart := occurredStartNull
	finalOccurredEnd := occurredEndNull
	logAction := "upsert"

	if created {
		if finalKind == "" {
			finalKind = "world"
		}
	} else {
		if finalKind == "" {
			if existingKind != "" {
				finalKind = existingKind
			} else {
				finalKind = "world"
			}
		}
		if !finalOccurredStart.Valid && existingOccurredStart.Valid {
			finalOccurredStart = existingOccurredStart
		}
		if !finalOccurredEnd.Valid && existingOccurredEnd.Valid {
			finalOccurredEnd = existingOccurredEnd
		}
	}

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
				access_count, last_accessed_at, created_at, updated_at, expires_at,
				kind, occurred_start, occurred_end, superseded_by
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?, ?, ?, ?, ?, NULL)`,
			memID, in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, createdAt, now, expiresAtSQL,
			finalKind, finalOccurredStart, finalOccurredEnd,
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
				kind = ?,
				occurred_start = ?,
				occurred_end = ?,
				occurrence_count = occurrence_count + 1,
				updated_at = ?,
				expires_at = ?
			WHERE id = ?`,
			in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, finalKind, finalOccurredStart, finalOccurredEnd, now, expiresAtSQL, memID,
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

	if err := linkMemoryEntitiesTx(ctx, tx, memID, in.Bucket, finalTitle, finalContent, finalTags, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := logAccessTx(ctx, tx, memID, logAction, "", finalHarness, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return UpsertResult{}, false, fmt.Errorf("commit upsert tx: %w", err)
	}

	isSuperseded := !created && existingSupersededBy.Valid && existingSupersededBy.String != ""
	s.putVectorCacheLocked(memID, in.Bucket, scopeClean, finalVec, isSuperseded, expiresAtSQL.String)

	res := UpsertResult{
		ID:              memID,
		Bucket:          in.Bucket,
		Scope:           scopeClean,
		Title:           finalTitle,
		Content:         finalContent,
		Tags:            finalTags,
		SourceHarness:   finalHarness,
		Kind:            finalKind,
		Embedded:        finalEmbedded,
		Deduplicated:    deduped,
		OccurrenceCount: occurrenceCount,
		CreatedAt:       createdAt,
		UpdatedAt:       now,
		ExpiresAt:       expiresAtOut,
	}
	if finalOccurredStart.Valid && finalOccurredStart.String != "" {
		v := finalOccurredStart.String
		res.OccurredStart = &v
	}
	if finalOccurredEnd.Valid && finalOccurredEnd.String != "" {
		v := finalOccurredEnd.String
		res.OccurredEnd = &v
	}
	if isSuperseded {
		v := existingSupersededBy.String
		res.SupersededBy = &v
	}
	return res, created, nil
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

	now := UTCNowISO()
	mem, err := scanMemoryRow(tx.QueryRowContext(
		ctx,
		`SELECT `+memorySelectCols+` FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
		memID, now,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory %q: %w", memID, err)
	}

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
			`SELECT `+memorySelectCols+` FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
			memID, now,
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
		`SELECT `+memorySelectCols+` FROM memories WHERE id = ?`,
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

// SupersedeMemory marks oldID as superseded by winnerID and marks it inactive
// in the vector cache so default search and dedup skip it.
func (s *Store) SupersedeMemory(ctx context.Context, oldID, winnerID string) error {
	oldClean := strings.TrimSpace(oldID)
	winClean := strings.TrimSpace(winnerID)
	if oldClean == "" || winClean == "" {
		return validationErr("oldID and winnerID must be non-empty")
	}
	if oldClean == winClean {
		return validationErr("memory cannot supersede itself")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", winClean).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("verify winner memory %q: %w", winClean, err)
	}

	res, err := s.db.ExecContext(
		ctx,
		"UPDATE memories SET superseded_by = ? WHERE id = ?",
		winClean, oldClean,
	)
	if err != nil {
		return fmt.Errorf("supersede memory %q: %w", oldClean, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check supersede rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}

	s.markVectorCacheSupersededLocked(oldClean, true)
	return nil
}

// AddEvidence records a directed provenance or contradiction edge in memory_evidence.
func (s *Store) AddEvidence(ctx context.Context, targetID, sourceID, relation string) error {
	targetClean := strings.TrimSpace(targetID)
	sourceClean := strings.TrimSpace(sourceID)
	relClean := strings.TrimSpace(relation)
	if targetClean == "" || sourceClean == "" {
		return validationErr("targetID and sourceID must be non-empty")
	}
	if !IsValidEvidenceRelation(relClean) {
		return validationErr("relation must be 'supports', 'contradicts', 'merged_from', or 'derived_from'")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", targetClean).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("verify target memory %q: %w", targetClean, err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", sourceClean).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("verify source memory %q: %w", sourceClean, err)
	}

	if _, err := s.db.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO memory_evidence (target_id, source_id, relation, created_at)
		 VALUES (?, ?, ?, ?)`,
		targetClean, sourceClean, relClean, UTCNowISO(),
	); err != nil {
		return fmt.Errorf("insert memory_evidence: %w", err)
	}
	return nil
}

// GetEvidence returns all memory_evidence edges where target_id or source_id matches memoryID.
func (s *Store) GetEvidence(ctx context.Context, memoryID string) ([]EvidenceEdge, error) {
	memID := strings.TrimSpace(memoryID)
	if memID == "" {
		return nil, ErrNotFound
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", memID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check memory %q: %w", memID, err)
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT target_id, source_id, relation, created_at
		 FROM memory_evidence
		 WHERE target_id = ? OR source_id = ?
		 ORDER BY created_at DESC, target_id ASC, source_id ASC, relation ASC`,
		memID, memID,
	)
	if err != nil {
		return nil, fmt.Errorf("query memory evidence: %w", err)
	}
	defer rows.Close()

	edges := make([]EvidenceEdge, 0)
	for rows.Next() {
		var e EvidenceEdge
		if err := rows.Scan(&e.TargetID, &e.SourceID, &e.Relation, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan evidence edge: %w", err)
		}
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate evidence edges: %w", err)
	}
	return edges, nil
}

// GetMemoryEntities returns all entities linked to memoryID.
func (s *Store) GetMemoryEntities(ctx context.Context, memoryID string) ([]EntityRef, error) {
	memID := strings.TrimSpace(memoryID)
	if memID == "" {
		return nil, ErrNotFound
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", memID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check memory %q: %w", memID, err)
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT e.id, e.canonical_name, e.entity_type, me.role
		 FROM memory_entities me
		 JOIN entities e ON e.id = me.entity_id
		 WHERE me.memory_id = ?
		 ORDER BY e.entity_type ASC, e.canonical_name ASC`,
		memID,
	)
	if err != nil {
		return nil, fmt.Errorf("query memory entities: %w", err)
	}
	defer rows.Close()

	entities := make([]EntityRef, 0)
	for rows.Next() {
		var ref EntityRef
		if err := rows.Scan(&ref.ID, &ref.CanonicalName, &ref.EntityType, &ref.Role); err != nil {
			return nil, fmt.Errorf("scan memory entity: %w", err)
		}
		entities = append(entities, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory entities: %w", err)
	}
	return entities, nil
}

// SetMemoryKind updates the kind column of an existing memory.
func (s *Store) SetMemoryKind(ctx context.Context, id, kind string) error {
	memID := strings.TrimSpace(id)
	kindClean := strings.TrimSpace(kind)
	if memID == "" {
		return ErrNotFound
	}
	if !IsValidKind(kindClean) {
		return validationErr("kind must be 'world', 'experience', or 'observation'")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(ctx, "UPDATE memories SET kind = ? WHERE id = ?", kindClean, memID)
	if err != nil {
		return fmt.Errorf("set memory kind: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check set kind rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListMemoriesWithEmbeddings returns all active (non-superseded) stored memories
// (optionally filtered by bucket) along with their parsed embedding vectors.
func (s *Store) ListMemoriesWithEmbeddings(ctx context.Context, bucket string) ([]MemoryWithEmbedding, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}

	query := `SELECT ` + memorySelectCols + `, embedding_json
	          FROM memories
	          WHERE superseded_by IS NULL`
	var args []any
	if bucket != "" {
		query += " AND bucket = ?"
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
			occurredStart  sql.NullString
			occurredEnd    sql.NullString
			supersededBy   sql.NullString
			lastAccessedAt sql.NullString
			expiresAt      sql.NullString
			embJSON        sql.NullString
		)
		if err := rows.Scan(
			&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
			&m.SourceHarness, &m.Kind, &occurredStart, &occurredEnd, &supersededBy,
			&m.OccurrenceCount, &m.AccessCount, &lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &embJSON,
		); err != nil {
			return nil, fmt.Errorf("scan memory with embedding: %w", err)
		}
		m.Tags = decodeTags(tagsJSON)
		applyNullStrings(&m, occurredStart, occurredEnd, supersededBy, lastAccessedAt, expiresAt)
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
		`SELECT `+memorySelectCols+` FROM memories WHERE id = ?`,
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

	if err := linkMemoryEntitiesTx(ctx, tx, memID, mem.Bucket, titleClean, contentClean, tagsClean, now); err != nil {
		return Memory{}, err
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit consolidated update tx: %w", err)
	}

	if hasNewEmb {
		isSuperseded := mem.SupersededBy != nil && *mem.SupersededBy != ""
		exp := ""
		if mem.ExpiresAt != nil {
			exp = *mem.ExpiresAt
		}
		s.putVectorCacheLocked(memID, mem.Bucket, mem.Scope, newVec, isSuperseded, exp)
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

// DeleteExpired removes all memories whose expires_at is in the past.
// It also removes their FTS entries and access_log rows.
func (s *Store) DeleteExpired(ctx context.Context) (int64, error) {
	now := UTCNowISO()

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin cleanup tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Get IDs of expired memories for FTS cleanup
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM memories WHERE expires_at IS NOT NULL AND expires_at <= ?", now)
	if err != nil {
		return 0, fmt.Errorf("query expired memories: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan expired id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate expired ids: %w", err)
	}
	_ = rows.Close()

	if len(ids) == 0 {
		_ = tx.Rollback()
		return 0, nil
	}

	// Delete FTS entries, access logs, and memories
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", id); err != nil {
			return 0, fmt.Errorf("delete expired fts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM access_log WHERE memory_id = ?", id); err != nil {
			return 0, fmt.Errorf("delete expired access log: %w", err)
		}
	}

	res, err := tx.ExecContext(ctx,
		"DELETE FROM memories WHERE expires_at IS NOT NULL AND expires_at <= ?", now)
	if err != nil {
		return 0, fmt.Errorf("delete expired memories: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("check expired rows affected: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit cleanup tx: %w", err)
	}
	for _, id := range ids {
		s.deleteVectorCacheLocked(id)
	}
	return affected, nil
}

// StartCleanup starts a background goroutine that calls DeleteExpired every interval.
// It stops when ctx is cancelled. Returns immediately.
func (s *Store) StartCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				deleted, err := s.DeleteExpired(ctx)
				if err != nil {
					if logger != nil {
						logger.Error("cleanup expired memories", "err", err)
					}
				} else if deleted > 0 {
					if logger != nil {
						logger.Info("cleaned up expired memories", "deleted", deleted)
					}
				}
			}
		}
	}()
}

const (
	memorySelectCols = `id, bucket, scope, title, content, tags_json, source_harness,
		kind, occurred_start, occurred_end, superseded_by,
		occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at`

	memorySelectColsAliased = `m.id, m.bucket, m.scope, m.title, m.content, m.tags_json, m.source_harness,
		m.kind, m.occurred_start, m.occurred_end, m.superseded_by,
		m.occurrence_count, m.access_count, m.last_accessed_at, m.created_at, m.updated_at, m.expires_at`
)

type rowScanner interface {
	Scan(dest ...any) error
}

func applyNullStrings(m *Memory, occurredStart, occurredEnd, supersededBy, lastAccessedAt, expiresAt sql.NullString) {
	if occurredStart.Valid && occurredStart.String != "" {
		val := occurredStart.String
		m.OccurredStart = &val
	}
	if occurredEnd.Valid && occurredEnd.String != "" {
		val := occurredEnd.String
		m.OccurredEnd = &val
	}
	if supersededBy.Valid && supersededBy.String != "" {
		val := supersededBy.String
		m.SupersededBy = &val
	}
	if lastAccessedAt.Valid && lastAccessedAt.String != "" {
		val := lastAccessedAt.String
		m.LastAccessedAt = &val
	}
	if expiresAt.Valid && expiresAt.String != "" {
		val := expiresAt.String
		m.ExpiresAt = &val
	}
}

func scanMemoryRow(scanner rowScanner) (Memory, error) {
	var (
		m              Memory
		tagsJSON       string
		occurredStart  sql.NullString
		occurredEnd    sql.NullString
		supersededBy   sql.NullString
		lastAccessedAt sql.NullString
		expiresAt      sql.NullString
	)
	err := scanner.Scan(
		&m.ID,
		&m.Bucket,
		&m.Scope,
		&m.Title,
		&m.Content,
		&tagsJSON,
		&m.SourceHarness,
		&m.Kind,
		&occurredStart,
		&occurredEnd,
		&supersededBy,
		&m.OccurrenceCount,
		&m.AccessCount,
		&lastAccessedAt,
		&m.CreatedAt,
		&m.UpdatedAt,
		&expiresAt,
	)
	if err != nil {
		return Memory{}, err
	}
	m.Tags = decodeTags(tagsJSON)
	applyNullStrings(&m, occurredStart, occurredEnd, supersededBy, lastAccessedAt, expiresAt)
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
