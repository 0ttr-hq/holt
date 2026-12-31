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
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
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
	SchemaVersion = 9

	// TierWorldFact is the durable memory tier (no automatic decay by default).
	TierWorldFact = "world-fact"

	// TierOperational is the operational memory tier (30-day decay half-life).
	TierOperational = "operational"

	// TierEphemeral is the ephemeral memory tier (7-day decay half-life).
	TierEphemeral = "ephemeral"

	// DefaultTier is the default memory tier assigned when omitted on write.
	DefaultTier = TierWorldFact

	// DefaultArchiveInactiveDays is the default inactivity window in days before
	// memories are soft-archived.
	DefaultArchiveInactiveDays = 90

	// DefaultCorrectionLockDays is the default protection window for recently corrected memories.
	DefaultCorrectionLockDays = 7

	// DefaultCorrectionLockDuration is the default duration of a correction lock.
	DefaultCorrectionLockDuration = DefaultCorrectionLockDays * 24 * time.Hour

	// MaxBatchIDs is the maximum number of memory IDs accepted by BatchGet.
	MaxBatchIDs = 100

	// DefaultDedupThreshold is the cosine similarity threshold above which
	// passive deduplication triggers on write.
	DefaultDedupThreshold = 0.92

	// DedupModeMerge merges near-duplicate writes into the matched memory.
	DedupModeMerge = "merge"

	// DedupModeLink creates a new memory linked via related_id to the matched memory.
	DedupModeLink = "link"

	// DefaultDedupMode is the default deduplication mode when cosine similarity
	// exceeds the configured threshold.
	DefaultDedupMode = DedupModeMerge

	// DefaultRRFK is the default smoothing constant k for Reciprocal Rank Fusion.
	DefaultRRFK = 60

	// DefaultRecencyHalfLifeDays disables temporal recency weighting by default.
	DefaultRecencyHalfLifeDays = 0.0

	// DefaultDownrankWeight is the default multiplicative score penalty per
	// downrank for a domain-scoped query (must be strictly between 0 and 1).
	DefaultDownrankWeight = 0.25

	// DefaultBusyTimeoutMS is the default SQLite busy_timeout in milliseconds.
	DefaultBusyTimeoutMS = 5000

	defaultReadPoolMaxConns = 8

	memoryCols        = "id, bucket, scope, title, content, tags_json, source_harness, occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at, mentions, source_ref, author_profile, verified_at, related_id, tier, valid_at, invalid_at, archived_at, pinned, locked_until"
	memoryColsAliased = "m.id, m.bucket, m.scope, m.title, m.content, m.tags_json, m.source_harness, m.occurrence_count, m.access_count, m.last_accessed_at, m.created_at, m.updated_at, m.expires_at, m.mentions, m.source_ref, m.author_profile, m.verified_at, m.related_id, m.tier, m.valid_at, m.invalid_at, m.archived_at, m.pinned, m.locked_until"
)

func envPositiveInt(key string, fallback int) int {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func envMinInt(key string, fallback, minVal int) int {
	n := envPositiveInt(key, fallback)
	if n < minVal {
		return minVal
	}
	return n
}

func envNonNegativeFloat(key string, fallback float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return fallback
	}
	return f
}

func envDedupThreshold(key string, fallback float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil || f < 0 || f > 1 || math.IsNaN(f) || math.IsInf(f, 0) {
		return fallback
	}
	return f
}

func envDedupMode(key, fallback string) string {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	mode, err := normalizeDedupMode(val)
	if err != nil {
		return fallback
	}
	return mode
}

func envBool(key string) bool {
	val := strings.TrimSpace(os.Getenv(key))
	return val == "1" || strings.EqualFold(val, "true")
}

func normalizeDedupMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DedupModeMerge:
		return DedupModeMerge, nil
	case DedupModeLink:
		return DedupModeLink, nil
	default:
		return "", validationErr("dedup_mode must be 'merge' or 'link'")
	}
}

func validateDedupThreshold(threshold float64) error {
	if threshold < 0 || threshold > 1 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		return validationErr("dedup_threshold must be a finite number between 0 and 1")
	}
	return nil
}

// ErrNotFound indicates a requested memory does not exist.
var ErrNotFound = errors.New("memory not found")

// ErrProtected indicates an operation was rejected because the memory is pinned
// or has an active correction lock.
var ErrProtected = errors.New("memory is protected")

// ProtectedError describes why a mutation or deletion was blocked by record protection.
type ProtectedError struct {
	MemoryID    string
	Pinned      bool
	LockedUntil string
	Message     string
}

func (e *ProtectedError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return ErrProtected.Error()
}

func (e *ProtectedError) Unwrap() error {
	return ErrProtected
}

func newProtectedError(id string, pinned bool, lockedUntil *string, now time.Time) *ProtectedError {
	var activeLock string
	if lockedUntil != nil && isLockActiveAt(*lockedUntil, now) {
		activeLock = strings.TrimSpace(*lockedUntil)
	}
	var msg string
	switch {
	case pinned && activeLock != "":
		msg = fmt.Sprintf("memory %q is pinned and locked until %s; pass force to override", id, activeLock)
	case pinned:
		msg = fmt.Sprintf("memory %q is pinned; pass force to override", id)
	case activeLock != "":
		msg = fmt.Sprintf("memory %q is locked until %s; pass force to override", id, activeLock)
	default:
		msg = ErrProtected.Error()
	}
	return &ProtectedError{
		MemoryID:    id,
		Pinned:      pinned,
		LockedUntil: activeLock,
		Message:     msg,
	}
}

func isLockActiveAt(lockedUntil string, now time.Time) bool {
	trimmed := strings.TrimSpace(lockedUntil)
	if trimmed == "" {
		return false
	}
	t, err := parseRFC3339(trimmed)
	if err != nil {
		return false
	}
	return t.After(now.UTC())
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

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

// IsValidTier reports whether tier is one of the allowed memory tiers.
func IsValidTier(tier string) bool {
	switch tier {
	case TierWorldFact, TierOperational, TierEphemeral:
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

func normalizeTimestamp(raw, fieldName string) (string, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", validationErr(fieldName + " must be an RFC3339 timestamp")
}

func normalizeExpiresAt(raw string) (string, error) {
	return normalizeTimestamp(raw, "expires_at")
}

func normalizeLockedUntil(raw string) (string, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", validationErr("locked_until must be an RFC3339 timestamp")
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
	Tier            string   `json:"tier"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	SourceRef       string   `json:"source_ref"`
	AuthorProfile   string   `json:"author_profile"`
	VerifiedAt      *string  `json:"verified_at"`
	RelatedID       *string  `json:"related_id,omitempty"`
	ValidAt         *string  `json:"valid_at,omitempty"`
	InvalidAt       *string  `json:"invalid_at,omitempty"`
	ArchivedAt      *string  `json:"archived_at,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
	Mentions        []string `json:"mentions,omitempty"`
	Pinned          bool     `json:"pinned,omitempty"`
	LockedUntil     *string  `json:"locked_until,omitempty"`
}

// IsLockedAt reports whether m has an active correction lock strictly after now.
func (m Memory) IsLockedAt(now time.Time) bool {
	if m.LockedUntil == nil {
		return false
	}
	return isLockActiveAt(*m.LockedUntil, now)
}

// IsProtectedAt reports whether m is pinned or actively locked at time now.
func (m Memory) IsProtectedAt(now time.Time) bool {
	return m.Pinned || m.IsLockedAt(now)
}

// MemoryWithEmbedding pairs a stored Memory with its parsed embedding vector.
type MemoryWithEmbedding struct {
	Memory
	Embedding []float64 `json:"embedding,omitempty"`
}

// UpsertInput contains the fields for creating or updating a memory.
type UpsertInput struct {
	ID             string
	Bucket         string
	Scope          string
	Profile        string
	Tier           string
	Title          string
	Content        string
	Tags           []string
	SourceHarness  string
	SourceRef      string
	AuthorProfile  string
	VerifiedAt     *string
	ExpiresAt      *string
	ValidAt        *string
	InvalidAt      *string
	SupersedesID   string
	DedupThreshold *float64
	DedupMode      string
	Pinned         *bool
	LockedUntil    *string
	CorrectionLock bool
	Force          bool
}

// UpsertResult is returned by POST /memories.
type UpsertResult struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Tier            string   `json:"tier"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	SourceRef       string   `json:"source_ref"`
	AuthorProfile   string   `json:"author_profile"`
	VerifiedAt      *string  `json:"verified_at"`
	RelatedID       *string  `json:"related_id,omitempty"`
	ValidAt         *string  `json:"valid_at,omitempty"`
	InvalidAt       *string  `json:"invalid_at,omitempty"`
	ArchivedAt      *string  `json:"archived_at,omitempty"`
	Embedded        bool     `json:"embedded"`
	Deduplicated    bool     `json:"deduplicated,omitempty"`
	DedupSimilarity float64  `json:"dedup_similarity,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	ExpiresAt       *string  `json:"expires_at"`
	Mentions        []string `json:"mentions,omitempty"`
	Pinned          bool     `json:"pinned,omitempty"`
	LockedUntil     *string  `json:"locked_until,omitempty"`
}

// ArchiveResult is returned by ArchiveInactive and POST /memories/archive.
type ArchiveResult struct {
	ArchivedCount int      `json:"archived_count"`
	ArchivedIDs   []string `json:"archived_ids"`
	Cutoff        string   `json:"cutoff"`
	InactiveDays  int      `json:"inactive_days"`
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

// DeleteOption configures optional behavior on delete operations such as
// DeleteMemory and DeleteMemoryReturning.
type DeleteOption func(*deleteOptions)

type deleteOptions struct {
	force bool
}

// WithForce overrides pinned and active correction lock protection for a delete operation.
func WithForce(force bool) DeleteOption {
	return func(o *deleteOptions) {
		o.force = force
	}
}

func resolveDeleteOptions(opts []DeleteOption) deleteOptions {
	var cfg deleteOptions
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
	id             string
	vec            []float32
	norm           float32
	tags           []string
	tier           string
	createdAt      string
	updatedAt      string
	expiresAt      string
	validAt        string
	invalidAt      string
	archivedAt     string
	accessCount    int
	lastAccessedAt string
	pinned         bool
	lockedUntil    string
}

// Namespace identifies an initialized (bucket, scope) memory namespace.
type Namespace struct {
	Bucket    string `json:"bucket"`
	Scope     string `json:"scope"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Store provides thread-safe SQLite + FTS5 + vector hybrid memory storage.
type Store struct {
	db                  *sql.DB
	readDB              *sql.DB
	dbPath              string
	busyTimeoutMS       int
	embedder            embed.Embedder
	dedupThreshold      float64
	dedupMode           string
	requireProvenance   bool
	rrfK                int
	recencyHalfLifeDays float64
	downrankWeight      float64
	now                 func() time.Time
	vecCache            map[bucketScope]map[string]cachedEmbedding
	vecCacheByID        map[string]bucketScope
	vecCacheVersion     int64
	vecCacheLoaded      bool
	mu                  sync.RWMutex
}

func isInMemorySQLitePath(dbPath string) bool {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == ":memory:" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file::memory:") {
		return true
	}
	if strings.HasPrefix(lower, "file:") {
		if _, rawQuery, ok := strings.Cut(trimmed, "?"); ok {
			if q, err := url.ParseQuery(rawQuery); err == nil && strings.EqualFold(q.Get("mode"), "memory") {
				return true
			}
		}
	}
	return false
}

func buildSQLiteDSN(dbPath string, busyTimeoutMS int, readOnly bool) (string, bool, error) {
	if busyTimeoutMS < DefaultBusyTimeoutMS {
		busyTimeoutMS = DefaultBusyTimeoutMS
	}
	inMemory := isInMemorySQLitePath(dbPath)

	params := []string{
		fmt.Sprintf("_pragma=busy_timeout(%d)", busyTimeoutMS),
		"_pragma=synchronous(NORMAL)",
		"_pragma=foreign_keys(ON)",
	}
	switch {
	case !inMemory && !readOnly:
		params = append(params, "_pragma=journal_mode(WAL)", "_txlock=immediate")
	case inMemory && !readOnly:
		params = append(params, "_txlock=immediate")
	case !inMemory && readOnly:
		params = append(params, "_pragma=query_only(ON)")
	}
	extraQuery := strings.Join(params, "&")

	trimmed := strings.TrimSpace(dbPath)
	if trimmed == ":memory:" {
		return "file::memory:?" + extraQuery, true, nil
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		base, existingQuery, hasQuery := strings.Cut(trimmed, "?")
		if hasQuery && existingQuery != "" {
			return base + "?" + extraQuery + "&" + existingQuery, inMemory, nil
		}
		return base + "?" + extraQuery, inMemory, nil
	}

	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", false, fmt.Errorf("resolve db path: %w", err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: extraQuery,
	}
	return u.String(), false, nil
}

func readPoolMaxConns() int {
	n := runtime.NumCPU()
	if n < 4 {
		return 4
	}
	if n > defaultReadPoolMaxConns {
		return defaultReadPoolMaxConns
	}
	return n
}

// Open initializes a SQLite-backed memory store, creating parent directories
// and migrating legacy schemas as needed.
func Open(dbPath string, embedder embed.Embedder) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, validationErr("db path must not be empty")
	}

	busyTimeoutMS := envMinInt("HOLT_BUSY_TIMEOUT_MS", DefaultBusyTimeoutMS, DefaultBusyTimeoutMS)
	inMemory := isInMemorySQLitePath(dbPath)
	if !inMemory && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(dbPath)), "file:") {
		absPath, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	writeDSN, _, err := buildSQLiteDSN(dbPath, busyTimeoutMS, false)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	// Single writer connection guarantees serialized writes, preserves per-connection
	// state, and prevents in-process SQLITE_BUSY contention under concurrent load.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &Store{
		db:                  db,
		readDB:              db,
		dbPath:              dbPath,
		busyTimeoutMS:       busyTimeoutMS,
		embedder:            embedder,
		dedupThreshold:      envDedupThreshold("HOLT_DEDUP_THRESHOLD", DefaultDedupThreshold),
		dedupMode:           envDedupMode("HOLT_DEDUP_MODE", DefaultDedupMode),
		requireProvenance:   envBool("HOLT_REQUIRE_PROVENANCE"),
		rrfK:                envPositiveInt("HOLT_RRF_K", DefaultRRFK),
		recencyHalfLifeDays: envNonNegativeFloat("HOLT_RECENCY_HALF_LIFE_DAYS", DefaultRecencyHalfLifeDays),
		downrankWeight:      envDownrankWeight("HOLT_DOWNRANK_WEIGHT", DefaultDownrankWeight),
		now:                 func() time.Time { return time.Now().UTC() },
		vecCache:            make(map[bucketScope]map[string]cachedEmbedding),
		vecCacheByID:        make(map[string]bucketScope),
	}

	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}

	if !inMemory {
		readDSN, _, err := buildSQLiteDSN(dbPath, busyTimeoutMS, true)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		readDB, err := sql.Open("sqlite", readDSN)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("open sqlite read pool: %w", err)
		}
		maxReaders := readPoolMaxConns()
		readDB.SetMaxOpenConns(maxReaders)
		readDB.SetMaxIdleConns(maxReaders)
		readDB.SetConnMaxLifetime(0)
		if err := readDB.Ping(); err != nil {
			_ = readDB.Close()
			_ = db.Close()
			return nil, fmt.Errorf("ping sqlite read pool: %w", err)
		}
		s.readDB = readDB
	}

	return s, nil
}

func (s *Store) initSchema() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d;", s.busyTimeoutMS)); err != nil {
		return fmt.Errorf("apply pragma busy_timeout: %w", err)
	}
	if !isInMemorySQLitePath(s.dbPath) {
		var mode string
		if err := s.db.QueryRow("PRAGMA journal_mode=WAL;").Scan(&mode); err != nil {
			return fmt.Errorf("enable WAL mode: %w", err)
		}
		if !strings.EqualFold(strings.TrimSpace(mode), "wal") {
			return fmt.Errorf("enable WAL mode: got journal_mode=%q", mode)
		}
	}
	pragmas := []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS namespaces (
			bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
			scope TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (bucket, scope)
		)`,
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
			mentions TEXT NOT NULL DEFAULT '[]',
			source_ref TEXT NOT NULL DEFAULT '',
			author_profile TEXT NOT NULL DEFAULT '',
			verified_at TEXT,
			related_id TEXT,
			tier TEXT NOT NULL DEFAULT 'world-fact',
			valid_at TEXT,
			invalid_at TEXT,
			archived_at TEXT,
			pinned INTEGER NOT NULL DEFAULT 0,
			locked_until TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_bucket_scope ON memories(bucket, scope)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_updated_at ON memories(updated_at DESC)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
			memory_id UNINDEXED,
			title,
			content,
			tags,
			scope,
			mentions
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
		`CREATE TABLE IF NOT EXISTS memory_downranks (
			memory_id TEXT NOT NULL,
			domain_tag TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 1,
			weight REAL,
			reason TEXT NOT NULL DEFAULT '',
			caller TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (memory_id, domain_tag),
			FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_downranks_domain_tag ON memory_downranks(domain_tag)`,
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
		"CREATE INDEX IF NOT EXISTS idx_memories_expires_at ON memories(expires_at)",
		"CREATE INDEX IF NOT EXISTS idx_memories_tier ON memories(tier)",
		"CREATE INDEX IF NOT EXISTS idx_memories_validity ON memories(valid_at, invalid_at)",
		"CREATE INDEX IF NOT EXISTS idx_memories_archived_at ON memories(archived_at)",
	}
	for _, stmt := range postMigrationIndexes {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("create index %q: %w", stmt, err)
		}
	}
	if _, err := s.db.Exec(`
		INSERT OR IGNORE INTO namespaces (bucket, scope, created_at, updated_at)
		SELECT bucket, scope, MIN(created_at), MAX(updated_at)
		FROM memories
		GROUP BY bucket, scope
	`); err != nil {
		return fmt.Errorf("backfill namespaces: %w", err)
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
			column: "expires_at",
			stmt:   "ALTER TABLE memories ADD COLUMN expires_at TEXT",
		},
		{
			column: "mentions",
			stmt:   "ALTER TABLE memories ADD COLUMN mentions TEXT NOT NULL DEFAULT '[]'",
		},
		{
			column: "source_ref",
			stmt:   "ALTER TABLE memories ADD COLUMN source_ref TEXT NOT NULL DEFAULT ''",
		},
		{
			column: "author_profile",
			stmt:   "ALTER TABLE memories ADD COLUMN author_profile TEXT NOT NULL DEFAULT ''",
		},
		{
			column: "verified_at",
			stmt:   "ALTER TABLE memories ADD COLUMN verified_at TEXT",
		},
		{
			column: "related_id",
			stmt:   "ALTER TABLE memories ADD COLUMN related_id TEXT",
		},
		{
			column: "tier",
			stmt:   "ALTER TABLE memories ADD COLUMN tier TEXT NOT NULL DEFAULT 'world-fact'",
		},
		{
			column: "valid_at",
			stmt:   "ALTER TABLE memories ADD COLUMN valid_at TEXT",
		},
		{
			column: "invalid_at",
			stmt:   "ALTER TABLE memories ADD COLUMN invalid_at TEXT",
		},
		{
			column: "archived_at",
			stmt:   "ALTER TABLE memories ADD COLUMN archived_at TEXT",
		},
		{
			column: "pinned",
			stmt:   "ALTER TABLE memories ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0",
		},
		{
			column: "locked_until",
			stmt:   "ALTER TABLE memories ADD COLUMN locked_until TEXT",
		},
	}

	addedMentionsCol := !existing["mentions"]

	for _, m := range migrations {
		if !existing[m.column] {
			if _, err := s.db.Exec(m.stmt); err != nil {
				return fmt.Errorf("migrate memories add column %s: %w", m.column, err)
			}
		}
	}

	if addedMentionsCol {
		if err := s.backfillMentionsLocked(); err != nil {
			return err
		}
	}

	return s.migrateMemoriesFTSLocked()
}

func (s *Store) backfillMentionsLocked() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin mentions backfill tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query("SELECT id, title, content FROM memories")
	if err != nil {
		return fmt.Errorf("query memories for mentions backfill: %w", err)
	}
	type rowItem struct {
		id      string
		title   string
		content string
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if err := rows.Scan(&it.id, &it.title, &it.content); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan memory for mentions backfill: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate memories for mentions backfill: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close mentions backfill rows: %w", err)
	}

	for _, it := range items {
		mentionsJSON, err := encodeMentions(ExtractMentions(it.title, it.content))
		if err != nil {
			return fmt.Errorf("encode backfilled mentions for %q: %w", it.id, err)
		}
		if _, err := tx.Exec("UPDATE memories SET mentions = ? WHERE id = ?", mentionsJSON, it.id); err != nil {
			return fmt.Errorf("update backfilled mentions for %q: %w", it.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit mentions backfill tx: %w", err)
	}
	return nil
}

func (s *Store) migrateMemoriesFTSLocked() error {
	rows, err := s.db.Query("PRAGMA table_info(memories_fts)")
	if err != nil {
		return fmt.Errorf("inspect memories_fts table_info: %w", err)
	}

	hasMentions := false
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
			return fmt.Errorf("scan memories_fts table_info: %w", err)
		}
		if name == "mentions" {
			hasMentions = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate memories_fts table_info: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close memories_fts table_info: %w", err)
	}

	if hasMentions {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin memories_fts migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DROP TABLE memories_fts"); err != nil {
		return fmt.Errorf("drop legacy memories_fts: %w", err)
	}
	if _, err := tx.Exec(`CREATE VIRTUAL TABLE memories_fts USING fts5(
		memory_id UNINDEXED,
		title,
		content,
		tags,
		scope,
		mentions
	)`); err != nil {
		return fmt.Errorf("create migrated memories_fts: %w", err)
	}

	memRows, err := tx.Query("SELECT id, title, content, tags_json, scope, mentions FROM memories")
	if err != nil {
		return fmt.Errorf("query memories for fts rebuild: %w", err)
	}
	type ftsRow struct {
		id       string
		title    string
		content  string
		tags     string
		scope    string
		mentions string
	}
	var entries []ftsRow
	for memRows.Next() {
		var (
			id, title, content, tagsJSON, scope string
			mentionsJSON                        sql.NullString
		)
		if err := memRows.Scan(&id, &title, &content, &tagsJSON, &scope, &mentionsJSON); err != nil {
			_ = memRows.Close()
			return fmt.Errorf("scan memory for fts rebuild: %w", err)
		}
		entries = append(entries, ftsRow{
			id:       id,
			title:    title,
			content:  content,
			tags:     strings.Join(decodeTags(tagsJSON), " "),
			scope:    scope,
			mentions: strings.Join(decodeMentions(mentionsJSON.String), " "),
		})
	}
	if err := memRows.Err(); err != nil {
		_ = memRows.Close()
		return fmt.Errorf("iterate memories for fts rebuild: %w", err)
	}
	if err := memRows.Close(); err != nil {
		return fmt.Errorf("close fts rebuild rows: %w", err)
	}

	for _, e := range entries {
		if _, err := tx.Exec(
			"INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES (?, ?, ?, ?, ?, ?)",
			e.id, e.title, e.content, e.tags, e.scope, e.mentions,
		); err != nil {
			return fmt.Errorf("insert rebuilt fts row %q: %w", e.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memories_fts migration tx: %w", err)
	}
	return nil
}

// Close closes the underlying SQLite database handles.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	if s.readDB != nil && s.readDB != s.db {
		if err := s.readDB.Close(); err != nil {
			firstErr = err
		}
	}
	if err := s.db.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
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

// SetDedupMode sets the passive deduplication mode ("merge" or "link").
// Invalid values fall back to DefaultDedupMode.
func (s *Store) SetDedupMode(mode string) {
	normalized, err := normalizeDedupMode(mode)
	if err != nil {
		normalized = DefaultDedupMode
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dedupMode = normalized
}

// DedupMode returns the current passive deduplication mode.
func (s *Store) DedupMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dedupMode
}

// SetRequireProvenance enables or disables mandatory source_ref and
// author_profile enforcement on memory writes.
func (s *Store) SetRequireProvenance(require bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireProvenance = require
}

// RequireProvenance reports whether provenance metadata is mandatory on writes.
func (s *Store) RequireProvenance() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.requireProvenance
}

// SetRRFK configures the Reciprocal Rank Fusion smoothing constant k.
// Values <= 0 reset to DefaultRRFK.
func (s *Store) SetRRFK(k int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k <= 0 {
		s.rrfK = DefaultRRFK
		return
	}
	s.rrfK = k
}

// RRFK returns the configured Reciprocal Rank Fusion smoothing constant k.
func (s *Store) RRFK() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rrfK
}

// SetRecencyHalfLifeDays configures temporal recency decay half-life in days.
// Values <= 0, NaN, or Inf disable recency weighting.
func (s *Store) SetRecencyHalfLifeDays(days float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if days <= 0 || math.IsNaN(days) || math.IsInf(days, 0) {
		s.recencyHalfLifeDays = 0
		return
	}
	s.recencyHalfLifeDays = days
}

// RecencyHalfLifeDays returns the configured recency decay half-life in days (0 if disabled).
func (s *Store) RecencyHalfLifeDays() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recencyHalfLifeDays
}

// SetDownrankWeight configures the default score multiplier applied per downrank
// on domain-scoped queries. Values outside (0, 1) or non-finite reset to DefaultDownrankWeight.
func (s *Store) SetDownrankWeight(weight float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateDownrankWeight(weight); err != nil {
		s.downrankWeight = DefaultDownrankWeight
		return
	}
	s.downrankWeight = weight
}

// DownrankWeight returns the configured store-level downrank weight multiplier.
func (s *Store) DownrankWeight() float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.downrankWeight
}

// SetNowFunc overrides the store clock for deterministic testing.
func (s *Store) SetNowFunc(fn func() time.Time) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = fn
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
		`SELECT id, bucket, scope, tags_json, tier, created_at, updated_at, expires_at,
		        valid_at, invalid_at, archived_at, access_count, last_accessed_at,
		        pinned, locked_until, embedding_json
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
			id             string
			bucket         string
			scope          string
			tagsJSON       string
			tier           string
			createdAt      string
			updatedAt      string
			expiresAt      sql.NullString
			validAt        sql.NullString
			invalidAt      sql.NullString
			archivedAt     sql.NullString
			accessCount    int
			lastAccessedAt sql.NullString
			pinnedInt      int
			lockedUntil    sql.NullString
			embJSON        sql.NullString
		)
		if err := rows.Scan(
			&id, &bucket, &scope, &tagsJSON, &tier, &createdAt, &updatedAt, &expiresAt,
			&validAt, &invalidAt, &archivedAt, &accessCount, &lastAccessedAt,
			&pinnedInt, &lockedUntil, &embJSON,
		); err != nil {
			return fmt.Errorf("scan vector cache row: %w", err)
		}
		if !embJSON.Valid || embJSON.String == "" {
			continue
		}
		var vec []float32
		if err := json.Unmarshal([]byte(embJSON.String), &vec); err != nil || len(vec) == 0 {
			continue
		}
		norm := vector.Norm32(vec)
		if norm <= 0 {
			continue
		}
		if tier == "" {
			tier = DefaultTier
		}
		bs := bucketScope{bucket: bucket, scope: scope}
		if cache[bs] == nil {
			cache[bs] = make(map[string]cachedEmbedding)
		}
		cache[bs][id] = cachedEmbedding{
			id:             id,
			vec:            vec,
			norm:           norm,
			tags:           decodeTags(tagsJSON),
			tier:           tier,
			createdAt:      createdAt,
			updatedAt:      updatedAt,
			expiresAt:      nullStrValue(expiresAt),
			validAt:        nullStrValue(validAt),
			invalidAt:      nullStrValue(invalidAt),
			archivedAt:     nullStrValue(archivedAt),
			accessCount:    accessCount,
			lastAccessedAt: nullStrValue(lastAccessedAt),
			pinned:         pinnedInt != 0,
			lockedUntil:    nullStrValue(lockedUntil),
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

func nullStrValue(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func ptrStrValue(p *string) string {
	if p != nil {
		return *p
	}
	return ""
}

func (s *Store) putVectorCacheLocked(
	id, bucket, scope string,
	vec []float64,
	tags []string,
	tier, createdAt, updatedAt string,
	expiresAt, validAt, invalidAt, archivedAt *string,
	accessCount int,
	lastAccessedAt *string,
	pinned bool,
	lockedUntil *string,
) {
	if !s.vecCacheLoaded {
		return
	}
	if oldBS, exists := s.vecCacheByID[id]; exists {
		if m := s.vecCache[oldBS]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(s.vecCache, oldBS)
			}
		}
		delete(s.vecCacheByID, id)
	}
	vec32 := vector.ToFloat32(vec)
	if len(vec32) == 0 {
		return
	}
	norm := vector.Norm32(vec32)
	if norm <= 0 {
		return
	}
	if tier == "" {
		tier = DefaultTier
	}
	bs := bucketScope{bucket: bucket, scope: scope}
	if s.vecCache[bs] == nil {
		s.vecCache[bs] = make(map[string]cachedEmbedding)
	}
	tagsCopy := make([]string, len(tags))
	copy(tagsCopy, tags)
	s.vecCache[bs][id] = cachedEmbedding{
		id:             id,
		vec:            vec32,
		norm:           norm,
		tags:           tagsCopy,
		tier:           tier,
		createdAt:      createdAt,
		updatedAt:      updatedAt,
		expiresAt:      ptrStrValue(expiresAt),
		validAt:        ptrStrValue(validAt),
		invalidAt:      ptrStrValue(invalidAt),
		archivedAt:     ptrStrValue(archivedAt),
		accessCount:    accessCount,
		lastAccessedAt: ptrStrValue(lastAccessedAt),
		pinned:         pinned,
		lockedUntil:    ptrStrValue(lockedUntil),
	}
	s.vecCacheByID[id] = bs
}

func (s *Store) updateVectorCacheMetaLocked(
	id string,
	tags []string,
	tier, updatedAt string,
	expiresAt, validAt, invalidAt, archivedAt *string,
	accessCount int,
	lastAccessedAt *string,
) {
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
	if tier != "" {
		entry.tier = tier
	}
	entry.updatedAt = updatedAt
	entry.expiresAt = ptrStrValue(expiresAt)
	entry.validAt = ptrStrValue(validAt)
	entry.invalidAt = ptrStrValue(invalidAt)
	entry.archivedAt = ptrStrValue(archivedAt)
	entry.accessCount = accessCount
	entry.lastAccessedAt = ptrStrValue(lastAccessedAt)
	entries[id] = entry
}

func (s *Store) touchVectorCacheAccessLocked(id, accessedAt string) {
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
	entry.accessCount++
	entry.lastAccessedAt = accessedAt
	entries[id] = entry
}

func (s *Store) setVectorCacheAccessCountLocked(id string, accessCount int) {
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
	entry.accessCount = accessCount
	entries[id] = entry
}

func (s *Store) updateVectorCacheInvalidAtLocked(id, invalidAt string) {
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
	entry.invalidAt = invalidAt
	entries[id] = entry
}

func (s *Store) updateVectorCacheArchivedAtLocked(id, archivedAt string) {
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
	entry.archivedAt = archivedAt
	entries[id] = entry
}

func (s *Store) deleteVectorCacheLocked(id string) {
	if !s.vecCacheLoaded {
		return
	}
	if oldBS, exists := s.vecCacheByID[id]; exists {
		if m := s.vecCache[oldBS]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(s.vecCache, oldBS)
			}
		}
		delete(s.vecCacheByID, id)
	}
}

func (s *Store) findBestDedupMatchLocked(
	ctx context.Context,
	bucket, scope, title, content, mode string,
	vec []float64,
	threshold float64,
	nowTime time.Time,
) (string, float64, error) {
	if threshold <= 0 || len(vec) == 0 {
		return "", 0, nil
	}
	now := nowTime.UTC().Format(time.RFC3339)
	queryVec32 := vector.ToFloat32(vec)
	queryNorm := vector.Norm32(queryVec32)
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

	type dedupMatch struct {
		id  string
		sim float64
	}
	var matches []dedupMatch
	for _, entry := range candidates {
		if entry.expiresAt != "" && entry.expiresAt <= now {
			continue
		}
		if entry.invalidAt != "" && entry.invalidAt <= now {
			continue
		}
		if entry.archivedAt != "" {
			continue
		}
		if entry.pinned || isLockActiveAt(entry.lockedUntil, nowTime) {
			continue
		}
		sim := vector.CosineSimilarityWithNorms32(queryVec32, queryNorm, entry.vec, entry.norm)
		if sim > threshold {
			matches = append(matches, dedupMatch{id: entry.id, sim: sim})
		}
	}
	if len(matches) == 0 {
		return "", 0, nil
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].sim != matches[j].sim {
			return matches[i].sim > matches[j].sim
		}
		return matches[i].id < matches[j].id
	})
	if mode == DedupModeLink {
		return matches[0].id, matches[0].sim, nil
	}

	incoming := extract.ExtractClaims(title, content)
	identicalOnly := false
	for _, m := range matches {
		var (
			existingTitle, existingContent string
			stale                          bool
		)
		err := s.db.QueryRowContext(ctx, `SELECT m.title, m.content,
				EXISTS (SELECT 1 FROM claims c WHERE c.memory_id = m.id AND c.superseded_by IS NOT NULL)
			FROM memories m WHERE m.id = ? AND (m.expires_at IS NULL OR m.expires_at > ?)`,
			m.id, now,
		).Scan(&existingTitle, &existingContent, &stale)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", 0, fmt.Errorf("query dedup candidate: %w", err)
		}
		if stale || (identicalOnly && !strings.EqualFold(existingContent, content)) ||
			extract.ValuesConflict(existingContent, content) ||
			claimsDiffer(incoming, extract.ExtractClaims(existingTitle, existingContent)) {
			identicalOnly = true
			continue
		}
		return m.id, m.sim, nil
	}
	return "", 0, nil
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
	if err := s.readDB.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories WHERE (expires_at IS NULL OR expires_at > ?)",
		UTCNowISO(),
	).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count memories: %w", err)
	}
	return cnt, nil
}

func validateWriteScope(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "global", nil
	}
	if trimmed == "*" {
		return "", validationErr("scope '*' is reserved for queries")
	}
	if strings.Contains(trimmed, ",") {
		return "", validationErr("scope must not contain commas")
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, profileScopePrefix) {
		if strings.TrimSpace(trimmed[len(profileScopePrefix):]) == "" {
			return "", validationErr("profile must specify a non-empty name")
		}
	}
	return trimmed, nil
}

func resolveWriteScope(scopeRaw, profileRaw string) (string, error) {
	if strings.TrimSpace(scopeRaw) != "" {
		return validateWriteScope(scopeRaw)
	}
	if strings.TrimSpace(profileRaw) != "" {
		return normalizeProfileScope(profileRaw)
	}
	return "global", nil
}

func ensureNamespaceTx(ctx context.Context, tx *sql.Tx, bucket, scope, now string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO namespaces (bucket, scope, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(bucket, scope) DO UPDATE SET updated_at = excluded.updated_at
	`, bucket, scope, now, now); err != nil {
		return fmt.Errorf("ensure namespace (%s, %s): %w", bucket, scope, err)
	}
	return nil
}

// EnsureNamespace idempotently creates or touches the (bucket, scope) namespace.
func (s *Store) EnsureNamespace(ctx context.Context, bucket, scope string) error {
	bucketClean := strings.TrimSpace(bucket)
	if !IsValidBucket(bucketClean) {
		return validationErr("bucket must be 'personal' or 'team'")
	}
	scopeClean, err := validateWriteScope(scope)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC().Format(time.RFC3339)
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO namespaces (bucket, scope, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(bucket, scope) DO UPDATE SET updated_at = excluded.updated_at
	`, bucketClean, scopeClean, now, now); err != nil {
		return fmt.Errorf("ensure namespace (%s, %s): %w", bucketClean, scopeClean, err)
	}
	return nil
}

// NamespaceExists reports whether (bucket, scope) has been initialized.
// Unseen namespaces return (false, nil).
func (s *Store) NamespaceExists(ctx context.Context, bucket, scope string) (bool, error) {
	bucketClean := strings.TrimSpace(bucket)
	if !IsValidBucket(bucketClean) {
		return false, validationErr("bucket must be 'personal' or 'team'")
	}
	scopeClean, err := validateWriteScope(scope)
	if err != nil {
		return false, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var exists int
	err = s.readDB.QueryRowContext(
		ctx,
		"SELECT 1 FROM namespaces WHERE bucket = ? AND scope = ?",
		bucketClean, scopeClean,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check namespace existence: %w", err)
	}
	return true, nil
}

// ListNamespaces returns initialized namespaces, optionally filtered by bucket.
func (s *Store) ListNamespaces(ctx context.Context, bucket string) ([]Namespace, error) {
	bucketClean := strings.TrimSpace(bucket)
	if bucketClean != "" && !IsValidBucket(bucketClean) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}

	query := "SELECT bucket, scope, created_at, updated_at FROM namespaces"
	var args []any
	if bucketClean != "" {
		query += " WHERE bucket = ?"
		args = append(args, bucketClean)
	}
	query += " ORDER BY bucket ASC, scope ASC"

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list namespaces: %w", err)
	}
	defer rows.Close()

	out := make([]Namespace, 0)
	for rows.Next() {
		var ns Namespace
		if err := rows.Scan(&ns.Bucket, &ns.Scope, &ns.CreatedAt, &ns.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan namespace: %w", err)
		}
		out = append(out, ns)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate namespaces: %w", err)
	}
	return out, nil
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

	tierClean := strings.TrimSpace(in.Tier)
	if tierClean != "" && !IsValidTier(tierClean) {
		return UpsertResult{}, false, validationErr("tier must be 'world-fact', 'operational', or 'ephemeral'")
	}

	scopeClean, err := resolveWriteScope(in.Scope, in.Profile)
	if err != nil {
		return UpsertResult{}, false, err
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

	sourceRefClean := strings.TrimSpace(in.SourceRef)
	authorProfileClean := strings.TrimSpace(in.AuthorProfile)

	var (
		verifiedAtProvided bool
		verifiedAtClean    string
	)
	if in.VerifiedAt != nil {
		if trimmed := strings.TrimSpace(*in.VerifiedAt); trimmed != "" {
			normalized, err := normalizeTimestamp(trimmed, "verified_at")
			if err != nil {
				return UpsertResult{}, false, err
			}
			verifiedAtProvided = true
			verifiedAtClean = normalized
		}
	}

	var (
		validAtProvided bool
		validAtClean    string
	)
	if in.ValidAt != nil {
		if trimmed := strings.TrimSpace(*in.ValidAt); trimmed != "" {
			normalized, err := normalizeTimestamp(trimmed, "valid_at")
			if err != nil {
				return UpsertResult{}, false, err
			}
			validAtProvided = true
			validAtClean = normalized
		}
	}

	var (
		invalidAtProvided bool
		invalidAtClean    string
	)
	if in.InvalidAt != nil {
		if trimmed := strings.TrimSpace(*in.InvalidAt); trimmed != "" {
			normalized, err := normalizeTimestamp(trimmed, "invalid_at")
			if err != nil {
				return UpsertResult{}, false, err
			}
			invalidAtProvided = true
			invalidAtClean = normalized
		}
	}

	if validAtProvided && invalidAtProvided && invalidAtClean < validAtClean {
		return UpsertResult{}, false, validationErr("invalid_at must be greater than or equal to valid_at")
	}

	supersedesID := strings.TrimSpace(in.SupersedesID)
	explicitID := strings.TrimSpace(in.ID)
	if supersedesID != "" && explicitID != "" && supersedesID == explicitID {
		return UpsertResult{}, false, validationErr("supersedes_id cannot reference the same memory")
	}

	var (
		hasDedupThresholdOverride bool
		dedupThresholdOverride    float64
	)
	if in.DedupThreshold != nil {
		if err := validateDedupThreshold(*in.DedupThreshold); err != nil {
			return UpsertResult{}, false, err
		}
		hasDedupThresholdOverride = true
		dedupThresholdOverride = *in.DedupThreshold
	}

	var dedupModeOverride string
	if strings.TrimSpace(in.DedupMode) != "" {
		mode, err := normalizeDedupMode(in.DedupMode)
		if err != nil {
			return UpsertResult{}, false, err
		}
		dedupModeOverride = mode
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

	if explicitID == "" && s.RequireProvenance() {
		if sourceRefClean == "" {
			return UpsertResult{}, false, validationErr("source_ref is required")
		}
		if authorProfileClean == "" {
			return UpsertResult{}, false, validationErr("author_profile is required")
		}
	}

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
		reqLockedUntilProvided bool
		reqLockedUntilValue    string
	)
	if in.LockedUntil != nil {
		reqLockedUntilProvided = true
		if trimmed := strings.TrimSpace(*in.LockedUntil); trimmed != "" {
			normalized, err := normalizeLockedUntil(trimmed)
			if err != nil {
				return UpsertResult{}, false, err
			}
			reqLockedUntilValue = normalized
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	nowTime := s.now().UTC()
	now := nowTime.Format(time.RFC3339)

	effectiveThreshold := s.dedupThreshold
	if hasDedupThresholdOverride {
		effectiveThreshold = dedupThresholdOverride
	}
	effectiveMode := s.dedupMode
	if dedupModeOverride != "" {
		effectiveMode = dedupModeOverride
	}
	if effectiveMode == "" {
		effectiveMode = DefaultDedupMode
	}
	requireProv := s.requireProvenance

	if explicitID == "" && requireProv {
		if sourceRefClean == "" {
			return UpsertResult{}, false, validationErr("source_ref is required")
		}
		if authorProfileClean == "" {
			return UpsertResult{}, false, validationErr("author_profile is required")
		}
	}

	memID := explicitID
	deduped := false
	dedupLinked := false
	var (
		dedupSim        float64
		linkedRelatedID string
	)
	if memID == "" && supersedesID == "" && len(embedVec) > 0 && effectiveThreshold > 0 {
		if matchID, matchSim, err := s.findBestDedupMatchLocked(ctx, in.Bucket, scopeClean, titleClean, contentClean, effectiveMode, embedVec, effectiveThreshold, nowTime); err == nil && matchID != "" {
			deduped = true
			dedupSim = round6(matchSim)
			if effectiveMode == DedupModeLink {
				dedupLinked = true
				linkedRelatedID = matchID
			} else {
				memID = matchID
			}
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
		existingBucket         string
		existingScope          string
		existingTitle          string
		existingContent        string
		existingTagsJSON       string
		existingHarness        string
		existingEmbJSON        sql.NullString
		existingCreatedAt      string
		existingUpdatedAt      string
		existingExpiresAt      sql.NullString
		existingOcc            int
		existingAccessCount    int
		existingLastAccessedAt sql.NullString
		existingSourceRef      string
		existingAuthorProfile  string
		existingVerifiedAt     sql.NullString
		existingRelatedID      sql.NullString
		existingTier           string
		existingValidAt        sql.NullString
		existingInvalidAt      sql.NullString
		existingArchivedAt     sql.NullString
		existingPinnedInt      int
		existingLockedUntil    sql.NullString
		created                bool
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT bucket, scope, title, content, tags_json, source_harness, embedding_json, created_at, updated_at, expires_at,
		        occurrence_count, access_count, last_accessed_at, source_ref, author_profile, verified_at, related_id,
		        tier, valid_at, invalid_at, archived_at, pinned, locked_until
		 FROM memories WHERE id = ?`,
		memID,
	).Scan(
		&existingBucket,
		&existingScope,
		&existingTitle,
		&existingContent,
		&existingTagsJSON,
		&existingHarness,
		&existingEmbJSON,
		&existingCreatedAt,
		&existingUpdatedAt,
		&existingExpiresAt,
		&existingOcc,
		&existingAccessCount,
		&existingLastAccessedAt,
		&existingSourceRef,
		&existingAuthorProfile,
		&existingVerifiedAt,
		&existingRelatedID,
		&existingTier,
		&existingValidAt,
		&existingInvalidAt,
		&existingArchivedAt,
		&existingPinnedInt,
		&existingLockedUntil,
	)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		created = true
		if !dedupLinked {
			deduped = false
			dedupSim = 0
		}
	case err != nil:
		return UpsertResult{}, false, fmt.Errorf("query existing memory: %w", err)
	}

	existingPinned := existingPinnedInt != 0
	var existingLockedPtr *string
	if existingLockedUntil.Valid && existingLockedUntil.String != "" {
		val := existingLockedUntil.String
		existingLockedPtr = &val
	}

	if !created {
		existingProtected := existingPinned || (existingLockedPtr != nil && isLockActiveAt(*existingLockedPtr, nowTime))
		if existingProtected && !in.Force {
			return UpsertResult{}, false, newProtectedError(memID, existingPinned, existingLockedPtr, nowTime)
		}
	}

	finalPinned := false
	if !created {
		finalPinned = existingPinned
	}
	if in.Pinned != nil {
		finalPinned = *in.Pinned
	}

	var (
		finalLockedUntilSQL sql.NullString
		finalLockedUntilOut *string
	)
	switch {
	case reqLockedUntilValue != "":
		finalLockedUntilSQL = sql.NullString{String: reqLockedUntilValue, Valid: true}
		val := reqLockedUntilValue
		finalLockedUntilOut = &val
	case in.CorrectionLock:
		lockTS := nowTime.Add(DefaultCorrectionLockDuration).Format(time.RFC3339)
		finalLockedUntilSQL = sql.NullString{String: lockTS, Valid: true}
		finalLockedUntilOut = &lockTS
	case reqLockedUntilProvided:
		// Explicit empty string clears locked_until to NULL.
		finalLockedUntilSQL = sql.NullString{}
		finalLockedUntilOut = nil
	case !created && existingLockedPtr != nil:
		finalLockedUntilSQL = sql.NullString{String: *existingLockedPtr, Valid: true}
		val := *existingLockedPtr
		finalLockedUntilOut = &val
	}

	finalTitle := titleClean
	finalContent := contentClean
	finalTags := tagsClean
	finalHarness := harnessClean
	finalEmbJSON := embeddingJSON
	finalVec := embedVec
	finalEmbedded := embedded
	finalSourceRef := sourceRefClean
	finalAuthorProfile := authorProfileClean
	finalTier := tierClean
	var (
		finalVerifiedAt     string
		finalRelatedID      sql.NullString
		relatedIDOut        *string
		finalValidAt        string
		finalInvalidAt      string
		finalArchivedAt     string
		finalAccessCount    int
		finalLastAccessedAt *string
	)
	logAction := "upsert"

	if created {
		if requireProv {
			if finalSourceRef == "" {
				return UpsertResult{}, false, validationErr("source_ref is required")
			}
			if finalAuthorProfile == "" {
				return UpsertResult{}, false, validationErr("author_profile is required")
			}
		}
		if finalTier == "" {
			finalTier = DefaultTier
		}
		if verifiedAtProvided {
			finalVerifiedAt = verifiedAtClean
		} else {
			finalVerifiedAt = now
		}
		if validAtProvided {
			finalValidAt = validAtClean
		} else {
			finalValidAt = now
		}
		if invalidAtProvided {
			finalInvalidAt = invalidAtClean
		}
		if dedupLinked && linkedRelatedID != "" {
			logAction = "dedup_link"
			val := linkedRelatedID
			finalRelatedID = sql.NullString{String: val, Valid: true}
			relatedIDOut = &val
		}
	} else {
		if finalTier == "" {
			if existingTier != "" {
				finalTier = existingTier
			} else {
				finalTier = DefaultTier
			}
		}
		if finalSourceRef == "" {
			finalSourceRef = existingSourceRef
		}
		if finalAuthorProfile == "" {
			finalAuthorProfile = existingAuthorProfile
		}
		if requireProv {
			if finalSourceRef == "" {
				return UpsertResult{}, false, validationErr("source_ref is required")
			}
			if finalAuthorProfile == "" {
				return UpsertResult{}, false, validationErr("author_profile is required")
			}
		}
		if verifiedAtProvided {
			finalVerifiedAt = verifiedAtClean
		} else if existingVerifiedAt.Valid && strings.TrimSpace(existingVerifiedAt.String) != "" {
			finalVerifiedAt = existingVerifiedAt.String
		} else {
			finalVerifiedAt = now
		}
		if validAtProvided {
			finalValidAt = validAtClean
		} else if existingValidAt.Valid && strings.TrimSpace(existingValidAt.String) != "" {
			finalValidAt = existingValidAt.String
		} else {
			finalValidAt = existingCreatedAt
		}
		if invalidAtProvided {
			finalInvalidAt = invalidAtClean
		} else if existingInvalidAt.Valid && strings.TrimSpace(existingInvalidAt.String) != "" {
			finalInvalidAt = existingInvalidAt.String
		}
		if existingArchivedAt.Valid && strings.TrimSpace(existingArchivedAt.String) != "" {
			finalArchivedAt = existingArchivedAt.String
		}
		if existingRelatedID.Valid && strings.TrimSpace(existingRelatedID.String) != "" {
			val := existingRelatedID.String
			finalRelatedID = sql.NullString{String: val, Valid: true}
			relatedIDOut = &val
		}
		finalAccessCount = existingAccessCount
		if existingLastAccessedAt.Valid && existingLastAccessedAt.String != "" {
			val := existingLastAccessedAt.String
			finalLastAccessedAt = &val
		}
	}

	if finalValidAt != "" && finalInvalidAt != "" && finalInvalidAt < finalValidAt {
		return UpsertResult{}, false, validationErr("invalid_at must be greater than or equal to valid_at")
	}

	var supersededInvalidAt string
	if supersedesID != "" {
		if supersedesID == memID {
			return UpsertResult{}, false, validationErr("supersedes_id cannot reference the same memory")
		}
		var (
			targetValidAt   sql.NullString
			targetCreatedAt string
		)
		if err := tx.QueryRowContext(
			ctx,
			"SELECT valid_at, created_at FROM memories WHERE id = ?",
			supersedesID,
		).Scan(&targetValidAt, &targetCreatedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return UpsertResult{}, false, ErrNotFound
			}
			return UpsertResult{}, false, fmt.Errorf("query superseded memory %q: %w", supersedesID, err)
		}
		supersededInvalidAt = finalValidAt
		if supersededInvalidAt == "" {
			supersededInvalidAt = now
		}
		targetEffectiveValid := targetCreatedAt
		if targetValidAt.Valid && targetValidAt.String != "" {
			targetEffectiveValid = targetValidAt.String
		}
		if targetEffectiveValid != "" && supersededInvalidAt < targetEffectiveValid {
			return UpsertResult{}, false, validationErr("invalid_at must be greater than or equal to superseded memory valid_at")
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE memories SET invalid_at = ? WHERE id = ?",
			supersededInvalidAt, supersedesID,
		); err != nil {
			return UpsertResult{}, false, fmt.Errorf("supersede target memory %q: %w", supersedesID, err)
		}
		if !finalRelatedID.Valid || finalRelatedID.String == "" {
			val := supersedesID
			finalRelatedID = sql.NullString{String: val, Valid: true}
			relatedIDOut = &val
		}
	}

	var existingMem Memory
	if !created {
		var existingExpPtr *string
		if existingExpiresAt.Valid && existingExpiresAt.String != "" {
			val := existingExpiresAt.String
			existingExpPtr = &val
		}
		existingMem = Memory{
			ID:              memID,
			Bucket:          existingBucket,
			Scope:           existingScope,
			Title:           existingTitle,
			Content:         existingContent,
			Tags:            decodeTags(existingTagsJSON),
			SourceHarness:   existingHarness,
			OccurrenceCount: existingOcc,
			AccessCount:     existingAccessCount,
			LastAccessedAt:  finalLastAccessedAt,
			CreatedAt:       existingCreatedAt,
			UpdatedAt:       existingUpdatedAt,
			ExpiresAt:       existingExpPtr,
		}
	}

	if !created && deduped {
		logAction = "dedup_merge"
		finalTags = mergeTags(existingMem.Tags, tagsClean)
		if harnessClean == "unknown" && existingHarness != "" {
			finalHarness = existingHarness
		}
		loser := existingMem
		if strings.EqualFold(existingContent, contentClean) ||
			strings.Contains(existingContent, contentClean) ||
			utf8.RuneCountInString(strings.TrimSpace(existingContent)) > utf8.RuneCountInString(contentClean) {
			finalContent = existingContent
			if existingTitle != "" {
				finalTitle = existingTitle
			}
			loser = Memory{
				ID:              memID,
				Bucket:          in.Bucket,
				Scope:           scopeClean,
				Title:           titleClean,
				Content:         contentClean,
				Tags:            tagsClean,
				SourceHarness:   harnessClean,
				OccurrenceCount: 1,
				CreatedAt:       now,
				UpdatedAt:       now,
				ExpiresAt:       expiresAtOut,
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
			if err := archiveTx(ctx, tx, loser, ReasonDedupMerge, memID, now); err != nil {
				return UpsertResult{}, false, err
			}
		}
	}

	textChanged := !created && (existingTitle != finalTitle || existingContent != finalContent)
	if !created && !deduped {
		if textChanged || !slices.Equal(existingMem.Tags, finalTags) ||
			!sameStringPtr(existingMem.ExpiresAt, expiresAtOut) ||
			existingBucket != in.Bucket || existingScope != scopeClean {
			if err := archiveTx(ctx, tx, existingMem, ReasonOverwrite, "", now); err != nil {
				return UpsertResult{}, false, err
			}
		}
	}

	verifiedAtSQL := sql.NullString{String: finalVerifiedAt, Valid: finalVerifiedAt != ""}
	verifiedAtOut := &finalVerifiedAt

	var (
		validAtSQL    sql.NullString
		validAtOut    *string
		invalidAtSQL  sql.NullString
		invalidAtOut  *string
		archivedAtOut *string
	)
	if finalValidAt != "" {
		validAtSQL = sql.NullString{String: finalValidAt, Valid: true}
		v := finalValidAt
		validAtOut = &v
	}
	if finalInvalidAt != "" {
		invalidAtSQL = sql.NullString{String: finalInvalidAt, Valid: true}
		v := finalInvalidAt
		invalidAtOut = &v
	}
	if finalArchivedAt != "" {
		v := finalArchivedAt
		archivedAtOut = &v
	}

	tagsJSONBytes, err := json.Marshal(finalTags)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("marshal tags: %w", err)
	}
	tagsJSON := string(tagsJSONBytes)
	tagsText := strings.Join(finalTags, " ")

	finalMentions := ExtractMentions(finalTitle, finalContent)
	mentionsJSON, err := encodeMentions(finalMentions)
	if err != nil {
		return UpsertResult{}, false, fmt.Errorf("marshal mentions: %w", err)
	}
	mentionsText := strings.Join(finalMentions, " ")

	if err := ensureNamespaceTx(ctx, tx, in.Bucket, scopeClean, now); err != nil {
		return UpsertResult{}, false, err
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
				access_count, last_accessed_at, created_at, updated_at, expires_at, mentions,
				source_ref, author_profile, verified_at, related_id,
				tier, valid_at, invalid_at, archived_at,
				pinned, locked_until
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
			memID, in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, createdAt, now, expiresAtSQL, mentionsJSON,
			finalSourceRef, finalAuthorProfile, verifiedAtSQL, finalRelatedID,
			finalTier, validAtSQL, invalidAtSQL,
			boolToInt(finalPinned), finalLockedUntilSQL,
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
				updated_at = ?,
				expires_at = ?,
				mentions = ?,
				source_ref = ?,
				author_profile = ?,
				verified_at = ?,
				related_id = ?,
				tier = ?,
				valid_at = ?,
				invalid_at = ?,
				pinned = ?,
				locked_until = ?
			WHERE id = ?`,
			in.Bucket, scopeClean, finalTitle, finalContent, tagsJSON,
			finalHarness, finalEmbJSON, now, expiresAtSQL, mentionsJSON,
			finalSourceRef, finalAuthorProfile, verifiedAtSQL, finalRelatedID,
			finalTier, validAtSQL, invalidAtSQL,
			boolToInt(finalPinned), finalLockedUntilSQL, memID,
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
		"INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES (?, ?, ?, ?, ?, ?)",
		memID, finalTitle, finalContent, tagsText, scopeClean, mentionsText,
	); err != nil {
		return UpsertResult{}, false, fmt.Errorf("insert fts row: %w", err)
	}

	claimValidFrom := validTime(finalValidAt, createdAt)
	if textChanged && !validAtProvided {
		claimValidFrom = now
	}
	if err := syncMemoryClaimsTx(
		ctx, tx, memID, in.Bucket, scopeClean, finalTitle, finalContent,
		claimValidFrom, now, !validAtProvided,
	); err != nil {
		return UpsertResult{}, false, err
	}
	if supersedesID != "" {
		supSlots := make(slotSet)
		if err := supSlots.addMemoryTx(ctx, tx, supersedesID); err != nil {
			return UpsertResult{}, false, err
		}
		if err := reconcileSlotsTx(ctx, tx, supSlots, now); err != nil {
			return UpsertResult{}, false, err
		}
	}

	if err := logAccessTx(ctx, tx, memID, logAction, "", finalHarness, now); err != nil {
		return UpsertResult{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return UpsertResult{}, false, fmt.Errorf("commit upsert tx: %w", err)
	}

	s.putVectorCacheLocked(
		memID, in.Bucket, scopeClean, finalVec, finalTags,
		finalTier, createdAt, now, expiresAtOut, validAtOut, invalidAtOut, archivedAtOut,
		finalAccessCount, finalLastAccessedAt,
		finalPinned, finalLockedUntilOut,
	)
	if supersedesID != "" {
		s.updateVectorCacheInvalidAtLocked(supersedesID, supersededInvalidAt)
	}

	return UpsertResult{
		ID:              memID,
		Bucket:          in.Bucket,
		Scope:           scopeClean,
		Tier:            finalTier,
		Title:           finalTitle,
		Content:         finalContent,
		Tags:            finalTags,
		SourceHarness:   finalHarness,
		SourceRef:       finalSourceRef,
		AuthorProfile:   finalAuthorProfile,
		VerifiedAt:      verifiedAtOut,
		RelatedID:       relatedIDOut,
		ValidAt:         validAtOut,
		InvalidAt:       invalidAtOut,
		ArchivedAt:      archivedAtOut,
		Embedded:        finalEmbedded,
		Deduplicated:    deduped,
		DedupSimilarity: dedupSim,
		OccurrenceCount: occurrenceCount,
		CreatedAt:       createdAt,
		UpdatedAt:       now,
		ExpiresAt:       expiresAtOut,
		Mentions:        finalMentions,
		Pinned:          finalPinned,
		LockedUntil:     finalLockedUntilOut,
	}, created, nil
}

// SupersedeMemory marks an existing memory as invalid at invalidAt (defaulting
// to the store's current UTC timestamp) while preserving full history.
func (s *Store) SupersedeMemory(ctx context.Context, id string, invalidAt *string) (Memory, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, ErrNotFound
	}

	var (
		hasExplicitInvalidAt bool
		explicitInvalidAt    string
	)
	if invalidAt != nil {
		if trimmed := strings.TrimSpace(*invalidAt); trimmed != "" {
			normalized, err := normalizeTimestamp(trimmed, "invalid_at")
			if err != nil {
				return Memory{}, err
			}
			hasExplicitInvalidAt = true
			explicitInvalidAt = normalized
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	finalInvalidAt := explicitInvalidAt
	if !hasExplicitInvalidAt {
		finalInvalidAt = s.now().UTC().Format(time.RFC3339)
	}

	mem, err := scanMemoryRow(s.db.QueryRowContext(
		ctx,
		`SELECT `+memoryCols+` FROM memories WHERE id = ?`,
		memID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory %q for supersede: %w", memID, err)
	}

	effectiveValidAt := mem.CreatedAt
	if mem.ValidAt != nil && *mem.ValidAt != "" {
		effectiveValidAt = *mem.ValidAt
	}
	if effectiveValidAt != "" && finalInvalidAt < effectiveValidAt {
		return Memory{}, validationErr("invalid_at must be greater than or equal to valid_at")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, fmt.Errorf("begin supersede tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		"UPDATE memories SET invalid_at = ? WHERE id = ?",
		finalInvalidAt, memID,
	); err != nil {
		return Memory{}, fmt.Errorf("supersede memory %q: %w", memID, err)
	}
	slots := make(slotSet)
	if err := slots.addMemoryTx(ctx, tx, memID); err != nil {
		return Memory{}, err
	}
	if err := reconcileSlotsTx(ctx, tx, slots, s.now().UTC().Format(time.RFC3339)); err != nil {
		return Memory{}, err
	}
	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit supersede tx: %w", err)
	}

	s.updateVectorCacheInvalidAtLocked(memID, finalInvalidAt)
	mem.InvalidAt = &finalInvalidAt
	return mem, nil
}

// ArchiveInactive soft-archives active memories that have had no activity for
// at least inactiveDays (defaulting to DefaultArchiveInactiveDays = 90).
func (s *Store) ArchiveInactive(ctx context.Context, inactiveDays int) (ArchiveResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.archiveInactiveLocked(ctx, inactiveDays, s.now().UTC(), "")
}

// ArchiveInactiveAt soft-archives active memories relative to now (optionally
// restricted to bucket when non-empty).
func (s *Store) ArchiveInactiveAt(ctx context.Context, inactiveDays int, now time.Time, bucket string) (ArchiveResult, error) {
	bucketClean := strings.TrimSpace(bucket)
	if bucketClean != "" && !IsValidBucket(bucketClean) {
		return ArchiveResult{}, validationErr("bucket must be 'personal' or 'team'")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.now().UTC()
	}
	return s.archiveInactiveLocked(ctx, inactiveDays, now.UTC(), bucketClean)
}

func (s *Store) archiveInactiveLocked(ctx context.Context, inactiveDays int, nowTime time.Time, bucket string) (ArchiveResult, error) {
	if inactiveDays <= 0 {
		inactiveDays = DefaultArchiveInactiveDays
	}
	now := nowTime.Format(time.RFC3339)
	cutoff := nowTime.Add(-time.Duration(inactiveDays) * 24 * time.Hour).Format(time.RFC3339)

	where := `archived_at IS NULL
		AND (invalid_at IS NULL OR invalid_at > ?)
		AND COALESCE(NULLIF(last_accessed_at, ''), NULLIF(updated_at, ''), created_at) <= ?`
	args := []any{now, cutoff}
	if bucket != "" {
		where += " AND bucket = ?"
		args = append(args, bucket)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ArchiveResult{}, fmt.Errorf("begin archive tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, "SELECT id FROM memories WHERE "+where+" ORDER BY id ASC", args...)
	if err != nil {
		return ArchiveResult{}, fmt.Errorf("query inactive memories: %w", err)
	}
	archivedIDs := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return ArchiveResult{}, fmt.Errorf("scan inactive memory id: %w", err)
		}
		archivedIDs = append(archivedIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return ArchiveResult{}, fmt.Errorf("iterate inactive memory ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return ArchiveResult{}, fmt.Errorf("close inactive memory rows: %w", err)
	}

	if len(archivedIDs) > 0 {
		updateArgs := make([]any, 0, len(args)+1)
		updateArgs = append(updateArgs, now)
		updateArgs = append(updateArgs, args...)
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET archived_at = ? WHERE "+where, updateArgs...); err != nil {
			return ArchiveResult{}, fmt.Errorf("archive inactive memories: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return ArchiveResult{}, fmt.Errorf("commit archive tx: %w", err)
	}

	for _, id := range archivedIDs {
		s.updateVectorCacheArchivedAtLocked(id, now)
	}

	return ArchiveResult{
		ArchivedCount: len(archivedIDs),
		ArchivedIDs:   archivedIDs,
		Cutoff:        cutoff,
		InactiveDays:  inactiveDays,
	}, nil
}

// GetMemory fetches a single memory by ID and records a "get" access unless
// WithNoTrack(true) is passed.
func (s *Store) GetMemory(ctx context.Context, id, caller string, opts ...ReadOption) (Memory, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, ErrNotFound
	}
	cfg := resolveReadOptions(opts)

	if cfg.noTrack {
		s.mu.RLock()
		defer s.mu.RUnlock()
		now := s.now().UTC().Format(time.RFC3339)

		mem, err := scanMemoryRow(s.readDB.QueryRowContext(
			ctx,
			`SELECT `+memoryCols+`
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
	now := s.now().UTC().Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, fmt.Errorf("begin get tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mem, err := scanMemoryRow(tx.QueryRowContext(
		ctx,
		`SELECT `+memoryCols+`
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

	s.touchVectorCacheAccessLocked(memID, now)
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

	if cfg.noTrack {
		s.mu.RLock()
		defer s.mu.RUnlock()
		now := s.now().UTC().Format(time.RFC3339)

		memories := make([]Memory, 0, len(ids))
		missing := make([]string, 0)
		seen := make(map[string]bool, len(ids))

		for _, rawID := range ids {
			memID := strings.TrimSpace(rawID)
			if memID == "" || seen[memID] {
				continue
			}
			seen[memID] = true

			mem, err := scanMemoryRow(s.readDB.QueryRowContext(
				ctx,
				`SELECT `+memoryCols+`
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
	now := s.now().UTC().Format(time.RFC3339)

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
			`SELECT `+memoryCols+`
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

	for _, m := range memories {
		s.touchVectorCacheAccessLocked(m.ID, now)
	}

	return BatchResult{
		Count:    len(memories),
		Memories: memories,
		Missing:  missing,
	}, nil
}

// DeleteMemory deletes a memory from both memories and memories_fts.
func (s *Store) DeleteMemory(ctx context.Context, id string, opts ...DeleteOption) (bool, error) {
	_, deleted, err := s.DeleteMemoryReturning(ctx, id, opts...)
	return deleted, err
}

// DeleteMemoryReturning deletes a memory and returns its metadata before deletion.
func (s *Store) DeleteMemoryReturning(ctx context.Context, id string, opts ...DeleteOption) (Memory, bool, error) {
	memID := strings.TrimSpace(id)
	if memID == "" {
		return Memory{}, false, nil
	}
	cfg := resolveDeleteOptions(opts)

	s.mu.Lock()
	defer s.mu.Unlock()

	nowTime := s.now().UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, false, fmt.Errorf("begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mem, err := scanMemoryRow(tx.QueryRowContext(
		ctx,
		`SELECT `+memoryCols+`
		 FROM memories WHERE id = ?`,
		memID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, false, nil
	}
	if err != nil {
		return Memory{}, false, fmt.Errorf("query memory before delete: %w", err)
	}

	if mem.IsProtectedAt(nowTime) && !cfg.force {
		return Memory{}, false, newProtectedError(mem.ID, mem.Pinned, mem.LockedUntil, nowTime)
	}

	slots := make(slotSet)
	if err := removeMemoryClaimsTx(ctx, tx, memID, slots); err != nil {
		return Memory{}, false, err
	}
	if _, err := deleteRevisionsTx(ctx, tx, memID); err != nil {
		return Memory{}, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id = ?", memID); err != nil {
		return Memory{}, false, fmt.Errorf("delete memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memID); err != nil {
		return Memory{}, false, fmt.Errorf("delete fts row: %w", err)
	}
	if err := reconcileSlotsTx(ctx, tx, slots, nowTime.Format(time.RFC3339)); err != nil {
		return Memory{}, false, err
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

	query := `SELECT ` + memoryCols + `, embedding_json
	          FROM memories`
	var args []any
	if bucket != "" {
		query += " WHERE bucket = ?"
		args = append(args, bucket)
	}
	query += " ORDER BY updated_at DESC, id ASC"

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.readDB.QueryContext(ctx, query, args...)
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
			expiresAt      sql.NullString
			mentionsJSON   sql.NullString
			verifiedAt     sql.NullString
			relatedID      sql.NullString
			validAt        sql.NullString
			invalidAt      sql.NullString
			archivedAt     sql.NullString
			pinnedInt      int
			lockedUntil    sql.NullString
			embJSON        sql.NullString
		)
		if err := rows.Scan(
			&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
			&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
			&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &mentionsJSON,
			&m.SourceRef, &m.AuthorProfile, &verifiedAt, &relatedID,
			&m.Tier, &validAt, &invalidAt, &archivedAt,
			&pinnedInt, &lockedUntil, &embJSON,
		); err != nil {
			return nil, fmt.Errorf("scan memory with embedding: %w", err)
		}
		if m.Tier == "" {
			m.Tier = DefaultTier
		}
		m.Tags = decodeTags(tagsJSON)
		m.Mentions = decodeMentions(mentionsJSON.String)
		m.Pinned = pinnedInt != 0
		if lastAccessedAt.Valid && lastAccessedAt.String != "" {
			val := lastAccessedAt.String
			m.LastAccessedAt = &val
		}
		if expiresAt.Valid && expiresAt.String != "" {
			val := expiresAt.String
			m.ExpiresAt = &val
		}
		if verifiedAt.Valid && verifiedAt.String != "" {
			val := verifiedAt.String
			m.VerifiedAt = &val
		}
		if relatedID.Valid && relatedID.String != "" {
			val := relatedID.String
			m.RelatedID = &val
		}
		if validAt.Valid && validAt.String != "" {
			val := validAt.String
			m.ValidAt = &val
		}
		if invalidAt.Valid && invalidAt.String != "" {
			val := invalidAt.String
			m.InvalidAt = &val
		}
		if archivedAt.Valid && archivedAt.String != "" {
			val := archivedAt.String
			m.ArchivedAt = &val
		}
		if lockedUntil.Valid && lockedUntil.String != "" {
			val := lockedUntil.String
			m.LockedUntil = &val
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

// ExportNonExpiredMemories returns a read-only, deterministically ordered
// export (ORDER BY created_at ASC, id ASC) of all non-expired memories
// including their parsed embedding vectors if present.
func (s *Store) ExportNonExpiredMemories(ctx context.Context) ([]MemoryWithEmbedding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now().UTC().Format(time.RFC3339)
	query := `SELECT ` + memoryCols + `, embedding_json
	          FROM memories
	          WHERE expires_at IS NULL OR expires_at = '' OR expires_at > ?
	          ORDER BY created_at ASC, id ASC`

	rows, err := s.readDB.QueryContext(ctx, query, now)
	if err != nil {
		return nil, fmt.Errorf("export non-expired memories: %w", err)
	}
	defer rows.Close()

	var result []MemoryWithEmbedding
	for rows.Next() {
		var (
			m              Memory
			tagsJSON       string
			lastAccessedAt sql.NullString
			expiresAt      sql.NullString
			mentionsJSON   sql.NullString
			verifiedAt     sql.NullString
			relatedID      sql.NullString
			validAt        sql.NullString
			invalidAt      sql.NullString
			archivedAt     sql.NullString
			pinnedInt      int
			lockedUntil    sql.NullString
			embJSON        sql.NullString
		)
		if err := rows.Scan(
			&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
			&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
			&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &mentionsJSON,
			&m.SourceRef, &m.AuthorProfile, &verifiedAt, &relatedID,
			&m.Tier, &validAt, &invalidAt, &archivedAt,
			&pinnedInt, &lockedUntil, &embJSON,
		); err != nil {
			return nil, fmt.Errorf("scan exported memory: %w", err)
		}
		if m.Tier == "" {
			m.Tier = DefaultTier
		}
		m.Tags = decodeTags(tagsJSON)
		m.Mentions = decodeMentions(mentionsJSON.String)
		m.Pinned = pinnedInt != 0
		if lastAccessedAt.Valid && lastAccessedAt.String != "" {
			val := lastAccessedAt.String
			m.LastAccessedAt = &val
		}
		if expiresAt.Valid && expiresAt.String != "" {
			val := expiresAt.String
			m.ExpiresAt = &val
		}
		if verifiedAt.Valid && verifiedAt.String != "" {
			val := verifiedAt.String
			m.VerifiedAt = &val
		}
		if relatedID.Valid && relatedID.String != "" {
			val := relatedID.String
			m.RelatedID = &val
		}
		if validAt.Valid && validAt.String != "" {
			val := validAt.String
			m.ValidAt = &val
		}
		if invalidAt.Valid && invalidAt.String != "" {
			val := invalidAt.String
			m.InvalidAt = &val
		}
		if archivedAt.Valid && archivedAt.String != "" {
			val := archivedAt.String
			m.ArchivedAt = &val
		}
		if lockedUntil.Valid && lockedUntil.String != "" {
			val := lockedUntil.String
			m.LockedUntil = &val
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
		return nil, fmt.Errorf("iterate exported memories: %w", err)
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

	mentions := ExtractMentions(titleClean, contentClean)
	mentionsJSON, err := encodeMentions(mentions)
	if err != nil {
		return Memory{}, fmt.Errorf("marshal mentions: %w", err)
	}
	mentionsText := strings.Join(mentions, " ")

	var lastAcc sql.NullString
	if lastAccessedAt != nil && strings.TrimSpace(*lastAccessedAt) != "" {
		lastAcc = sql.NullString{String: strings.TrimSpace(*lastAccessedAt), Valid: true}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	nowTime := s.now().UTC()
	now := nowTime.Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Memory{}, fmt.Errorf("begin consolidated update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	mem, err := scanMemoryRow(tx.QueryRowContext(
		ctx,
		`SELECT `+memoryCols+`
		 FROM memories WHERE id = ?`,
		memID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory for consolidation: %w", err)
	}
	if mem.IsProtectedAt(nowTime) {
		return Memory{}, newProtectedError(mem.ID, mem.Pinned, mem.LockedUntil, nowTime)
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
				updated_at = ?,
				mentions = ?
			WHERE id = ?`,
			titleClean, contentClean, tagsJSON, newEmbJSON,
			occurrenceCount, accessCount, lastAcc, now, mentionsJSON, memID,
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
				updated_at = ?,
				mentions = ?
			WHERE id = ?`,
			titleClean, contentClean, tagsJSON,
			occurrenceCount, accessCount, lastAcc, now, mentionsJSON, memID,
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
		"INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES (?, ?, ?, ?, ?, ?)",
		memID, titleClean, contentClean, tagsText, mem.Scope, mentionsText,
	); err != nil {
		return Memory{}, fmt.Errorf("insert fts row: %w", err)
	}

	consolValidFrom := validTime(ptrStrValue(mem.ValidAt), mem.CreatedAt)
	if mem.Title != titleClean || mem.Content != contentClean {
		if err := archiveTx(ctx, tx, mem, ReasonRewrite, "", now); err != nil {
			return Memory{}, err
		}
		consolValidFrom = now
	}
	if err := syncMemoryClaimsTx(
		ctx, tx, memID, mem.Bucket, mem.Scope, titleClean, contentClean,
		consolValidFrom, now, true,
	); err != nil {
		return Memory{}, err
	}

	if err := tx.Commit(); err != nil {
		return Memory{}, fmt.Errorf("commit consolidated update tx: %w", err)
	}

	var updatedLastAcc *string
	if lastAcc.Valid {
		val := lastAcc.String
		updatedLastAcc = &val
	}

	if hasNewEmb {
		s.putVectorCacheLocked(
			memID, mem.Bucket, mem.Scope, newVec, tagsClean,
			mem.Tier, mem.CreatedAt, now, mem.ExpiresAt, mem.ValidAt, mem.InvalidAt, mem.ArchivedAt,
			accessCount, updatedLastAcc,
			mem.Pinned, mem.LockedUntil,
		)
	} else {
		s.updateVectorCacheMetaLocked(
			memID, tagsClean, mem.Tier, now, mem.ExpiresAt, mem.ValidAt, mem.InvalidAt, mem.ArchivedAt,
			accessCount, updatedLastAcc,
		)
	}

	mem.Title = titleClean
	mem.Content = contentClean
	mem.Tags = tagsClean
	mem.Mentions = mentions
	mem.OccurrenceCount = occurrenceCount
	mem.AccessCount = accessCount
	mem.LastAccessedAt = updatedLastAcc
	mem.UpdatedAt = now
	return mem, nil
}

// UpdateMemoryAccessCount updates a memory's access_count in place without
// modifying updated_at or last_accessed_at (used for staleness decay).
func (s *Store) UpdateMemoryAccessCount(ctx context.Context, id string, accessCount int) error {
	if accessCount < 0 {
		accessCount = 0
	}
	memID := strings.TrimSpace(id)
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(
		ctx,
		"UPDATE memories SET access_count = ? WHERE id = ?",
		accessCount, memID,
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
	s.setVectorCacheAccessCountLocked(memID, accessCount)
	return nil
}

// DeleteExpired removes all memories whose expires_at is in the past.
// It also removes their FTS entries and access_log rows.
func (s *Store) DeleteExpired(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC().Format(time.RFC3339)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin cleanup tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Get IDs of expired, unprotected memories for FTS cleanup.
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM memories
		 WHERE expires_at IS NOT NULL AND expires_at <= ?
		   AND pinned = 0 AND (locked_until IS NULL OR locked_until = '' OR locked_until <= ?)`,
		now, now,
	)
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

	// Delete claims, revisions, FTS entries, access logs, and memories.
	slots := make(slotSet)
	for _, id := range ids {
		if err := removeMemoryClaimsTx(ctx, tx, id, slots); err != nil {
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
		`DELETE FROM memories
		 WHERE expires_at IS NOT NULL AND expires_at <= ?
		   AND pinned = 0 AND (locked_until IS NULL OR locked_until = '' OR locked_until <= ?)`,
		now, now,
	)
	if err != nil {
		return 0, fmt.Errorf("delete expired memories: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("check expired rows affected: %w", err)
	}
	if err := reconcileSlotsTx(ctx, tx, slots, now); err != nil {
		return 0, err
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

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMemoryRow(scanner rowScanner) (Memory, error) {
	var (
		m              Memory
		tagsJSON       string
		lastAccessedAt sql.NullString
		expiresAt      sql.NullString
		mentionsJSON   sql.NullString
		verifiedAt     sql.NullString
		relatedID      sql.NullString
		validAt        sql.NullString
		invalidAt      sql.NullString
		archivedAt     sql.NullString
		pinnedInt      int
		lockedUntil    sql.NullString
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
		&mentionsJSON,
		&m.SourceRef,
		&m.AuthorProfile,
		&verifiedAt,
		&relatedID,
		&m.Tier,
		&validAt,
		&invalidAt,
		&archivedAt,
		&pinnedInt,
		&lockedUntil,
	)
	if err != nil {
		return Memory{}, err
	}
	if m.Tier == "" {
		m.Tier = DefaultTier
	}
	m.Tags = decodeTags(tagsJSON)
	m.Mentions = decodeMentions(mentionsJSON.String)
	m.Pinned = pinnedInt != 0
	if lastAccessedAt.Valid && lastAccessedAt.String != "" {
		val := lastAccessedAt.String
		m.LastAccessedAt = &val
	}
	if expiresAt.Valid && expiresAt.String != "" {
		val := expiresAt.String
		m.ExpiresAt = &val
	}
	if verifiedAt.Valid && verifiedAt.String != "" {
		val := verifiedAt.String
		m.VerifiedAt = &val
	}
	if relatedID.Valid && relatedID.String != "" {
		val := relatedID.String
		m.RelatedID = &val
	}
	if validAt.Valid && validAt.String != "" {
		val := validAt.String
		m.ValidAt = &val
	}
	if invalidAt.Valid && invalidAt.String != "" {
		val := invalidAt.String
		m.InvalidAt = &val
	}
	if archivedAt.Valid && archivedAt.String != "" {
		val := archivedAt.String
		m.ArchivedAt = &val
	}
	if lockedUntil.Valid && lockedUntil.String != "" {
		val := lockedUntil.String
		m.LockedUntil = &val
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
