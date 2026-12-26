package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

var baselineDDL = []string{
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
		expires_at TEXT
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

const baselineInsert = `INSERT INTO memories (
	id, bucket, scope, title, content, tags_json,
	source_harness, embedding_json, occurrence_count,
	access_count, last_accessed_at, created_at, updated_at, expires_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, NULL, ?, ?, ?)`

func insertBaseline(t *testing.T, db *sql.DB, id, title, content, createdAt string) {
	t.Helper()
	if _, err := db.Exec(baselineInsert, id, "team", "ops", title, content, `["relay"]`,
		"cli", nil, createdAt, createdAt, nil); err != nil {
		t.Fatalf("baseline insert: %v", err)
	}
	if _, err := db.Exec("INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES (?, ?, ?, ?, ?)",
		id, title, content, "relay", "ops"); err != nil {
		t.Fatalf("baseline fts insert: %v", err)
	}
}

func dumpDerived(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out string
	for _, query := range []string{
		"SELECT id || '|' || salience || '|' || IFNULL(superseded_by, '') || '|' || derived_version FROM memories ORDER BY id",
		`SELECT id || '|' || memory_id || '|' || slot_key || '|' || value || '|' || IFNULL(valid_from, '') || '|' ||
			IFNULL(superseded_by, '') || '|' || IFNULL(conflict_group, '') FROM claims ORDER BY id`,
		`SELECT me.memory_id || '|' || e.name || '|' || e.kind FROM memory_entities me
			JOIN entities e ON e.id = me.entity_id ORDER BY 1`,
		"SELECT src_memory_id || '|' || dst_memory_id || '|' || relation || '|' || key FROM causal_edges ORDER BY 1",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out += line + "\n"
		}
		_ = rows.Close()
	}
	return out
}

func newBaselineDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range baselineDDL {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("baseline ddl: %v", err)
		}
	}
	return path, raw
}

func openWaited(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.WaitBackfill(context.Background()); err != nil {
		t.Fatal(err)
	}
	return st
}

func pauseBackfill(t *testing.T, atBatch int) (reached, release chan struct{}) {
	t.Helper()
	reached, release = make(chan struct{}), make(chan struct{})
	batches := 0
	beforeBackfillBatch = func() {
		if batches++; batches == atBatch {
			close(reached)
			<-release
		}
	}
	t.Cleanup(func() { beforeBackfillBatch = func() {} })
	return reached, release
}

func TestBaselineDatabaseMigratesAndBackfills(t *testing.T) {
	path, raw := newBaselineDB(t)
	insertBaseline(t, raw, "old", "Relay limit", "relay.limit = 40", "2026-01-01T00:00:00Z")
	insertBaseline(t, raw, "new", "Relay limit", "relay.limit = 60. Never exceed it. Caused by the queue rewrite.", "2026-02-01T00:00:00Z")
	insertBaseline(t, raw, "why", "Queue rewrite", "The relay queue was rewritten.", "2026-01-20T00:00:00Z")
	for i := range backfillBatchSize + 5 {
		insertBaseline(t, raw, fmt.Sprintf("bulk-%03d", i), "Bulk", "Soup of the day.", "2026-01-01T00:00:00Z")
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	open := func() *Store { return openWaited(t, path) }
	st := open()
	first := dumpDerived(t, st.DB())
	if got := supersededBy(t, st, "old"); got != "new" {
		t.Fatalf("old superseded_by = %q, want new", got)
	}
	for query, want := range map[string]int{
		fmt.Sprint("SELECT COUNT(*) FROM memories WHERE derived_version <> ", derivedVersion):                 0,
		"SELECT COUNT(*) FROM memories WHERE id = 'new' AND salience > 0":                                     1,
		"SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'new' AND dst_memory_id = 'why'":             1,
		"SELECT COUNT(*) FROM memory_entities me JOIN entities e ON e.id = me.entity_id WHERE name = 'relay'": backfillBatchSize + 8,
	} {
		if got := count(t, st, query); got != want {
			t.Fatalf("%s = %d, want %d", query, got, want)
		}
	}
	derivedRows := func() [3]int {
		return [3]int{
			count(t, st, "SELECT COUNT(*) FROM claims"),
			count(t, st, "SELECT COUNT(*) FROM causal_edges"),
			count(t, st, "SELECT COUNT(*) FROM memory_entities"),
		}
	}
	rows := derivedRows()
	_ = st.Close()

	st = open()
	if second := dumpDerived(t, st.DB()); second != first {
		t.Fatal("second open changed derived rows")
	}
	if _, err := st.DB().Exec("UPDATE memories SET derived_version = 0"); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	st = open()
	if got := derivedRows(); got != rows {
		t.Fatalf("repeated backfill changed row counts from %v to %v", rows, got)
	}

	insertBaseline(t, st.DB(), "from-old-binary", "Relay limit", "relay.limit = 80", "2026-03-01T00:00:00Z")
	if _, err := st.DB().Exec("DELETE FROM memories WHERE id = 'why'"); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	st = open()
	defer st.Close()
	if got := supersededBy(t, st, "new"); got != "from-old-binary" {
		t.Fatalf("row written by the old binary was not reconciled: new superseded_by = %q", got)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges"); n != 0 {
		t.Fatalf("%d edges point at a memory the old binary deleted", n)
	}
}

func TestRowsRewrittenByOlderBinaryAreRederived(t *testing.T) {
	ctx := context.Background()
	path, raw := newBaselineDB(t)
	insertBaseline(t, raw, "old", "Relay limit", "relay.limit = 40", "2026-01-01T00:00:00Z")
	insertBaseline(t, raw, "new", "Relay limit", "relay.limit = 60. Caused by the queue rewrite.", "2026-02-01T00:00:00Z")
	insertBaseline(t, raw, "why", "Queue rewrite", "The relay queue was rewritten.", "2026-01-20T00:00:00Z")
	insertBaseline(t, raw, "dep", "Relay worker", "The relay worker depends on the queue rewrite.", "2026-01-21T00:00:00Z")
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	st := openWaited(t, path)
	for _, id := range []string{"new", "why"} {
		if err := st.AddClaims(ctx, id, []ClaimInput{{Slot: id + ".owner", Value: "ops"}}, "llm"); err != nil {
			t.Fatal(err)
		}
	}
	if got := supersededBy(t, st, "old"); got != "new" {
		t.Fatalf("setup: old superseded_by = %q, want new", got)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE dst_memory_id = 'why'"); n != 2 {
		t.Fatalf("setup: %d edges into why, want 2", n)
	}
	_ = st.Close()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"UPDATE memories SET content = 'Relay notes moved to the wiki.', updated_at = '2026-12-01T00:00:00Z' WHERE id = 'new'",
		"UPDATE memories_fts SET content = 'Relay notes moved to the wiki.' WHERE memory_id = 'new'",
		"UPDATE memories SET tags_json = '[\"queue\"]', occurrence_count = 2, updated_at = '2026-12-01T00:00:00Z' WHERE id = 'why'",
		"UPDATE memories SET scope = 'dev', updated_at = '2026-12-01T00:00:00Z' WHERE id = 'dep'",
		"UPDATE memories_fts SET scope = 'dev' WHERE memory_id = 'dep'",
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = raw.Close()

	st = openWaited(t, path)
	defer st.Close()
	if got := supersededBy(t, st, "old"); got != "" {
		t.Fatalf("old is still superseded by %q, a claim the rewritten text no longer makes", got)
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM claims WHERE memory_id = 'new'":                                                                            0,
		"SELECT COUNT(*) FROM claims WHERE memory_id = 'why' AND source = 'llm'":                                                         1,
		"SELECT COUNT(*) FROM causal_edges":                                                                                              0,
		"SELECT COUNT(*) FROM memories WHERE derived_from IS NOT updated_at OR derived_version = 0":                                      0,
		"SELECT COUNT(*) FROM memory_entities me JOIN entities e ON e.id = me.entity_id WHERE me.memory_id = 'why' AND e.name = 'queue'": 1,
	} {
		if got := count(t, st, query); got != want {
			t.Fatalf("%s = %d, want %d", query, got, want)
		}
	}
}

func TestOpenDoesNotWaitForBackfill(t *testing.T) {
	ctx := context.Background()
	path, raw := newBaselineDB(t)
	insertBaseline(t, raw, "old", "Relay limit", "relay.limit = 40", "2026-01-01T00:00:00Z")
	insertBaseline(t, raw, "new", "Relay limit", "relay.limit = 60", "2026-02-01T00:00:00Z")
	_ = raw.Close()

	reached, release := pauseBackfill(t, 1)
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	<-reached
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE derived_version = 0"); n != 2 {
		t.Fatalf("%d memories pending, want 2", n)
	}
	res := search(t, st, SearchParams{Query: "relay limit"})
	if len(res.Results) != 2 {
		t.Fatalf("underived memories not searchable: %v", resultIDs(res))
	}
	put(t, st, UpsertInput{ID: "fresh", Title: "Relay limit", Content: "relay.limit = 80", OccurredAt: strPtr("2026-03-01")})
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err := st.WaitBackfill(waitCtx); err == nil {
		t.Fatal("WaitBackfill returned while the backfill was paused")
	}

	close(release)
	if err := st.WaitBackfill(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "new"} {
		if got := supersededBy(t, st, id); got != "fresh" {
			t.Fatalf("%s superseded_by = %q, want fresh", id, got)
		}
	}
}

func TestInterruptedBackfillResumesWithoutExtraWork(t *testing.T) {
	ctx := context.Background()
	fill := func(raw *sql.DB) {
		insertBaseline(t, raw, "a-old", "Relay limit", "relay.limit = 40", "2026-01-01T00:00:00Z")
		insertBaseline(t, raw, "z-new", "Relay limit", "relay.limit = 60. Caused by the queue rewrite.", "2026-02-01T00:00:00Z")
		insertBaseline(t, raw, "m-why", "Queue rewrite", "The relay queue was rewritten.", "2026-01-20T00:00:00Z")
		for i := range 3 * backfillBatchSize {
			insertBaseline(t, raw, fmt.Sprintf("bulk-%03d", i), "Bulk", "Soup of the day.", "2026-01-01T00:00:00Z")
		}
	}

	refPath, raw := newBaselineDB(t)
	fill(raw)
	_ = raw.Close()
	ref := openWaited(t, refPath)
	want := dumpDerived(t, ref.DB())
	_ = ref.Close()

	path, raw := newBaselineDB(t)
	fill(raw)
	_ = raw.Close()
	reached, release := pauseBackfill(t, 3)
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	closed := make(chan error)
	go func() { closed <- st.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a backfill batch was still running")
	case <-time.After(20 * time.Millisecond):
	}
	st.backfillStop()
	close(release)
	if err := <-closed; err != nil {
		t.Fatalf("Close during backfill: %v", err)
	}
	beforeBackfillBatch = func() {}

	raw, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := raw.QueryRow("SELECT COUNT(*) FROM memories WHERE derived_version = 0").Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending == 0 || pending == 3*backfillBatchSize+3 {
		t.Fatalf("%d memories pending after an interrupted backfill", pending)
	}
	insertBaseline(t, raw, "later", "Later", "Written by the old binary after the interruption.", "2999-01-01T00:00:00Z")
	cutoff, err := inboundCutoffLocked(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for after := ""; ; {
		batch, err := loadBackfillBatchTx(ctx, tx, after, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		for _, in := range batch {
			if in.outboundOnly != (in.id != "later") {
				t.Fatalf("%s outboundOnly = %v", in.id, in.outboundOnly)
			}
		}
		after = batch[len(batch)-1].id
	}
	_ = tx.Rollback()
	for _, stmt := range []string{"DELETE FROM memories WHERE id = 'later'", "DELETE FROM memories_fts WHERE memory_id = 'later'"} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = raw.Close()

	st = openWaited(t, path)
	defer st.Close()
	if got := dumpDerived(t, st.DB()); got != want {
		t.Fatalf("resumed backfill differs from an uninterrupted one:\n%s\nwant:\n%s", got, want)
	}
}

func TestOlderDerivationIsRebuiltWithCurrentSlots(t *testing.T) {
	for _, released := range []int{1, 2} {
		path := filepath.Join(t.TempDir(), "holt.db")
		st := openWaited(t, path)
		put(t, st, UpsertInput{ID: "role", Content: "Alice is the manager for billing in Europe."})
		if _, err := st.DB().Exec("UPDATE claims SET slot_key = 'billing.manager'; UPDATE memories SET derived_version = ?", released); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		st = openWaited(t, path)
		if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'role' AND slot_key = 'billing.manager'"); n != 0 {
			t.Fatalf("claims built by derivation version %d kept their slot", released)
		}
		if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'role'"); n != 1 {
			t.Fatalf("%d claims after rebuilding version %d, want 1", n, released)
		}
		_ = st.Close()
	}
}
