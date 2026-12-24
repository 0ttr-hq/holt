package tenant

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
	_ "modernc.org/sqlite"
)

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }
func boolPtr(v bool) *bool    { return &v }

func TestValidateTenantIDAndPathTraversal(t *testing.T) {
	valid := []string{
		"a",
		"0",
		"acme",
		"acme-corp",
		"tenant_01",
		"a1-b2_c3",
		strings.Repeat("a", 63),
	}
	for _, id := range valid {
		if err := ValidateTenantID(id); err != nil {
			t.Errorf("ValidateTenantID(%q) unexpected error: %v", id, err)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"../etc/passwd",
		"..\\windows",
		"foo/bar",
		"foo\\bar",
		"a..b",
		".hidden",
		"-leading-dash",
		"_leading-underscore",
		"UpperCase",
		"has space",
		"has.dot",
		"has:colon",
		"null\x00byte",
		strings.Repeat("a", 64),
	}
	for _, id := range invalid {
		if err := ValidateTenantID(id); !errors.Is(err, ErrInvalidTenantID) {
			t.Errorf("ValidateTenantID(%q) = %v, want ErrInvalidTenantID", id, err)
		}
	}

	dir := t.TempDir()
	mgr, err := Open(Config{TenantsDir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	for _, bad := range []string{"../escape", "foo/bar", "..", ".dot"} {
		if _, err := mgr.CreateTenant(CreateTenantInput{ID: bad, Name: "Bad"}); !errors.Is(err, ErrInvalidTenantID) {
			t.Errorf("CreateTenant(%q) = %v, want ErrInvalidTenantID", bad, err)
		}
		if _, err := mgr.GetStore(bad); !errors.Is(err, ErrInvalidTenantID) {
			t.Errorf("GetStore(%q) = %v, want ErrInvalidTenantID", bad, err)
		}
		if err := mgr.DeleteTenant(bad); !errors.Is(err, ErrInvalidTenantID) {
			t.Errorf("DeleteTenant(%q) = %v, want ErrInvalidTenantID", bad, err)
		}
	}
}

func TestRegistryWALAndTenantCRUD(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Open(Config{
		TenantsDir:         dir,
		DefaultMaxMemories: 500,
		DefaultRPM:         90,
		DefaultBurst:       15,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	// Verify registry.db exists and uses WAL mode.
	regPath := filepath.Join(dir, "registry.db")
	regDB, err := sql.Open("sqlite", regPath)
	if err != nil {
		t.Fatalf("open registry.db: %v", err)
	}
	defer regDB.Close()

	var journalMode string
	if err := regDB.QueryRow("PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("registry journal_mode=%q want wal", journalMode)
	}

	// Create tenant with defaults.
	t1, err := mgr.CreateTenant(CreateTenantInput{ID: "alpha", Name: "Alpha Inc"})
	if err != nil {
		t.Fatalf("CreateTenant alpha: %v", err)
	}
	if t1.Plan != "free" || t1.MaxMemories != 500 || t1.RateLimitRPM != 90 || t1.RateLimitBurst != 15 || t1.Disabled {
		t.Fatalf("unexpected defaults for alpha: %+v", t1)
	}

	// Duplicate tenant fails.
	if _, err := mgr.CreateTenant(CreateTenantInput{ID: "alpha", Name: "Dup"}); !errors.Is(err, ErrTenantExists) {
		t.Fatalf("duplicate CreateTenant err=%v want ErrTenantExists", err)
	}

	// Create second tenant with explicit overrides including 0 (unlimited).
	t2, err := mgr.CreateTenant(CreateTenantInput{
		ID:             "beta",
		Name:           "Beta LLC",
		Plan:           "enterprise",
		MaxMemories:    intPtr(0),
		RateLimitRPM:   intPtr(300),
		RateLimitBurst: intPtr(50),
	})
	if err != nil {
		t.Fatalf("CreateTenant beta: %v", err)
	}
	if t2.MaxMemories != 0 || t2.Plan != "enterprise" || t2.RateLimitRPM != 300 || t2.RateLimitBurst != 50 {
		t.Fatalf("unexpected beta: %+v", t2)
	}

	// GetTenant & ListTenants.
	got, err := mgr.GetTenant("alpha")
	if err != nil || got.Name != "Alpha Inc" {
		t.Fatalf("GetTenant alpha: %+v err=%v", got, err)
	}
	list, err := mgr.ListTenants()
	if err != nil || len(list) != 2 {
		t.Fatalf("ListTenants: len=%d err=%v", len(list), err)
	}

	// UpdateTenant.
	updated, err := mgr.UpdateTenant("alpha", UpdateTenantInput{
		Name:           strPtr("Alpha Corp"),
		Plan:           strPtr("pro"),
		MaxMemories:    intPtr(2000),
		RateLimitRPM:   intPtr(120),
		RateLimitBurst: intPtr(30),
		Disabled:       boolPtr(true),
	})
	if err != nil {
		t.Fatalf("UpdateTenant: %v", err)
	}
	if updated.Name != "Alpha Corp" || updated.Plan != "pro" || updated.MaxMemories != 2000 || !updated.Disabled {
		t.Fatalf("unexpected updated tenant: %+v", updated)
	}

	// Open store for alpha, write a memory so DB + WAL/SHM files exist on disk.
	st, err := mgr.GetStore("alpha")
	if err != nil {
		t.Fatalf("GetStore alpha: %v", err)
	}
	if _, _, err := st.UpsertMemory(context.Background(), store.UpsertInput{
		ID:      "m1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Note",
		Content: "Alpha secret",
	}); err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	// Add an API key to verify ON DELETE CASCADE.
	key, err := mgr.CreateAPIKey("alpha", "ci")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	dbPath, err := mgr.TenantDBPath("alpha")
	if err != nil {
		t.Fatalf("TenantDBPath: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected tenant DB file %s to exist: %v", dbPath, err)
	}

	// DeleteTenant removes DB + WAL/SHM files and cascades API keys.
	if err := mgr.DeleteTenant("alpha"); err != nil {
		t.Fatalf("DeleteTenant alpha: %v", err)
	}
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted, stat err=%v", p, err)
		}
	}

	if _, err := mgr.GetTenant("alpha"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("GetTenant after delete err=%v want ErrTenantNotFound", err)
	}
	if _, _, err := mgr.Authenticate(key.Key); !errors.Is(err, ErrInvalidAPIKey) {
		t.Fatalf("Authenticate after tenant delete err=%v want ErrInvalidAPIKey", err)
	}
}

func TestAPIKeysAuthenticationAndHashing(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Open(Config{TenantsDir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.CreateTenant(CreateTenantInput{ID: "acme", Name: "Acme"}); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	created, err := mgr.CreateAPIKey("acme", "prod-agent")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	keyRegex := regexp.MustCompile(`^holt_sk_[0-9a-f]{64}$`)
	if !keyRegex.MatchString(created.Key) {
		t.Fatalf("API key %q does not match ^holt_sk_[0-9a-f]{64}$", created.Key)
	}
	if created.KeyPrefix != created.Key[:16] {
		t.Fatalf("KeyPrefix=%q want %q", created.KeyPrefix, created.Key[:16])
	}

	// Verify only SHA-256 hash and prefix are stored in registry.db (no plaintext key).
	regDB, err := sql.Open("sqlite", filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("open registry.db: %v", err)
	}
	defer regDB.Close()

	var storedPrefix, storedHash string
	if err := regDB.QueryRow("SELECT key_prefix, key_hash FROM api_keys WHERE id = ?", created.ID).Scan(&storedPrefix, &storedHash); err != nil {
		t.Fatalf("query api_keys: %v", err)
	}
	sum := sha256.Sum256([]byte(created.Key))
	wantHash := hex.EncodeToString(sum[:])
	if storedHash != wantHash || storedPrefix != created.Key[:16] {
		t.Fatalf("stored prefix/hash mismatch: got (%q, %q) want (%q, %q)", storedPrefix, storedHash, created.Key[:16], wantHash)
	}

	// Authenticate succeeds and updates last_used_at.
	ten, key, err := mgr.Authenticate(created.Key)
	if err != nil {
		t.Fatalf("Authenticate valid key: %v", err)
	}
	if ten.ID != "acme" || key.ID != created.ID || key.LastUsedAt == nil || *key.LastUsedAt == "" {
		t.Fatalf("unexpected auth result: tenant=%+v key=%+v", ten, key)
	}

	// Invalid keys rejected.
	for _, bad := range []string{"", "wrong", "holt_sk_short", "holt_sk_" + strings.Repeat("0", 64)} {
		if _, _, err := mgr.Authenticate(bad); !errors.Is(err, ErrInvalidAPIKey) {
			t.Errorf("Authenticate(%q) = %v, want ErrInvalidAPIKey", bad, err)
		}
	}

	// Disabled tenant rejected.
	if _, err := mgr.UpdateTenant("acme", UpdateTenantInput{Disabled: boolPtr(true)}); err != nil {
		t.Fatalf("disable tenant: %v", err)
	}
	if _, _, err := mgr.Authenticate(created.Key); !errors.Is(err, ErrTenantDisabled) {
		t.Fatalf("Authenticate disabled tenant err=%v want ErrTenantDisabled", err)
	}

	// Re-enable tenant, then revoke key.
	if _, err := mgr.UpdateTenant("acme", UpdateTenantInput{Disabled: boolPtr(false)}); err != nil {
		t.Fatalf("re-enable tenant: %v", err)
	}
	if err := mgr.RevokeAPIKey("acme", created.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, _, err := mgr.Authenticate(created.Key); !errors.Is(err, ErrAPIKeyRevoked) {
		t.Fatalf("Authenticate revoked key err=%v want ErrAPIKeyRevoked", err)
	}

	// ListAPIKeys includes revoked_at and last_used_at.
	keys, err := mgr.ListAPIKeys("acme")
	if err != nil || len(keys) != 1 || keys[0].RevokedAt == nil || keys[0].LastUsedAt == nil {
		t.Fatalf("unexpected ListAPIKeys: %+v err=%v", keys, err)
	}
}

func TestLazyStorePoolConcurrencyAndUsage(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Open(Config{TenantsDir: dir})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.CreateTenant(CreateTenantInput{ID: "pool-t", Name: "Pool Tenant"}); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	k1, err := mgr.CreateAPIKey("pool-t", "k1")
	if err != nil {
		t.Fatalf("CreateAPIKey k1: %v", err)
	}
	if _, err := mgr.CreateAPIKey("pool-t", "k2"); err != nil {
		t.Fatalf("CreateAPIKey k2: %v", err)
	}

	// Before opening store, DB file does not exist and usage reports 0 memories, 0 bytes, 2 active keys.
	usage0, err := mgr.TenantUsage("pool-t")
	if err != nil {
		t.Fatalf("TenantUsage before store open: %v", err)
	}
	if usage0.MemoryCount != 0 || usage0.DBBytes != 0 || usage0.ActiveKeys != 2 {
		t.Fatalf("unexpected initial usage: %+v", usage0)
	}

	// Concurrent GetStore calls must all return the exact same *store.Store instance.
	const workers = 12
	stores := make([]*store.Store, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			st, err := mgr.GetStore("pool-t")
			if err != nil {
				t.Errorf("worker %d GetStore: %v", i, err)
				return
			}
			stores[i] = st
		}()
	}
	wg.Wait()

	for i := 1; i < workers; i++ {
		if stores[i] != stores[0] {
			t.Fatalf("worker %d got distinct *store.Store instance", i)
		}
	}

	// Insert 2 memories and revoke 1 key.
	ctx := context.Background()
	for _, id := range []string{"m1", "m2"} {
		if _, _, err := stores[0].UpsertMemory(ctx, store.UpsertInput{
			ID:      id,
			Bucket:  "team",
			Scope:   "ops",
			Title:   "T " + id,
			Content: "Content " + id,
		}); err != nil {
			t.Fatalf("UpsertMemory %s: %v", id, err)
		}
	}
	if err := mgr.RevokeAPIKey("pool-t", k1.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	usage1, err := mgr.TenantUsage("pool-t")
	if err != nil {
		t.Fatalf("TenantUsage after writes: %v", err)
	}
	if usage1.MemoryCount != 2 || usage1.DBBytes <= 0 || usage1.ActiveKeys != 1 {
		t.Fatalf("unexpected usage after writes: %+v", usage1)
	}

	// Closing manager closes all stores and prevents subsequent operations.
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := mgr.GetStore("pool-t"); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("GetStore after Close err=%v want ErrManagerClosed", err)
	}
}
