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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/extract"
	"github.com/0ttr-hq/holt/internal/vector"
	_ "modernc.org/sqlite"
)

const (
	// SchemaVersion identifies the current Holt SQLite schema revision.
	SchemaVersion = 4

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
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
}

// MemoryWithEmbedding pairs a stored Memory with its parsed embedding vector.
type MemoryWithEmbedding struct {
	Memory
	Embedding []float64 `json:"embedding,omitempty"`
}

// UpsertInput contains the fields for creating or updating a memory.
//
// OccurredAt is when the fact became true (RFC3339 or YYYY-MM-DD). Authority is
// system, verified, user, or inferred; empty means user. Supersedes names
// memories in the same bucket and scope that this one replaces, whatever their
// authority; other IDs are ignored.
type UpsertInput struct {
	ID            string
	Bucket        string
	Scope         string
	Title         string
	Content       string
	Tags          []string
	SourceHarness string
	ExpiresAt     *string
	OccurredAt    *string
	Authority     string
	Supersedes    []string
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
	ExpiresAt       *string  `json:"expires_at"`
}

// BatchResult is returned by POST /memories/batch.
type BatchResult struct {
	Count    int      `json:"count"`
	Memories []Memory `json:"memories"`
	Missing  []string `json:"missing"`
}

// ReadOption configures optional behavior on read operations such as GetMemory
// and BatchGetMemories.
type ReadOption func(*readOptions)

type readOptions struct {
	noTrack bool
}

// WithNoTrack disables access_count increments, last_accessed_at updates, and
// access_log recording for a read operation.
func WithNoTrack(noTrack bool) ReadOption {
	return func(o *readOptions) {
		o.noTrack = noTrack
	}
}

func resolveReadOptions(opts []ReadOption) readOptions {
	var cfg readOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

type bucketScope struct {
	bucket string
	scope  string
}

type cachedEmbedding struct {
	id        string
	vec       []float64
	norm      float64
	tags      []string
	updatedAt string
	expiresAt string
}

// Store provides thread-safe SQLite + FTS5 + vector hybrid memory storage.
type Store struct {
	db              *sql.DB
	dbPath          string
	embedder        embed.Embedder
	dedupThreshold  float64
	newID           func() string
	vecCache        map[bucketScope]map[string]cachedEmbedding
	vecCacheByID    map[string]bucketScope
	vecCacheVersion int64
	vecCacheLoaded  bool
	mu              sync.RWMutex
	backfillStop    context.CancelFunc
	backfillDone    chan struct{}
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

	pending, err := s.initSchema()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.startBackfill(pending)
	return s, nil
}

func (s *Store) initSchema() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dbPath != ":memory:" {
		if _, err := s.db.Exec("PRAGMA journal_mode=WAL;"); err != nil {
			return false, fmt.Errorf("enable WAL mode: %w", err)
		}
	}
	pragmas := []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return false, fmt.Errorf("apply pragma %q: %w", p, err)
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
			occurred_at TEXT,
			authority INTEGER NOT NULL DEFAULT 3,
			salience REAL NOT NULL DEFAULT 0,
			superseded_by TEXT,
			derived_version INTEGER NOT NULL DEFAULT 0,
			enriched_at TEXT,
			adjudicated_at TEXT,
			derived_from TEXT,
			derived_hash TEXT,
			derived_at TEXT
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

	for _, stmt := range append(ddl, derivedDDL...) {
		if _, err := s.db.Exec(stmt); err != nil {
			return false, fmt.Errorf("initialize schema: %w", err)
		}
	}

	if err := s.migrateLegacyMemoriesLocked(); err != nil {
		return false, err
	}
	for _, stmt := range memoryColumnIndexes {
		if _, err := s.db.Exec(stmt); err != nil {
			return false, fmt.Errorf("create memories index: %w", err)
		}
	}
	return s.prepareBackfillLocked(context.Background())
}

// migrateLegacyMemoriesLocked adds memories columns missing from tables created
// by earlier versions.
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
			column: "occurred_at",
			stmt:   "ALTER TABLE memories ADD COLUMN occurred_at TEXT",
		},
		{
			column: "authority",
			stmt:   "ALTER TABLE memories ADD COLUMN authority INTEGER NOT NULL DEFAULT 3",
		},
		{
			column: "salience",
			stmt:   "ALTER TABLE memories ADD COLUMN salience REAL NOT NULL DEFAULT 0",
		},
		{
			column: "superseded_by",
			stmt:   "ALTER TABLE memories ADD COLUMN superseded_by TEXT",
		},
		{
			column: "derived_version",
			stmt:   "ALTER TABLE memories ADD COLUMN derived_version INTEGER NOT NULL DEFAULT 0",
		},
		{
			column: "enriched_at",
			stmt:   "ALTER TABLE memories ADD COLUMN enriched_at TEXT",
		},
		{
			column: "derived_from",
			stmt:   "ALTER TABLE memories ADD COLUMN derived_from TEXT",
		},
		{
			column: "derived_hash",
			stmt:   "ALTER TABLE memories ADD COLUMN derived_hash TEXT",
		},
		{
			column: "derived_at",
			stmt:   "ALTER TABLE memories ADD COLUMN derived_at TEXT",
		},
		{
			column: "adjudicated_at",
			stmt:   "ALTER TABLE memories ADD COLUMN adjudicated_at TEXT",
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

// Close stops any running backfill and closes the underlying SQLite database handle.
func (s *Store) Close() error {
	s.stopBackfill()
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

// SetIDFunc sets how new memories without an explicit id get one; nil restores random ids.
// fn runs under the store lock and must return ids no memory has.
func (s *Store) SetIDFunc(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.newID = fn
}

// ReloadVectorCache makes the next vector search reread embeddings, for writes made through DB.
func (s *Store) ReloadVectorCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vecCacheLoaded = false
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

func (s *Store) ensureVectorCache(ctx context.Context) error {
	s.mu.RLock()
	ver, hasVer := s.queryDataVersionLocked(ctx)
	fresh := s.vecCacheLoaded && hasVer && ver == s.vecCacheVersion
	s.mu.RUnlock()
	if fresh {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureVectorCacheLocked(ctx)
}

func (s *Store) ensureVectorCacheLocked(ctx context.Context) error {
	ver, hasVer := s.queryDataVersionLocked(ctx)
	if s.vecCacheLoaded && hasVer && ver == s.vecCacheVersion {
		return nil
	}

	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, bucket, scope, tags_json, updated_at, expires_at, embedding_json
		 FROM memories WHERE embedding_json IS NOT NULL`,
	)
	if err != nil {
		return fmt.Errorf("load vector cache: %w", err)
	}
	defer rows.Close()

	cache := make(map[bucketScope]map[string]cachedEmbedding)
	byID := make(map[string]bucketScope)

	for rows.Next() {
		var (
			id        string
			bucket    string
			scope     string
			tagsJSON  string
			updatedAt string
			expiresAt sql.NullString
			embJSON   sql.NullString
		)
		if err := rows.Scan(&id, &bucket, &scope, &tagsJSON, &updatedAt, &expiresAt, &embJSON); err != nil {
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
		var expStr string
		if expiresAt.Valid {
			expStr = expiresAt.String
		}
		bs := bucketScope{bucket: bucket, scope: scope}
		if cache[bs] == nil {
			cache[bs] = make(map[string]cachedEmbedding)
		}
		cache[bs][id] = cachedEmbedding{
			id:        id,
			vec:       vec,
			norm:      norm,
			tags:      decodeTags(tagsJSON),
			updatedAt: updatedAt,
			expiresAt: expStr,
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

func (s *Store) putVectorCacheLocked(
	id, bucket, scope string,
	vec []float64,
	tags []string,
	updatedAt string,
	expiresAt *string,
) {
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
	tagsCopy := make([]string, len(tags))
	copy(tagsCopy, tags)
	var expStr string
	if expiresAt != nil {
		expStr = *expiresAt
	}
	s.vecCache[bs][id] = cachedEmbedding{
		id:        id,
		vec:       copied,
		norm:      norm,
		tags:      tagsCopy,
		updatedAt: updatedAt,
		expiresAt: expStr,
	}
	s.vecCacheByID[id] = bs
}

func (s *Store) updateVectorCacheMetaLocked(id string, tags []string, updatedAt string, expiresAt *string) {
	if !s.vecCacheLoaded {
		return
	}
	bs, exists := s.vecCacheByID[id]
	if !exists {
		return
	}
	entries := s.vecCache[bs]
	if entries == nil {
		return
	}
	entry, ok := entries[id]
	if !ok {
		return
	}
	tagsCopy := make([]string, len(tags))
	copy(tagsCopy, tags)
	entry.tags = tagsCopy
	entry.updatedAt = updatedAt
	if expiresAt != nil {
		entry.expiresAt = *expiresAt
	} else {
		entry.expiresAt = ""
	}
	entries[id] = entry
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

// findDedupMatchLocked returns the closest unexpired memory above the dedup
// threshold, unless it disagrees with the incoming text on a number or claimed
// value or holds a superseded claim. In that case only an identical text further
// down can match, so a changed or restated value lands in its own row once.
// A memory of another authority matches only an identical text, so a merge
// never moves a statement to another authority.
func (s *Store) findDedupMatchLocked(ctx context.Context, bucket, scope string, vec []float64, title, content string, authority int) (string, error) {
	if s.dedupThreshold <= 0 || len(vec) == 0 {
		return "", nil
	}
	queryNorm := vector.Norm(vec)
	if queryNorm <= 0 {
		return "", nil
	}
	if err := s.ensureVectorCacheLocked(ctx); err != nil {
		return "", err
	}

	type match struct {
		id  string
		sim float64
	}
	var matches []match
	for _, entry := range s.vecCache[bucketScope{bucket: bucket, scope: scope}] {
		if sim := vector.CosineSimilarityWithNorms(vec, queryNorm, entry.vec, entry.norm); sim > s.dedupThreshold {
			matches = append(matches, match{entry.id, sim})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].sim != matches[j].sim {
			return matches[i].sim > matches[j].sim
		}
		return matches[i].id < matches[j].id
	})

	now := UTCNowISO()
	incoming := extract.Claims(title, content)
	identicalOnly := false
	for _, m := range matches {
		var (
			existingTitle, existing string
			existingAuthority       int
			stale                   bool
		)
		err := s.db.QueryRowContext(ctx, `SELECT m.title, m.content, m.authority, m.superseded_by IS NOT NULL
				OR EXISTS (SELECT 1 FROM claims c WHERE c.memory_id = m.id AND c.superseded_by IS NOT NULL)
			FROM memories m WHERE m.id = ?`+expiryFilter(),
			m.id, now).Scan(&existingTitle, &existing, &existingAuthority, &stale)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("query dedup candidate: %w", err)
		}
		if existingAuthority != authority && !strings.EqualFold(existing, content) {
			continue
		}
		if stale || (identicalOnly && !strings.EqualFold(existing, content)) ||
			extract.ValuesConflict(existing, content) ||
			claimsDiffer(incoming, extract.Claims(existingTitle, existing)) {
			identicalOnly = true
			continue
		}
		return m.id, nil
	}
	return "", nil
}

func sameExpiry(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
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

	occurredIn, err := normalizeOccurredAt(in.OccurredAt)
	if err != nil {
		return UpsertResult{}, false, err
	}
	authority, err := parseAuthority(in.Authority)
	if err != nil {
		return UpsertResult{}, false, err
	}

	now := UTCNowISO()

	s.mu.Lock()
	defer s.mu.Unlock()

	memID := explicitID
	deduped := false
	if memID == "" && len(embedVec) > 0 && s.dedupThreshold > 0 {
		if matchID, err := s.findDedupMatchLocked(ctx, in.Bucket, scopeClean, embedVec, titleClean, contentClean, authority); err == nil && matchID != "" {
			memID = matchID
			deduped = true
		}
	}
	if memID == "" && s.newID != nil {
		memID = s.newID()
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
		existingEmbJSON   sql.NullString
		existingOccurred  sql.NullString
		existingAuthority int
		created           bool
	)
	existing, err := loadMemoryTx(ctx, tx, memID)
	if err == nil {
		err = tx.QueryRowContext(
			ctx,
			"SELECT embedding_json, occurred_at, authority FROM memories WHERE id = ?",
			memID,
		).Scan(&existingEmbJSON, &existingOccurred, &existingAuthority)
	}
	switch {
	case errors.Is(err, ErrNotFound):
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
	finalOccurred := occurredIn
	logAction := "upsert"

	if !created && deduped {
		logAction = "dedup_merge"
		finalTags = mergeTags(existing.Tags, tagsClean)
		if harnessClean == "unknown" && existing.SourceHarness != "" {
			finalHarness = existing.SourceHarness
		}
		incomingExpiry := expiresAtOut
		if expiresAtOut == nil || existing.ExpiresAt == nil {
			expiresAtOut, expiresAtSQL = nil, sql.NullString{}
		} else if *existing.ExpiresAt > *expiresAtOut {
			expiresAtOut, expiresAtSQL = existing.ExpiresAt, nullable(*existing.ExpiresAt)
		}
		finalOccurred = max(finalOccurred, existingOccurred.String)
		sameText := strings.EqualFold(existing.Content, contentClean)
		if sameText {
			authority = max(authority, existingAuthority)
		}
		loser := existing
		if sameText ||
			strings.Contains(existing.Content, contentClean) ||
			utf8.RuneCountInString(strings.TrimSpace(existing.Content)) > utf8.RuneCountInString(contentClean) {
			finalContent = existing.Content
			if existing.Title != "" {
				finalTitle = existing.Title
			}
			if !sameText {
				authority = existingAuthority
			}
			loser = Memory{
				ID: memID, Bucket: in.Bucket, Scope: scopeClean, Title: titleClean, Content: contentClean,
				Tags: tagsClean, SourceHarness: harnessClean, OccurrenceCount: 1,
				CreatedAt: now, UpdatedAt: now, ExpiresAt: incomingExpiry,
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
		if loser.Title != finalTitle || loser.Content != finalContent {
			if err := archiveTx(ctx, tx, loser, ReasonDedupMerge, memID); err != nil {
				return UpsertResult{}, false, err
			}
		}
	}

	textChanged := !created && (existing.Title != finalTitle || existing.Content != finalContent)
	if !created && !deduped {
		if !textChanged && strings.TrimSpace(in.Authority) == "" {
			authority = existingAuthority
		}
		if finalOccurred == "" {
			finalOccurred = existingOccurred.String
		}
		if textChanged || !slices.Equal(existing.Tags, finalTags) || !sameExpiry(existing.ExpiresAt, expiresAtOut) {
			if err := archiveTx(ctx, tx, existing, ReasonOverwrite, ""); err != nil {
				return UpsertResult{}, false, err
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
				occurred_at, authority
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?, ?, ?, ?)`,
			memID, in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, createdAt, now, expiresAtSQL,
			nullable(finalOccurred), authority,
		)
	} else {
		createdAt = existing.CreatedAt
		occurrenceCount = existing.OccurrenceCount + 1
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
				updated_at = ?,
				expires_at = ?,
				occurred_at = ?,
				authority = ?,
				enriched_at = CASE WHEN ? THEN NULL ELSE enriched_at END
			WHERE id = ?`,
			in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, now, expiresAtSQL,
			nullable(finalOccurred), authority, textChanged, memID,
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

	// New statements in an updated memory date from this write, not from the row's creation.
	validFrom := validTime(finalOccurred, createdAt)
	if textChanged && occurredIn == "" {
		validFrom = now
	}
	if err := s.deriveWriteTx(ctx, tx, deriveInput{
		id: memID, bucket: in.Bucket, scope: scopeClean, title: finalTitle, content: finalContent,
		tags: finalTags, authority: authority, validFrom: validFrom, keepPrior: occurredIn == "",
		textChanged: textChanged, moved: !created && (existing.Bucket != in.Bucket || existing.Scope != scopeClean),
	}, in.Supersedes, nil); err != nil {
		return UpsertResult{}, false, err
	}

	if err := logAccessTx(ctx, tx, memID, logAction, "", finalHarness, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return UpsertResult{}, false, fmt.Errorf("commit upsert tx: %w", err)
	}

	s.putVectorCacheLocked(memID, in.Bucket, scopeClean, finalVec, finalTags, now, expiresAtOut)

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
		ExpiresAt:       expiresAtOut,
	}, created, nil
}

// GetMemory fetches a single memory by ID and records a "get" access unless
// WithNoTrack(true) is passed.
func (s *Store) GetMemory(ctx context.Context, id, caller string, opts ...ReadOption) (Memory, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, ErrNotFound
	}
	cfg := resolveReadOptions(opts)
	now := UTCNowISO()

	if cfg.noTrack {
		s.mu.RLock()
		defer s.mu.RUnlock()

		mem, err := scanMemoryRow(s.db.QueryRowContext(
			ctx,
			`SELECT id, bucket, scope, title, content, tags_json, source_harness,
			        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
			 FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
			memID, now,
		))
		if errors.Is(err, sql.ErrNoRows) {
			return Memory{}, ErrNotFound
		}
		if err != nil {
			return Memory{}, fmt.Errorf("query memory %q: %w", memID, err)
		}
		return mem, nil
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
		        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
		 FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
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

// BatchGetMemories fetches up to MaxBatchIDs memories by ID and records "get"
// accesses unless WithNoTrack(true) is passed.
func (s *Store) BatchGetMemories(ctx context.Context, ids []string, caller string, opts ...ReadOption) (BatchResult, error) {
	if len(ids) > MaxBatchIDs {
		return BatchResult{}, validationErr(fmt.Sprintf("ids cannot exceed %d items", MaxBatchIDs))
	}
	cfg := resolveReadOptions(opts)
	now := UTCNowISO()

	if cfg.noTrack {
		s.mu.RLock()
		defer s.mu.RUnlock()

		memories := make([]Memory, 0, len(ids))
		missing := make([]string, 0)
		seen := make(map[string]bool, len(ids))

		for _, rawID := range ids {
			memID := strings.TrimSpace(rawID)
			if memID == "" || seen[memID] {
				continue
			}
			seen[memID] = true

			mem, err := scanMemoryRow(s.db.QueryRowContext(
				ctx,
				`SELECT id, bucket, scope, title, content, tags_json, source_harness,
				        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
				 FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
				memID, now,
			))
			if errors.Is(err, sql.ErrNoRows) {
				missing = append(missing, memID)
				continue
			}
			if err != nil {
				return BatchResult{}, fmt.Errorf("query memory %q: %w", memID, err)
			}
			memories = append(memories, mem)
		}

		return BatchResult{
			Count:    len(memories),
			Memories: memories,
			Missing:  missing,
		}, nil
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
			        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
			 FROM memories WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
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

// DeleteMemory permanently deletes a memory with its index entries, derived
// rows, and archived revisions, including revisions of other memories that
// were merged into or replaced by it. Facts it had superseded become current
// again. It also purges the revisions of a memory that was already archived,
// and reports whether it removed a live row or any revision.
func (s *Store) DeleteMemory(ctx context.Context, id string) (bool, error) {
	_, deleted, err := s.DeleteMemoryReturning(ctx, id)
	return deleted, err
}

// DeleteMemoryReturning deletes a memory and returns its metadata before
// deletion. For a memory that only exists in revisions, the metadata comes
// from its newest revision.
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
		        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
		 FROM memories WHERE id = ?`,
		memID,
	))
	live := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		mem, err = lastRevisionTx(ctx, tx, memID)
	}
	if err != nil {
		return Memory{}, false, fmt.Errorf("query memory before delete: %w", err)
	}

	removed, err := deleteRevisionsTx(ctx, tx, memID)
	if err != nil {
		return Memory{}, false, err
	}
	if !live {
		if err := tx.Commit(); err != nil {
			return Memory{}, false, fmt.Errorf("commit delete tx: %w", err)
		}
		return mem, removed, nil
	}

	slots, refresh := make(slotSet), make(idSet)
	if err := removeDerivedTx(ctx, tx, memID, slots, refresh); err != nil {
		return Memory{}, false, err
	}
	if err := removeMemoryRowTx(ctx, tx, memID); err != nil {
		return Memory{}, false, err
	}
	guarded(ctx, tx, "delete", memID, func() error { return settleTx(ctx, tx, slots, refresh) })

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
	return s.consolidate(ctx, id, title, content, tags, occurrenceCount, accessCount, lastAccessedAt, nil, ReasonRewrite)
}

func (s *Store) consolidate(
	ctx context.Context,
	id, title, content string,
	tags []string,
	occurrenceCount, accessCount int,
	lastAccessedAt *string,
	absorbedIDs []string,
	reason string,
) (Memory, error) {
	if err := validateReason(reason); err != nil {
		return Memory{}, err
	}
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
		        occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at
		 FROM memories WHERE id = ?`,
		memID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory for consolidation: %w", err)
	}

	absorbed := make(idSet)
	for _, raw := range absorbedIDs {
		if other := strings.TrimSpace(raw); other != "" && other != memID {
			absorbed.add(other)
		}
	}
	edges, err := edgesTouchingTx(ctx, tx, absorbed.sorted())
	if err != nil {
		return Memory{}, err
	}
	textChanged := mem.Title != titleClean || mem.Content != contentClean
	if textChanged {
		if err := archiveTx(ctx, tx, mem, reason, ""); err != nil {
			return Memory{}, err
		}
	}
	prior := make(map[claimValue]string)
	slots, refresh := make(slotSet), make(idSet)
	if err := absorbTx(ctx, tx, mem, absorbed.sorted(), reason, prior, slots, refresh); err != nil {
		return Memory{}, err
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

	derived, err := loadDeriveInputTx(ctx, tx, memID)
	if err != nil {
		return Memory{}, err
	}
	derived.prior, derived.textChanged = prior, textChanged
	if err := s.deriveWriteTx(ctx, tx, derived, nil, redirectEdges(edges, absorbed, memID)); err != nil {
		return Memory{}, err
	}
	guarded(ctx, tx, "absorb", memID, func() error { return settleTx(ctx, tx, slots, refresh) })
	if textChanged {
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET enriched_at = NULL WHERE id = ?", memID); err != nil {
			return Memory{}, fmt.Errorf("reset enriched_at: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit consolidated update tx: %w", err)
	}
	for id := range absorbed {
		s.deleteVectorCacheLocked(id)
	}

	if hasNewEmb {
		s.putVectorCacheLocked(memID, mem.Bucket, mem.Scope, newVec, tagsClean, now, mem.ExpiresAt)
	} else {
		s.updateVectorCacheMetaLocked(memID, tagsClean, now, mem.ExpiresAt)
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
// It also removes their FTS entries, access_log rows, derived rows, and revisions.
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

	// Delete FTS entries, access logs, derived rows, and memories
	slots, refresh := make(slotSet), make(idSet)
	for _, id := range ids {
		if err := removeDerivedTx(ctx, tx, id, slots, refresh); err != nil {
			return 0, err
		}
		if _, err := deleteRevisionsTx(ctx, tx, id); err != nil {
			return 0, err
		}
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
	guarded(ctx, tx, "expire", "", func() error { return settleTx(ctx, tx, slots, refresh) })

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

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMemoryRow(scanner rowScanner) (Memory, error) {
	var (
		m              Memory
		tagsJSON       string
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
	if lastAccessedAt.Valid && lastAccessedAt.String != "" {
		val := lastAccessedAt.String
		m.LastAccessedAt = &val
	}
	if expiresAt.Valid && expiresAt.String != "" {
		val := expiresAt.String
		m.ExpiresAt = &val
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
