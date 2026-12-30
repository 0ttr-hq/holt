package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file %s for sha256: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func cloneFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read source db %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write cloned db %s: %v", dst, err)
	}
}

func execSQLStatements(t *testing.T, dbPath string, stmts ...string) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite db %s: %v", dbPath, err)
	}
	for i, stmt := range stmts {
		if _, err := rawDB.Exec(stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("exec statement %d on %s: %v", i, dbPath, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close sqlite db %s: %v", dbPath, err)
	}
}

func tableColumnSet(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		t.Fatalf("inspect table_info(%s): %v", table, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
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
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	return cols
}

func indexNameSet(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'index' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("query index names: %v", err)
	}
	defer rows.Close()

	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index name: %v", err)
		}
		names[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate index names: %v", err)
	}
	return names
}

func assertSchemaMatchesFresh(t *testing.T, migrated *Store) {
	t.Helper()
	fresh, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("open fresh reference db: %v", err)
	}
	defer fresh.Close()

	for _, table := range []string{"memories", "memories_fts", "claims", "memory_revisions"} {
		gotCols := tableColumnSet(t, migrated.DB(), table)
		wantCols := tableColumnSet(t, fresh.DB(), table)
		if !maps.Equal(gotCols, wantCols) {
			t.Fatalf("%s column drift:\n got: %v\nwant: %v", table, gotCols, wantCols)
		}
	}

	gotIdx := indexNameSet(t, migrated.DB())
	wantIdx := indexNameSet(t, fresh.DB())
	if !maps.Equal(gotIdx, wantIdx) {
		t.Fatalf("index drift:\n got: %v\nwant: %v", gotIdx, wantIdx)
	}
}

func seedV1FixtureDB(t *testing.T, path string) {
	t.Helper()
	fixtureSQL, err := os.ReadFile(filepath.Join("testdata", "v1_schema_fixture.sql"))
	if err != nil {
		t.Fatalf("read v1 fixture sql: %v", err)
	}
	execSQLStatements(t, path, string(fixtureSQL))
}

func TestMigrationDryRunV1FixtureParity(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source_v1.db")
	clonePath := filepath.Join(dir, "dryrun_v1.db")

	seedV1FixtureDB(t, srcPath)
	srcDigestBefore := sha256File(t, srcPath)

	cloneFile(t, srcPath, clonePath)

	embedder := mockEmbedder{
		fn: func(_ context.Context, text string) ([]float64, error) {
			lower := strings.ToLower(text)
			switch {
			case strings.Contains(lower, "sqlite") || strings.Contains(lower, "wal"):
				return []float64{0.90, 0.10, 0.05, 0.05, 0.10, 0.05, 0.05, 0.10}, nil
			case strings.Contains(lower, "kubernetes") || strings.Contains(lower, "rollout"):
				return []float64{0.10, 0.90, 0.10, 0.05, 0.05, 0.20, 0.05, 0.10}, nil
			default:
				return []float64{0.02, 0.03, 0.05, 0.04, 0.06, 0.07, 0.08, 0.98}, nil
			}
		},
	}

	ctx := context.Background()
	st, err := Open(clonePath, embedder)
	if err != nil {
		t.Fatalf("Open migrated v1 clone: %v", err)
	}

	// Original fixture DB must remain byte-for-byte untouched.
	if srcDigestAfter := sha256File(t, srcPath); srcDigestAfter != srcDigestBefore {
		_ = st.Close()
		t.Fatalf("source fixture modified during dry run: before=%s after=%s", srcDigestBefore, srcDigestAfter)
	}

	if st.SchemaVersion() != SchemaVersion {
		_ = st.Close()
		t.Fatalf("SchemaVersion() = %d, want %d", st.SchemaVersion(), SchemaVersion)
	}

	assertSchemaMatchesFresh(t, st)

	report, err := st.CheckStorageParity(ctx)
	if err != nil {
		_ = st.Close()
		t.Fatalf("CheckStorageParity after v1 migration failed: %v (report=%+v)", err, report)
	}
	if !report.FTSIntegrityOK {
		_ = st.Close()
		t.Fatalf("expected FTSIntegrityOK=true, report=%+v", report)
	}
	if report.MemoriesCount != 12 || report.FTSCount != 12 {
		_ = st.Close()
		t.Fatalf("expected 12 memories and 12 FTS rows, got memories=%d fts=%d", report.MemoriesCount, report.FTSCount)
	}
	if report.SQLiteVectorCount != 8 || report.VectorCacheCount != 8 || report.ListedVectorCount != 8 {
		_ = st.Close()
		t.Fatalf(
			"expected 8 vectors across sqlite/cache/listed, got sqlite=%d cache=%d listed=%d",
			report.SQLiteVectorCount, report.VectorCacheCount, report.ListedVectorCount,
		)
	}

	// Verify access_log rows were preserved intact.
	type accessEntry struct {
		memoryID, action, query, caller, accessedAt string
	}
	wantLog := []accessEntry{
		{"v1-001", "search", "WAL mode", "claude-code", "2026-06-10T15:00:00Z"},
		{"v1-001", "get", "", "cli", "2026-06-12T10:15:00Z"},
		{"v1-002", "search", "Kubernetes rollout", "codex", "2026-06-11T18:20:00Z"},
		{"v1-006", "get", "", "cli", "2026-06-14T22:00:00Z"},
		{"v1-007", "search", "nightly snapshot", "api", "2026-06-09T09:30:00Z"},
		{"v1-010", "batch_get", "", "github-bot", "2026-06-08T16:00:00Z"},
	}
	logRows, err := st.DB().QueryContext(
		ctx,
		`SELECT memory_id, action, query, caller, accessed_at FROM access_log ORDER BY id ASC`,
	)
	if err != nil {
		_ = st.Close()
		t.Fatalf("query access_log: %v", err)
	}
	var gotLog []accessEntry
	for logRows.Next() {
		var e accessEntry
		if err := logRows.Scan(&e.memoryID, &e.action, &e.query, &e.caller, &e.accessedAt); err != nil {
			_ = logRows.Close()
			_ = st.Close()
			t.Fatalf("scan access_log: %v", err)
		}
		gotLog = append(gotLog, e)
	}
	if err := logRows.Err(); err != nil {
		_ = logRows.Close()
		_ = st.Close()
		t.Fatalf("iterate access_log: %v", err)
	}
	_ = logRows.Close()
	if !slices.Equal(gotLog, wantLog) {
		_ = st.Close()
		t.Fatalf("access_log mismatch:\n got: %+v\nwant: %+v", gotLog, wantLog)
	}

	// Verify backfilled mentions were indexed into memories_fts.
	mem1, err := st.GetMemory(ctx, "v1-001", "verify", WithNoTrack(true))
	if err != nil {
		_ = st.Close()
		t.Fatalf("GetMemory v1-001: %v", err)
	}
	if !slices.Contains(mem1.Mentions, "@alice") || !slices.Contains(mem1.Mentions, "0ttr-hq/holt") {
		_ = st.Close()
		t.Fatalf("expected backfilled mentions @alice and 0ttr-hq/holt on v1-001, got %v", mem1.Mentions)
	}
	var ftsMentionID string
	if err := st.DB().QueryRowContext(
		ctx,
		`SELECT memory_id FROM memories_fts WHERE memories_fts MATCH 'mentions:"alice"' AND memory_id = 'v1-001'`,
	).Scan(&ftsMentionID); err != nil || ftsMentionID != "v1-001" {
		_ = st.Close()
		t.Fatalf("FTS5 mentions query for @alice failed: id=%q err=%v", ftsMentionID, err)
	}

	// Verify hybrid and FTS5 search work on migrated records.
	hybridRes, err := st.Search(ctx, SearchParams{
		Query:   "SQLite WAL mode",
		Bucket:  "team",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("hybrid search failed: %v", err)
	}
	if hybridRes.Mode != "hybrid" || hybridRes.Count == 0 || hybridRes.Results[0].ID != "v1-001" {
		_ = st.Close()
		t.Fatalf("unexpected hybrid search result: mode=%q count=%d results=%+v", hybridRes.Mode, hybridRes.Count, hybridRes.Results)
	}

	mentionRes, err := st.Search(ctx, SearchParams{
		Query:   "Kubernetes",
		Bucket:  "team",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil || mentionRes.Count == 0 || mentionRes.Results[0].ID != "v1-002" {
		_ = st.Close()
		t.Fatalf("unexpected Kubernetes search result: res=%+v err=%v", mentionRes, err)
	}

	unicodeRes, err := st.Search(ctx, SearchParams{
		Query:   "東京 café",
		Bucket:  "personal",
		Limit:   5,
		NoTrack: true,
	})
	if err != nil || unicodeRes.Count == 0 || unicodeRes.Results[0].ID != "v1-004" {
		_ = st.Close()
		t.Fatalf("unexpected Unicode search result: res=%+v err=%v", unicodeRes, err)
	}

	// Re-open to verify migration idempotency and parity.
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated db: %v", err)
	}
	st, err = Open(clonePath, embedder)
	if err != nil {
		t.Fatalf("re-open migrated db: %v", err)
	}
	defer st.Close()

	report, err = st.CheckStorageParity(ctx)
	if err != nil {
		t.Fatalf("CheckStorageParity after re-open failed: %v (report=%+v)", err, report)
	}

	// Post-migration mutations: insert, update, delete, verifying parity after each.
	inserted, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:             "post-mig-1",
		Bucket:         "team",
		Scope:          "backend",
		Title:          "Post migration parity check",
		Content:        "Inserted after v1 migration with @eve reviewing 0ttr-hq/holt.",
		Tags:           []string{"migration", "parity"},
		SourceHarness:  "test",
		DedupThreshold: floatPtr(0),
	})
	if err != nil || !created || !inserted.Embedded {
		t.Fatalf("insert post-migration embedded memory: created=%v embedded=%v err=%v", created, inserted.Embedded, err)
	}
	report, err = st.CheckStorageParity(ctx)
	if err != nil || report.MemoriesCount != 13 || report.SQLiteVectorCount != 9 || report.VectorCacheCount != 9 {
		t.Fatalf("parity after insert failed: report=%+v err=%v", report, err)
	}

	_, created, err = st.UpsertMemory(ctx, UpsertInput{
		ID:             "v1-005",
		Bucket:         "team",
		Scope:          "frontend",
		Title:          "Design token spacing scale updated",
		Content:        "Migrated row updated with 8px baseline spacing and @carol sign-off.",
		Tags:           []string{"css", "design"},
		SourceHarness:  "test",
		DedupThreshold: floatPtr(0),
	})
	if err != nil || created {
		t.Fatalf("update migrated memory v1-005: created=%v err=%v", created, err)
	}
	report, err = st.CheckStorageParity(ctx)
	if err != nil || report.MemoriesCount != 13 || report.SQLiteVectorCount != 10 || report.VectorCacheCount != 10 {
		t.Fatalf("parity after update failed: report=%+v err=%v", report, err)
	}

	deleted, err := st.DeleteMemory(ctx, "v1-008")
	if err != nil || !deleted {
		t.Fatalf("delete migrated memory v1-008: deleted=%v err=%v", deleted, err)
	}
	report, err = st.CheckStorageParity(ctx)
	if err != nil || report.MemoriesCount != 12 || report.SQLiteVectorCount != 9 || report.VectorCacheCount != 9 {
		t.Fatalf("parity after delete failed: report=%+v err=%v", report, err)
	}
}

func TestMigrationDryRunAllSchemaVersions(t *testing.T) {
	const (
		embA = `[0.8,0.2,0.1,0.1]`
		embB = `[0.1,0.9,0.2,0.1]`
	)

	cases := []struct {
		name  string
		stmts []string
	}{
		{
			name: "v0_legacy_python",
			stmts: []string{
				`CREATE TABLE memories (
					id TEXT PRIMARY KEY,
					bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
					scope TEXT NOT NULL,
					title TEXT NOT NULL,
					content TEXT NOT NULL,
					tags_json TEXT NOT NULL,
					source_harness TEXT NOT NULL,
					embedding_json TEXT,
					created_at TEXT NOT NULL,
					updated_at TEXT NOT NULL
				)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V0 fact','@alice noted 0ttr-hq/holt uses SQLite.','["sqlite"]','legacy','%s','2025-01-01T00:00:00Z','2025-01-02T00:00:00Z')`, embA),
				`INSERT INTO memories VALUES ('m2','personal','global','V0 note','Plain note without embedding.','[]','legacy',NULL,'2025-01-03T00:00:00Z','2025-01-03T00:00:00Z')`,
				`INSERT INTO memories_fts VALUES ('m1','V0 fact','@alice noted 0ttr-hq/holt uses SQLite.','sqlite','backend')`,
				`INSERT INTO memories_fts VALUES ('m2','V0 note','Plain note without embedding.','','global')`,
			},
		},
		{
			name: "v1_initial_go",
			stmts: []string{
				`CREATE TABLE memories (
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
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V1 fact','@alice deployed Kubernetes services.','["k8s","ops"]','cli','%s',2,3,'2026-01-05T00:00:00Z','2026-01-01T00:00:00Z','2026-01-04T00:00:00Z')`, embA),
				`INSERT INTO memories VALUES ('m2','personal','global','V1 note','Unembedded note.','[]','cli',NULL,1,0,NULL,'2026-01-02T00:00:00Z','2026-01-02T00:00:00Z')`,
				`INSERT INTO memories_fts VALUES ('m1','V1 fact','@alice deployed Kubernetes services.','k8s ops','backend')`,
				`INSERT INTO memories_fts VALUES ('m2','V1 note','Unembedded note.','','global')`,
			},
		},
		{
			name: "v2_with_expires_at",
			stmts: []string{
				`CREATE TABLE memories (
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
					expires_at TEXT
				)`,
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','ops','V2 fact','@bob maintains 0ttr-hq/holt backups.','["backup"]','cli','%s',1,2,'2026-02-01T00:00:00Z','2026-01-10T00:00:00Z','2026-01-20T00:00:00Z',NULL)`, embB),
				`INSERT INTO memories VALUES ('m2','team','ops','V2 expiring','Temporary rollout memo.','["temp"]','cli',NULL,1,0,NULL,'2026-01-11T00:00:00Z','2026-01-11T00:00:00Z','2027-12-31T00:00:00Z')`,
				`INSERT INTO memories_fts VALUES ('m1','V2 fact','@bob maintains 0ttr-hq/holt backups.','backup','ops')`,
				`INSERT INTO memories_fts VALUES ('m2','V2 expiring','Temporary rollout memo.','temp','ops')`,
			},
		},
		{
			name: "v3_with_mentions_6col_fts",
			stmts: []string{
				`CREATE TABLE memories (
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
					mentions TEXT NOT NULL DEFAULT '[]'
				)`,
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V3 fact','@alice tracks 0ttr-hq/holt releases.','["release"]','cli','%s',1,1,'2026-02-05T00:00:00Z','2026-02-01T00:00:00Z','2026-02-05T00:00:00Z',NULL,'["@alice","0ttr-hq/holt"]')`, embA),
				`INSERT INTO memories VALUES ('m2','personal','global','V3 note','No mentions here.','[]','cli',NULL,1,0,NULL,'2026-02-02T00:00:00Z','2026-02-02T00:00:00Z',NULL,'[]')`,
				`INSERT INTO memories_fts VALUES ('m1','V3 fact','@alice tracks 0ttr-hq/holt releases.','release','backend','@alice 0ttr-hq/holt')`,
				`INSERT INTO memories_fts VALUES ('m2','V3 note','No mentions here.','','global','')`,
			},
		},
		{
			name: "v4_with_provenance_related_id",
			stmts: []string{
				`CREATE TABLE memories (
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
					related_id TEXT
				)`,
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V4 fact','Kubernetes ingress config.','["k8s"]','cli','%s',1,4,'2026-03-01T00:00:00Z','2026-02-10T00:00:00Z','2026-02-20T00:00:00Z',NULL,'["Kubernetes"]','docs/k8s.md','alice','2026-02-20T00:00:00Z',NULL)`, embB),
				`INSERT INTO memories VALUES ('m2','team','backend','V4 linked','Follow-up note.','["k8s"]','cli',NULL,1,0,NULL,'2026-02-21T00:00:00Z','2026-02-21T00:00:00Z',NULL,'[]','docs/k8s.md','alice',NULL,'m1')`,
				`INSERT INTO memories_fts VALUES ('m1','V4 fact','Kubernetes ingress config.','k8s','backend','Kubernetes')`,
				`INSERT INTO memories_fts VALUES ('m2','V4 linked','Follow-up note.','k8s','backend','')`,
			},
		},
		{
			name: "v5_with_bitemporal_tier",
			stmts: []string{
				`CREATE TABLE memories (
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
					archived_at TEXT
				)`,
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE INDEX idx_memories_tier ON memories(tier)`,
				`CREATE INDEX idx_memories_validity ON memories(valid_at, invalid_at)`,
				`CREATE INDEX idx_memories_archived_at ON memories(archived_at)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V5 fact','Bi-temporal WAL fact.','["sqlite"]','cli','%s',1,0,NULL,'2026-03-01T00:00:00Z','2026-03-01T00:00:00Z',NULL,'[]','docs/wal.md','alice',NULL,NULL,'world-fact','2026-03-01T00:00:00Z',NULL,NULL)`, embA),
				`INSERT INTO memories VALUES ('m2','personal','ops','V5 operational','Short-lived rollout note.','["ops"]','cli',NULL,1,0,NULL,'2026-03-02T00:00:00Z','2026-03-02T00:00:00Z',NULL,'[]','','',NULL,NULL,'operational','2026-03-02T00:00:00Z',NULL,NULL)`,
				`INSERT INTO memories_fts VALUES ('m1','V5 fact','Bi-temporal WAL fact.','sqlite','backend','')`,
				`INSERT INTO memories_fts VALUES ('m2','V5 operational','Short-lived rollout note.','ops','ops','')`,
			},
		},
		{
			name: "v7_current",
			stmts: []string{
				`CREATE TABLE memories (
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
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE INDEX idx_memories_tier ON memories(tier)`,
				`CREATE INDEX idx_memories_validity ON memories(valid_at, invalid_at)`,
				`CREATE INDEX idx_memories_archived_at ON memories(archived_at)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V7 pinned','Pinned canonical fact for @alice.','["core"]','cli','%s',1,5,'2026-04-01T00:00:00Z','2026-03-10T00:00:00Z','2026-04-01T00:00:00Z',NULL,'["@alice"]','docs/core.md','alice','2026-04-01T00:00:00Z',NULL,'world-fact','2026-03-10T00:00:00Z',NULL,NULL,1,NULL)`, embB),
				`INSERT INTO memories VALUES ('m2','personal','global','V7 note','Standard v7 note.','[]','cli',NULL,1,0,NULL,'2026-03-11T00:00:00Z','2026-03-11T00:00:00Z',NULL,'[]','','',NULL,NULL,'world-fact',NULL,NULL,NULL,0,NULL)`,
				`INSERT INTO memories_fts VALUES ('m1','V7 pinned','Pinned canonical fact for @alice.','core','backend','@alice')`,
				`INSERT INTO memories_fts VALUES ('m2','V7 note','Standard v7 note.','','global','')`,
			},
		},
		{
			name: "v8_with_downranks",
			stmts: []string{
				`CREATE TABLE memories (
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
				`CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope)`,
				`CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC)`,
				`CREATE INDEX idx_memories_expires_at ON memories(expires_at)`,
				`CREATE INDEX idx_memories_tier ON memories(tier)`,
				`CREATE INDEX idx_memories_validity ON memories(valid_at, invalid_at)`,
				`CREATE INDEX idx_memories_archived_at ON memories(archived_at)`,
				`CREATE TABLE memory_downranks (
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
				`CREATE INDEX idx_memory_downranks_domain_tag ON memory_downranks(domain_tag)`,
				`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope, mentions)`,
				fmt.Sprintf(`INSERT INTO memories VALUES ('m1','team','backend','V8 downranked','Ledger API port is 9100.','["domain:ops"]','cli','%s',1,2,'2026-05-01T00:00:00Z','2026-04-10T00:00:00Z','2026-05-01T00:00:00Z',NULL,'[]','docs/ops.md','alice','2026-05-01T00:00:00Z',NULL,'world-fact','2026-04-10T00:00:00Z',NULL,NULL,0,NULL)`, embA),
				`INSERT INTO memories VALUES ('m2','personal','global','V8 note','Standard v8 note.','[]','cli',NULL,1,0,NULL,'2026-04-11T00:00:00Z','2026-04-11T00:00:00Z',NULL,'[]','','',NULL,NULL,'world-fact',NULL,NULL,NULL,0,NULL)`,
				`INSERT INTO memory_downranks VALUES ('m1','domain:ops',1,0.25,'noisy','cli','2026-05-01T00:00:00Z','2026-05-01T00:00:00Z')`,
				`INSERT INTO memories_fts VALUES ('m1','V8 downranked','Ledger API port is 9100.','domain:ops','backend','')`,
				`INSERT INTO memories_fts VALUES ('m2','V8 note','Standard v8 note.','','global','')`,
			},
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			srcPath := filepath.Join(dir, "source.db")
			clonePath := filepath.Join(dir, "clone.db")

			execSQLStatements(t, srcPath, tc.stmts...)
			srcDigestBefore := sha256File(t, srcPath)
			cloneFile(t, srcPath, clonePath)

			st, err := Open(clonePath, nil)
			if err != nil {
				t.Fatalf("Open migrated %s db: %v", tc.name, err)
			}
			defer st.Close()

			if got := sha256File(t, srcPath); got != srcDigestBefore {
				t.Fatalf("source %s db modified: before=%s after=%s", tc.name, srcDigestBefore, got)
			}
			if st.SchemaVersion() != SchemaVersion {
				t.Fatalf("SchemaVersion() = %d, want %d", st.SchemaVersion(), SchemaVersion)
			}
			assertSchemaMatchesFresh(t, st)

			report, err := st.CheckStorageParity(ctx)
			if err != nil {
				t.Fatalf("CheckStorageParity(%s) failed: %v (report=%+v)", tc.name, err, report)
			}
			if !report.FTSIntegrityOK {
				t.Fatalf("expected FTSIntegrityOK=true for %s", tc.name)
			}
			if report.MemoriesCount != 2 || report.FTSCount != 2 {
				t.Fatalf("%s count mismatch: memories=%d fts=%d", tc.name, report.MemoriesCount, report.FTSCount)
			}
			if report.SQLiteVectorCount != 1 || report.VectorCacheCount != 1 || report.ListedVectorCount != 1 {
				t.Fatalf(
					"%s vector count mismatch: sqlite=%d cache=%d listed=%d",
					tc.name, report.SQLiteVectorCount, report.VectorCacheCount, report.ListedVectorCount,
				)
			}
		})
	}
}

func TestMigrationParityDetectsDrift(t *testing.T) {
	newSeededStore := func(t *testing.T) (*Store, context.Context) {
		t.Helper()
		ctx := context.Background()
		embedder := mockEmbedder{
			fn: func(_ context.Context, text string) ([]float64, error) {
				if strings.Contains(strings.ToLower(text), "alpha") {
					return []float64{0.9, 0.1, 0.0, 0.0}, nil
				}
				return []float64{0.0, 0.1, 0.9, 0.0}, nil
			},
		}
		st, err := Open(filepath.Join(t.TempDir(), "parity.db"), embedder)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		for _, inp := range []UpsertInput{
			{
				ID:             "id-alpha",
				Bucket:         "team",
				Scope:          "backend",
				Title:          "Alpha entry",
				Content:        "Alpha content with @alice.",
				Tags:           []string{"alpha"},
				DedupThreshold: floatPtr(0),
			},
			{
				ID:             "id-beta",
				Bucket:         "personal",
				Scope:          "ops",
				Title:          "Beta entry",
				Content:        "Beta content.",
				Tags:           []string{"beta"},
				DedupThreshold: floatPtr(0),
			},
		} {
			if _, _, err := st.UpsertMemory(ctx, inp); err != nil {
				_ = st.Close()
				t.Fatalf("seed %s: %v", inp.ID, err)
			}
		}
		if _, err := st.CheckStorageParity(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("baseline parity check failed: %v", err)
		}
		return st, ctx
	}

	t.Run("missing_fts_row", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		if _, err := st.DB().ExecContext(ctx, `DELETE FROM memories_fts WHERE memory_id = 'id-alpha'`); err != nil {
			t.Fatalf("delete fts row: %v", err)
		}
		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for missing FTS row")
		}
		if !slices.Equal(report.MissingFromFTS, []string{"id-alpha"}) {
			t.Fatalf("MissingFromFTS = %v, want [id-alpha]", report.MissingFromFTS)
		}
		if !strings.Contains(err.Error(), "id-alpha") {
			t.Fatalf("expected error to mention id-alpha, got %v", err)
		}
	})

	t.Run("orphan_fts_row", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		if _, err := st.DB().ExecContext(
			ctx,
			`INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES ('id-orphan', 'Ghost', 'Orphan row', '', 'backend', '')`,
		); err != nil {
			t.Fatalf("insert orphan fts row: %v", err)
		}
		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for orphan FTS row")
		}
		if !slices.Equal(report.ExtraInFTS, []string{"id-orphan"}) {
			t.Fatalf("ExtraInFTS = %v, want [id-orphan]", report.ExtraInFTS)
		}
		if !strings.Contains(err.Error(), "id-orphan") {
			t.Fatalf("expected error to mention id-orphan, got %v", err)
		}
	})

	t.Run("duplicate_fts_id", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		if _, err := st.DB().ExecContext(
			ctx,
			`INSERT INTO memories_fts (memory_id, title, content, tags, scope, mentions) VALUES ('id-beta', 'Beta entry', 'Beta content.', 'beta', 'ops', '')`,
		); err != nil {
			t.Fatalf("insert duplicate fts row: %v", err)
		}
		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for duplicate FTS row")
		}
		if !slices.Equal(report.DuplicateFTSIDs, []string{"id-beta"}) {
			t.Fatalf("DuplicateFTSIDs = %v, want [id-beta]", report.DuplicateFTSIDs)
		}
		if !strings.Contains(err.Error(), "id-beta") {
			t.Fatalf("expected error to mention id-beta, got %v", err)
		}
	})

	t.Run("fts_field_mismatch", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		if _, err := st.DB().ExecContext(
			ctx,
			`UPDATE memories_fts SET content = 'Stale tampered content' WHERE memory_id = 'id-alpha'`,
		); err != nil {
			t.Fatalf("update fts row: %v", err)
		}
		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for FTS field mismatch")
		}
		if len(report.FTSFieldMismatches) != 1 || !strings.Contains(report.FTSFieldMismatches[0], "id-alpha") {
			t.Fatalf("FTSFieldMismatches = %v, want mismatch for id-alpha", report.FTSFieldMismatches)
		}
		if !strings.Contains(err.Error(), "id-alpha") {
			t.Fatalf("expected error to mention id-alpha, got %v", err)
		}
	})

	t.Run("veccache_missing_id", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		st.mu.Lock()
		bs := st.vecCacheByID["id-alpha"]
		delete(st.vecCacheByID, "id-alpha")
		delete(st.vecCache[bs], "id-alpha")
		st.mu.Unlock()

		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for missing vecCache ID")
		}
		if !slices.Equal(report.MissingFromVectorCache, []string{"id-alpha"}) {
			t.Fatalf("MissingFromVectorCache = %v, want [id-alpha]", report.MissingFromVectorCache)
		}
		if !strings.Contains(err.Error(), "id-alpha") {
			t.Fatalf("expected error to mention id-alpha, got %v", err)
		}
	})

	t.Run("veccache_extra_id", func(t *testing.T) {
		st, ctx := newSeededStore(t)
		defer st.Close()

		orphanBS := bucketScope{bucket: "team", scope: "backend"}
		st.mu.Lock()
		if st.vecCache[orphanBS] == nil {
			st.vecCache[orphanBS] = make(map[string]cachedEmbedding)
		}
		st.vecCache[orphanBS]["id-ghost-vec"] = cachedEmbedding{
			id:   "id-ghost-vec",
			vec:  []float32{1, 0, 0, 0},
			norm: 1,
			tier: DefaultTier,
		}
		st.vecCacheByID["id-ghost-vec"] = orphanBS
		st.mu.Unlock()

		report, err := st.CheckStorageParity(ctx)
		if err == nil {
			t.Fatalf("expected parity error for extra vecCache ID")
		}
		if !slices.Equal(report.ExtraInVectorCache, []string{"id-ghost-vec"}) {
			t.Fatalf("ExtraInVectorCache = %v, want [id-ghost-vec]", report.ExtraInVectorCache)
		}
		if !strings.Contains(err.Error(), "id-ghost-vec") {
			t.Fatalf("expected error to mention id-ghost-vec, got %v", err)
		}
	})
}
