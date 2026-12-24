package tenant

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
	_ "modernc.org/sqlite"
)

const (
	// DefaultMaxMemories is the default per-tenant memory quota.
	DefaultMaxMemories = 1000

	// DefaultRateLimitRPM is the default per-tenant request rate limit (requests/min).
	DefaultRateLimitRPM = 60

	// DefaultRateLimitBurst is the default per-tenant token bucket burst capacity.
	DefaultRateLimitBurst = 20

	// APIKeyPrefix is the required prefix for all tenant API keys.
	APIKeyPrefix = "holt_sk_"

	apiKeyRandomBytes = 32
	apiKeyPrefixLen   = 16
	apiKeyIDBytes     = 12
)

var (
	// ErrInvalidTenantID indicates a tenant ID failed strict validation.
	ErrInvalidTenantID = errors.New("invalid tenant id: must match ^[a-z0-9][a-z0-9_-]{0,62}$")

	// ErrTenantNotFound indicates a tenant does not exist in the registry.
	ErrTenantNotFound = errors.New("tenant not found")

	// ErrTenantExists indicates a tenant with the given ID already exists.
	ErrTenantExists = errors.New("tenant already exists")

	// ErrTenantDisabled indicates the authenticated tenant is disabled.
	ErrTenantDisabled = errors.New("tenant is disabled")

	// ErrInvalidAPIKey indicates an API key is missing, malformed, or unknown.
	ErrInvalidAPIKey = errors.New("invalid api key")

	// ErrAPIKeyRevoked indicates the API key has been revoked.
	ErrAPIKeyRevoked = errors.New("api key revoked")

	// ErrAPIKeyNotFound indicates the requested API key does not exist.
	ErrAPIKeyNotFound = errors.New("api key not found")

	// ErrManagerClosed indicates the tenant manager has been closed.
	ErrManagerClosed = errors.New("tenant manager is closed")

	tenantIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
)

// ValidationError indicates invalid caller-supplied tenant or key parameters.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

func validationErr(msg string) error {
	return &ValidationError{Message: msg}
}

// ValidateTenantID validates id against ^[a-z0-9][a-z0-9_-]{0,62}$ to prevent path traversal.
func ValidateTenantID(id string) error {
	if !tenantIDPattern.MatchString(id) {
		return ErrInvalidTenantID
	}
	return nil
}

// Config configures a multi-tenant Manager.
type Config struct {
	TenantsDir         string
	Embedder           embed.Embedder
	DefaultMaxMemories int
	DefaultUnlimited   bool
	DefaultRPM         int
	DefaultBurst       int
}

// Tenant represents a tenant record in registry.db.
type Tenant struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Plan           string `json:"plan"`
	MaxMemories    int    `json:"max_memories"`
	RateLimitRPM   int    `json:"rate_limit_rpm"`
	RateLimitBurst int    `json:"rate_limit_burst"`
	Disabled       bool   `json:"disabled"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// CreateTenantInput holds parameters for creating a new tenant.
type CreateTenantInput struct {
	ID             string
	Name           string
	Plan           string
	MaxMemories    *int
	RateLimitRPM   *int
	RateLimitBurst *int
}

// UpdateTenantInput holds optional fields to patch on an existing tenant.
type UpdateTenantInput struct {
	Name           *string
	Plan           *string
	MaxMemories    *int
	RateLimitRPM   *int
	RateLimitBurst *int
	Disabled       *bool
}

// APIKey represents a tenant API key record (never includes plaintext key or hash in JSON).
type APIKey struct {
	ID         string  `json:"id"`
	TenantID   string  `json:"tenant_id"`
	Name       string  `json:"name"`
	KeyPrefix  string  `json:"key_prefix"`
	RevokedAt  *string `json:"revoked_at"`
	LastUsedAt *string `json:"last_used_at"`
	CreatedAt  string  `json:"created_at"`
}

// APIKeyWithSecret is returned once when a new API key is created.
type APIKeyWithSecret struct {
	APIKey
	Key string `json:"key"`
}

// Usage reports per-tenant resource consumption.
type Usage struct {
	MemoryCount int   `json:"memory_count"`
	DBBytes     int64 `json:"db_bytes"`
	ActiveKeys  int   `json:"active_keys"`
}

// Manager manages the tenant registry database and a lazy pool of isolated per-tenant stores.
type Manager struct {
	tenantsDir         string
	dbsDir             string
	db                 *sql.DB
	embedder           embed.Embedder
	defaultMaxMemories int
	defaultRPM         int
	defaultBurst       int

	mu     sync.RWMutex
	stores map[string]*store.Store
	closed bool
}

// Open initializes the tenant registry database under cfg.TenantsDir and returns a Manager.
func Open(cfg Config) (*Manager, error) {
	dir := strings.TrimSpace(cfg.TenantsDir)
	if dir == "" {
		return nil, validationErr("tenants directory must not be empty")
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve tenants dir: %w", err)
	}
	dbsDir := filepath.Join(absDir, "dbs")
	if err := os.MkdirAll(dbsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create tenants directories: %w", err)
	}

	registryPath := filepath.Join(absDir, "registry.db")
	db, err := sql.Open("sqlite", registryPath)
	if err != nil {
		return nil, fmt.Errorf("open registry db: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	defaultMax := cfg.DefaultMaxMemories
	if defaultMax < 0 {
		defaultMax = 0
	} else if defaultMax == 0 && !cfg.DefaultUnlimited {
		defaultMax = DefaultMaxMemories
	}

	defaultRPM := cfg.DefaultRPM
	if defaultRPM <= 0 {
		defaultRPM = DefaultRateLimitRPM
	}

	defaultBurst := cfg.DefaultBurst
	if defaultBurst <= 0 {
		defaultBurst = DefaultRateLimitBurst
	}

	m := &Manager{
		tenantsDir:         absDir,
		dbsDir:             dbsDir,
		db:                 db,
		embedder:           cfg.Embedder,
		defaultMaxMemories: defaultMax,
		defaultRPM:         defaultRPM,
		defaultBurst:       defaultBurst,
		stores:             make(map[string]*store.Store),
	}

	if err := m.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return m, nil
}

func (m *Manager) initSchema() error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := m.db.Exec(p); err != nil {
			return fmt.Errorf("apply registry pragma %q: %w", p, err)
		}
	}

	ddl := []string{
		`CREATE TABLE IF NOT EXISTS tenants (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			plan TEXT NOT NULL DEFAULT 'free',
			max_memories INTEGER NOT NULL,
			rate_limit_rpm INTEGER NOT NULL,
			rate_limit_burst INTEGER NOT NULL,
			disabled INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS api_keys (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			key_prefix TEXT NOT NULL,
			key_hash TEXT NOT NULL UNIQUE,
			revoked_at TEXT,
			last_used_at TEXT,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_api_keys_tenant_id ON api_keys(tenant_id)`,
	}

	for _, stmt := range ddl {
		if _, err := m.db.Exec(stmt); err != nil {
			return fmt.Errorf("initialize registry schema: %w", err)
		}
	}
	return nil
}

// TenantsDir returns the absolute path to the tenants root directory.
func (m *Manager) TenantsDir() string {
	return m.tenantsDir
}

// TenantDBPath returns the isolated SQLite database path for a validated tenant ID.
func (m *Manager) TenantDBPath(tenantID string) (string, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return "", err
	}
	p := filepath.Join(m.dbsDir, tenantID+".db")
	clean := filepath.Clean(p)
	if filepath.Dir(clean) != m.dbsDir {
		return "", ErrInvalidTenantID
	}
	return clean, nil
}

// Close closes all open tenant stores and the registry database.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil
	}
	m.closed = true

	var errs []error
	for id, st := range m.stores {
		if err := st.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close tenant store %q: %w", id, err))
		}
		delete(m.stores, id)
	}
	if err := m.db.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close registry db: %w", err))
	}
	return errors.Join(errs...)
}

// GetStore returns the isolated *store.Store for tenantID, opening it lazily on first access.
func (m *Manager) GetStore(tenantID string) (*store.Store, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return nil, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrManagerClosed
	}
	if st, ok := m.stores[tenantID]; ok {
		m.mu.RUnlock()
		return st, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return nil, ErrManagerClosed
	}
	if st, ok := m.stores[tenantID]; ok {
		return st, nil
	}

	exists, err := m.tenantExistsLocked(tenantID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrTenantNotFound
	}

	dbPath, err := m.TenantDBPath(tenantID)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(dbPath, m.embedder)
	if err != nil {
		return nil, fmt.Errorf("open tenant store %q: %w", tenantID, err)
	}
	m.stores[tenantID] = st
	return st, nil
}

// CreateTenant inserts a new tenant into the registry.
func (m *Manager) CreateTenant(in CreateTenantInput) (*Tenant, error) {
	if err := ValidateTenantID(in.ID); err != nil {
		return nil, err
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = in.ID
	}
	plan := strings.TrimSpace(in.Plan)
	if plan == "" {
		plan = "free"
	}

	maxMemories := m.defaultMaxMemories
	if in.MaxMemories != nil {
		if *in.MaxMemories < 0 {
			return nil, validationErr("max_memories must be >= 0")
		}
		maxMemories = *in.MaxMemories
	}

	rpm := m.defaultRPM
	if in.RateLimitRPM != nil {
		if *in.RateLimitRPM < 0 {
			return nil, validationErr("rate_limit_rpm must be >= 0")
		}
		rpm = *in.RateLimitRPM
	}

	burst := m.defaultBurst
	if in.RateLimitBurst != nil {
		if *in.RateLimitBurst < 0 {
			return nil, validationErr("rate_limit_burst must be >= 0")
		}
		burst = *in.RateLimitBurst
	}

	now := store.UTCNowISO()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	_, err := m.db.Exec(
		`INSERT INTO tenants (
			id, name, plan, max_memories, rate_limit_rpm, rate_limit_burst, disabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		in.ID, name, plan, maxMemories, rpm, burst, now, now,
	)
	if err != nil {
		if isUniqueConstraintError(err) {
			return nil, ErrTenantExists
		}
		return nil, fmt.Errorf("insert tenant: %w", err)
	}

	return &Tenant{
		ID:             in.ID,
		Name:           name,
		Plan:           plan,
		MaxMemories:    maxMemories,
		RateLimitRPM:   rpm,
		RateLimitBurst: burst,
		Disabled:       false,
		CreatedAt:      now,
		UpdatedAt:      now,
	}, nil
}

// GetTenant retrieves a single tenant by ID.
func (m *Manager) GetTenant(id string) (*Tenant, error) {
	if err := ValidateTenantID(id); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	return m.getTenantLocked(id)
}

// ListTenants returns all tenants ordered by creation time and ID.
func (m *Manager) ListTenants() ([]Tenant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	rows, err := m.db.Query(
		`SELECT id, name, plan, max_memories, rate_limit_rpm, rate_limit_burst, disabled, created_at, updated_at
		 FROM tenants ORDER BY created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
	}
	defer rows.Close()

	tenants := make([]Tenant, 0)
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, fmt.Errorf("scan tenant: %w", err)
		}
		tenants = append(tenants, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tenants: %w", err)
	}
	return tenants, nil
}

// UpdateTenant applies partial updates to an existing tenant.
func (m *Manager) UpdateTenant(id string, in UpdateTenantInput) (*Tenant, error) {
	if err := ValidateTenantID(id); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	t, err := m.getTenantLocked(id)
	if err != nil {
		return nil, err
	}

	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, validationErr("name must not be empty")
		}
		t.Name = trimmed
	}
	if in.Plan != nil {
		trimmed := strings.TrimSpace(*in.Plan)
		if trimmed == "" {
			return nil, validationErr("plan must not be empty")
		}
		t.Plan = trimmed
	}
	if in.MaxMemories != nil {
		if *in.MaxMemories < 0 {
			return nil, validationErr("max_memories must be >= 0")
		}
		t.MaxMemories = *in.MaxMemories
	}
	if in.RateLimitRPM != nil {
		if *in.RateLimitRPM < 0 {
			return nil, validationErr("rate_limit_rpm must be >= 0")
		}
		t.RateLimitRPM = *in.RateLimitRPM
	}
	if in.RateLimitBurst != nil {
		if *in.RateLimitBurst < 0 {
			return nil, validationErr("rate_limit_burst must be >= 0")
		}
		t.RateLimitBurst = *in.RateLimitBurst
	}
	if in.Disabled != nil {
		t.Disabled = *in.Disabled
	}

	t.UpdatedAt = store.UTCNowISO()
	disabledInt := 0
	if t.Disabled {
		disabledInt = 1
	}

	_, err = m.db.Exec(
		`UPDATE tenants SET
			name = ?,
			plan = ?,
			max_memories = ?,
			rate_limit_rpm = ?,
			rate_limit_burst = ?,
			disabled = ?,
			updated_at = ?
		 WHERE id = ?`,
		t.Name, t.Plan, t.MaxMemories, t.RateLimitRPM, t.RateLimitBurst, disabledInt, t.UpdatedAt, t.ID,
	)
	if err != nil {
		return nil, fmt.Errorf("update tenant: %w", err)
	}
	return t, nil
}

// DeleteTenant removes a tenant and its API keys from the registry, closes any
// open store handle, and removes its SQLite DB + WAL/SHM files from disk.
func (m *Manager) DeleteTenant(id string) error {
	if err := ValidateTenantID(id); err != nil {
		return err
	}

	dbPath, err := m.TenantDBPath(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrManagerClosed
	}

	res, err := m.db.Exec("DELETE FROM tenants WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete tenant: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check tenant delete rows affected: %w", err)
	}
	if affected == 0 {
		return ErrTenantNotFound
	}

	var errs []error
	if st, ok := m.stores[id]; ok {
		if err := st.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close tenant store %q: %w", id, err))
		}
		delete(m.stores, id)
	}

	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

// CreateAPIKey generates a new cryptographically random API key for tenantID.
// The plaintext key is returned once in the result; only its prefix and SHA-256 hash are stored.
func (m *Manager) CreateAPIKey(tenantID, name string) (*APIKeyWithSecret, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return nil, err
	}

	cleanName := strings.TrimSpace(name)
	if cleanName == "" {
		cleanName = "default"
	}

	rawKey, err := generateAPIKey()
	if err != nil {
		return nil, err
	}
	keyID, err := generateKeyID()
	if err != nil {
		return nil, err
	}
	keyPrefix := rawKey[:apiKeyPrefixLen]
	keyHash := hashAPIKey(rawKey)
	now := store.UTCNowISO()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	exists, err := m.tenantExistsLocked(tenantID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrTenantNotFound
	}

	_, err = m.db.Exec(
		`INSERT INTO api_keys (id, tenant_id, name, key_prefix, key_hash, revoked_at, last_used_at, created_at)
		 VALUES (?, ?, ?, ?, ?, NULL, NULL, ?)`,
		keyID, tenantID, cleanName, keyPrefix, keyHash, now,
	)
	if err != nil {
		return nil, fmt.Errorf("insert api key: %w", err)
	}

	return &APIKeyWithSecret{
		APIKey: APIKey{
			ID:        keyID,
			TenantID:  tenantID,
			Name:      cleanName,
			KeyPrefix: keyPrefix,
			CreatedAt: now,
		},
		Key: rawKey,
	}, nil
}

// ListAPIKeys returns all API keys belonging to tenantID.
func (m *Manager) ListAPIKeys(tenantID string) ([]APIKey, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return nil, ErrManagerClosed
	}

	exists, err := m.tenantExistsLocked(tenantID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrTenantNotFound
	}

	rows, err := m.db.Query(
		`SELECT id, tenant_id, name, key_prefix, revoked_at, last_used_at, created_at
		 FROM api_keys WHERE tenant_id = ? ORDER BY created_at ASC, id ASC`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	defer rows.Close()

	keys := make([]APIKey, 0)
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, fmt.Errorf("scan api key: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate api keys: %w", err)
	}
	return keys, nil
}

// RevokeAPIKey marks an API key as revoked.
func (m *Manager) RevokeAPIKey(tenantID, keyID string) error {
	if err := ValidateTenantID(tenantID); err != nil {
		return err
	}
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return ErrAPIKeyNotFound
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrManagerClosed
	}

	exists, err := m.tenantExistsLocked(tenantID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrTenantNotFound
	}

	var revokedAt sql.NullString
	err = m.db.QueryRow(
		"SELECT revoked_at FROM api_keys WHERE id = ? AND tenant_id = ?",
		keyID, tenantID,
	).Scan(&revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAPIKeyNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup api key: %w", err)
	}
	if revokedAt.Valid && revokedAt.String != "" {
		return nil
	}

	now := store.UTCNowISO()
	if _, err := m.db.Exec(
		"UPDATE api_keys SET revoked_at = ? WHERE id = ? AND tenant_id = ?",
		now, keyID, tenantID,
	); err != nil {
		return fmt.Errorf("revoke api key: %w", err)
	}
	return nil
}

// Authenticate validates a plaintext bearer token against the SHA-256 hash stored in registry.db.
// It rejects unknown tokens, revoked keys, and disabled tenants, and updates last_used_at on success.
func (m *Manager) Authenticate(token string) (*Tenant, *APIKey, error) {
	if !strings.HasPrefix(token, APIKeyPrefix) || len(token) != len(APIKeyPrefix)+apiKeyRandomBytes*2 {
		return nil, nil, ErrInvalidAPIKey
	}
	keyHash := hashAPIKey(token)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, ErrManagerClosed
	}

	var (
		t           Tenant
		disabledInt int
		k           APIKey
		revokedAt   sql.NullString
		lastUsedAt  sql.NullString
	)
	err := m.db.QueryRow(
		`SELECT
			t.id, t.name, t.plan, t.max_memories, t.rate_limit_rpm, t.rate_limit_burst,
			t.disabled, t.created_at, t.updated_at,
			k.id, k.tenant_id, k.name, k.key_prefix, k.revoked_at, k.last_used_at, k.created_at
		 FROM api_keys k
		 JOIN tenants t ON t.id = k.tenant_id
		 WHERE k.key_hash = ?`,
		keyHash,
	).Scan(
		&t.ID, &t.Name, &t.Plan, &t.MaxMemories, &t.RateLimitRPM, &t.RateLimitBurst,
		&disabledInt, &t.CreatedAt, &t.UpdatedAt,
		&k.ID, &k.TenantID, &k.Name, &k.KeyPrefix, &revokedAt, &lastUsedAt, &k.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrInvalidAPIKey
	}
	if err != nil {
		return nil, nil, fmt.Errorf("authenticate api key: %w", err)
	}

	t.Disabled = disabledInt != 0
	if revokedAt.Valid && revokedAt.String != "" {
		val := revokedAt.String
		k.RevokedAt = &val
		return nil, nil, ErrAPIKeyRevoked
	}
	if t.Disabled {
		return nil, nil, ErrTenantDisabled
	}

	now := store.UTCNowISO()
	if _, err := m.db.Exec("UPDATE api_keys SET last_used_at = ? WHERE id = ?", now, k.ID); err != nil {
		return nil, nil, fmt.Errorf("update api key last_used_at: %w", err)
	}
	k.LastUsedAt = &now
	return &t, &k, nil
}

// TenantUsage returns memory count, SQLite file byte size, and active API key count for tenantID.
func (m *Manager) TenantUsage(tenantID string) (*Usage, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return nil, err
	}

	dbPath, err := m.TenantDBPath(tenantID)
	if err != nil {
		return nil, err
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil, ErrManagerClosed
	}
	exists, err := m.tenantExistsLocked(tenantID)
	if err != nil {
		m.mu.RUnlock()
		return nil, err
	}
	if !exists {
		m.mu.RUnlock()
		return nil, ErrTenantNotFound
	}

	var activeKeys int
	if err := m.db.QueryRow(
		"SELECT COUNT(*) FROM api_keys WHERE tenant_id = ? AND revoked_at IS NULL",
		tenantID,
	).Scan(&activeKeys); err != nil {
		m.mu.RUnlock()
		return nil, fmt.Errorf("count active api keys: %w", err)
	}
	openStore := m.stores[tenantID]
	m.mu.RUnlock()

	var memoryCount int
	if openStore != nil {
		cnt, err := openStore.Count(context.Background())
		if err != nil {
			return nil, fmt.Errorf("count tenant memories: %w", err)
		}
		memoryCount = cnt
	} else if _, statErr := os.Stat(dbPath); statErr == nil {
		st, err := m.GetStore(tenantID)
		if err != nil {
			return nil, err
		}
		cnt, err := st.Count(context.Background())
		if err != nil {
			return nil, fmt.Errorf("count tenant memories: %w", err)
		}
		memoryCount = cnt
	}

	var dbBytes int64
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if info, err := os.Stat(p); err == nil {
			dbBytes += info.Size()
		}
	}

	return &Usage{
		MemoryCount: memoryCount,
		DBBytes:     dbBytes,
		ActiveKeys:  activeKeys,
	}, nil
}

// StartCleanup runs periodic expired-memory cleanup across all open tenant stores until ctx is cancelled.
func (m *Manager) StartCleanup(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.mu.RLock()
				snapshot := make(map[string]*store.Store, len(m.stores))
				for id, st := range m.stores {
					snapshot[id] = st
				}
				m.mu.RUnlock()

				for id, st := range snapshot {
					deleted, err := st.DeleteExpired(ctx)
					if err != nil {
						if logger != nil {
							logger.Error("cleanup expired tenant memories", "tenant_id", id, "err", err)
						}
					} else if deleted > 0 && logger != nil {
						logger.Info("cleaned up expired tenant memories", "tenant_id", id, "deleted", deleted)
					}
				}
			}
		}
	}()
}

func (m *Manager) getTenantLocked(id string) (*Tenant, error) {
	row := m.db.QueryRow(
		`SELECT id, name, plan, max_memories, rate_limit_rpm, rate_limit_burst, disabled, created_at, updated_at
		 FROM tenants WHERE id = ?`,
		id,
	)
	t, err := scanTenant(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTenantNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query tenant %q: %w", id, err)
	}
	return &t, nil
}

func (m *Manager) tenantExistsLocked(id string) (bool, error) {
	var one int
	err := m.db.QueryRow("SELECT 1 FROM tenants WHERE id = ?", id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check tenant %q exists: %w", id, err)
	}
	return true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTenant(s rowScanner) (Tenant, error) {
	var (
		t           Tenant
		disabledInt int
	)
	if err := s.Scan(
		&t.ID,
		&t.Name,
		&t.Plan,
		&t.MaxMemories,
		&t.RateLimitRPM,
		&t.RateLimitBurst,
		&disabledInt,
		&t.CreatedAt,
		&t.UpdatedAt,
	); err != nil {
		return Tenant{}, err
	}
	t.Disabled = disabledInt != 0
	return t, nil
}

func scanAPIKey(s rowScanner) (APIKey, error) {
	var (
		k          APIKey
		revokedAt  sql.NullString
		lastUsedAt sql.NullString
	)
	if err := s.Scan(
		&k.ID,
		&k.TenantID,
		&k.Name,
		&k.KeyPrefix,
		&revokedAt,
		&lastUsedAt,
		&k.CreatedAt,
	); err != nil {
		return APIKey{}, err
	}
	if revokedAt.Valid && revokedAt.String != "" {
		val := revokedAt.String
		k.RevokedAt = &val
	}
	if lastUsedAt.Valid && lastUsedAt.String != "" {
		val := lastUsedAt.String
		k.LastUsedAt = &val
	}
	return k, nil
}

func generateAPIKey() (string, error) {
	var buf [apiKeyRandomBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate api key: %w", err)
	}
	return APIKeyPrefix + hex.EncodeToString(buf[:]), nil
}

func generateKeyID() (string, error) {
	var buf [apiKeyIDBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate api key id: %w", err)
	}
	return "key_" + hex.EncodeToString(buf[:]), nil
}

func hashAPIKey(rawKey string) string {
	sum := sha256.Sum256([]byte(rawKey))
	return hex.EncodeToString(sum[:])
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}
