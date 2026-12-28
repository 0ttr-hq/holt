package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

func TestExtractMentions(t *testing.T) {
	cases := []struct {
		name  string
		texts []string
		want  []string
	}{
		{
			name:  "empty and stopwords only",
			texts: []string{"", "   \n  ", "The quick brown fox and always check the WAL API TTL UTC."},
			want:  nil,
		},
		{
			name:  "proper nouns",
			texts: []string{"Deploy Alice to Kubernetes using SQLite, PostgreSQL, Ollama, Tokyo, Python, AWS, GCP, and NASA."},
			want:  []string{"Alice", "Kubernetes", "SQLite", "PostgreSQL", "Ollama", "Tokyo", "Python", "AWS", "GCP", "NASA"},
		},
		{
			name:  "handles and email exclusion",
			texts: []string{"Ping @alice, (@bob-ops), @0ttr_hq's review, and email alice@acme.com or @a @1234 @bad..name."},
			want:  []string{"@alice", "@bob-ops", "@0ttr_hq"},
		},
		{
			name:  "org repo identifiers and exclusions",
			texts: []string{"Track 0ttr-hq/holt and golang/go; ignore internal/store/sqlite.go, 50/50, 24/7, a/b, GET/POST, personal/team, foo/bar.go, modernc.org/sqlite."},
			want:  []string{"0ttr-hq/holt", "golang/go"},
		},
		{
			name:  "repo URLs and non-repo URL exclusion",
			texts: []string{"See https://github.com/0ttr-hq/holt.git and https://gitlab.com/acme/service and https://bitbucket.org/org1/repo1 and https://codeberg.org/org2/repo2, not http://127.0.0.1:8790/memories/search."},
			want:  []string{"0ttr-hq/holt", "acme/service", "org1/repo1", "org2/repo2"},
		},
		{
			name:  "capitalized multi-word names",
			texts: []string{"Alice Smith flew from San Francisco to New York City for Google Cloud, Amazon Web Services, Acme Corp, Red Hat, and Project Apollo."},
			want:  []string{"Alice Smith", "San Francisco", "New York City", "Google Cloud", "Amazon Web Services", "Acme Corp", "Red Hat", "Project Apollo"},
		},
		{
			name:  "possessives and punctuation boundaries",
			texts: []string{"Alice's House. Bob, Carol\nDave"},
			want:  []string{"Alice", "House", "Bob", "Carol", "Dave"},
		},
		{
			name:  "cross input boundary separation",
			texts: []string{"Alice", "Smith"},
			want:  []string{"Alice", "Smith"},
		},
		{
			name:  "sentence starters and all caps stopwords excluded",
			texts: []string{"Always prefer JSON over XML; check TODO, FIXME, HTTP, HTTPS, SQL, MCP, RRF, and Monday in January."},
			want:  nil,
		},
		{
			name:  "case insensitive deduplication keeps first casing",
			texts: []string{"Alice met alice and @Bob with @bob and 0ttr-hq/holt and 0TTR-HQ/HOLT."},
			want:  []string{"Alice", "@Bob", "0ttr-hq/holt"},
		},
		{
			name:  "standalone prefix stopword ignored when not followed by entity",
			texts: []string{"New checklist. Open settings. Project summary. New York."},
			want:  []string{"New York"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractMentions(tc.texts...)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ExtractMentions(%q) = %#v, want %#v", tc.texts, got, tc.want)
			}
		})
	}
}

func TestMentionsJSONOmitEmpty(t *testing.T) {
	assertOmit := func(name string, emptyObj, filledObj any) {
		t.Helper()
		rawEmpty, err := json.Marshal(emptyObj)
		if err != nil {
			t.Fatalf("%s marshal empty: %v", name, err)
		}
		var mEmpty map[string]any
		if err := json.Unmarshal(rawEmpty, &mEmpty); err != nil {
			t.Fatalf("%s unmarshal empty: %v", name, err)
		}
		if _, exists := mEmpty["mentions"]; exists {
			t.Fatalf("%s: expected mentions omitted when empty, got %s", name, string(rawEmpty))
		}

		rawFilled, err := json.Marshal(filledObj)
		if err != nil {
			t.Fatalf("%s marshal filled: %v", name, err)
		}
		var mFilled map[string]any
		if err := json.Unmarshal(rawFilled, &mFilled); err != nil {
			t.Fatalf("%s unmarshal filled: %v", name, err)
		}
		if _, exists := mFilled["mentions"]; !exists {
			t.Fatalf("%s: expected mentions present when non-empty, got %s", name, string(rawFilled))
		}
	}

	assertOmit("Memory", Memory{ID: "1"}, Memory{ID: "1", Mentions: []string{"Alice"}})
	assertOmit("UpsertResult", UpsertResult{ID: "1"}, UpsertResult{ID: "1", Mentions: []string{"Alice"}})
	assertOmit("SearchResult", SearchResult{ID: "1"}, SearchResult{ID: "1", Mentions: []string{"Alice"}})
	assertOmit("IndexItem", IndexItem{ID: "1"}, IndexItem{ID: "1", Mentions: []string{"Alice"}})
}

func TestMentionsIngestUpdateAndFTSSearch(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Ingest memory with multiple mention types.
	created, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "ment-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Release handoff",
		Content: "Alice Smith and @bob-ops reviewed 0ttr-hq/holt before deploying to Kubernetes.",
		Tags:    []string{"release"},
	})
	if err != nil || !isNew {
		t.Fatalf("UpsertMemory: isNew=%v err=%v", isNew, err)
	}
	wantMentions := []string{"Alice Smith", "@bob-ops", "0ttr-hq/holt", "Kubernetes"}
	if !slices.Equal(created.Mentions, wantMentions) {
		t.Fatalf("created.Mentions = %#v, want %#v", created.Mentions, wantMentions)
	}

	// Verify GetMemory, Search, and Index expose mentions.
	got, err := st.GetMemory(ctx, "ment-1", "test", WithNoTrack(true))
	if err != nil {
		t.Fatalf("GetMemory: %v", err)
	}
	if !slices.Equal(got.Mentions, wantMentions) {
		t.Fatalf("GetMemory.Mentions = %#v, want %#v", got.Mentions, wantMentions)
	}

	// Verify direct FTS5 mentions column match.
	for _, ftsExpr := range []string{
		`mentions:"Alice"`,
		`mentions:"bob"`,
		`mentions:"0ttr"`,
		`mentions:"holt"`,
		`mentions:"Kubernetes"`,
	} {
		var matchedID string
		err := st.DB().QueryRowContext(ctx,
			"SELECT memory_id FROM memories_fts WHERE memories_fts MATCH ?", ftsExpr,
		).Scan(&matchedID)
		if err != nil || matchedID != "ment-1" {
			t.Fatalf("FTS5 MATCH %s: id=%q err=%v", ftsExpr, matchedID, err)
		}
	}

	// Search by each mention category surfaces the memory.
	for _, q := range []string{"@bob-ops", "0ttr-hq/holt", "Kubernetes", "Alice Smith"} {
		res, err := st.Search(ctx, SearchParams{Query: q, Bucket: "team", Limit: 5, NoTrack: true})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if res.Count != 1 || res.Results[0].ID != "ment-1" {
			t.Fatalf("Search(%q) = %+v, want ment-1", q, res)
		}
		if !slices.Equal(res.Results[0].Mentions, wantMentions) {
			t.Fatalf("Search(%q).Mentions = %#v, want %#v", q, res.Results[0].Mentions, wantMentions)
		}
	}

	idx, err := st.Index(ctx, IndexParams{Query: "Kubernetes", Bucket: "team", Limit: 5})
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if idx.Count != 1 || !slices.Equal(idx.Items[0].Mentions, wantMentions) {
		t.Fatalf("Index.Items = %+v, want mentions %#v", idx.Items, wantMentions)
	}

	// Update refreshes mentions and FTS5 index.
	updated, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "ment-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Updated handoff",
		Content: "Carol now owns golang/go with @carol-dev.",
		Tags:    []string{"release"},
	})
	if err != nil || isNew {
		t.Fatalf("UpsertMemory update: isNew=%v err=%v", isNew, err)
	}
	wantUpdated := []string{"Carol", "golang/go", "@carol-dev"}
	if !slices.Equal(updated.Mentions, wantUpdated) {
		t.Fatalf("updated.Mentions = %#v, want %#v", updated.Mentions, wantUpdated)
	}

	var staleID string
	err = st.DB().QueryRowContext(ctx,
		`SELECT memory_id FROM memories_fts WHERE memories_fts MATCH 'mentions:"Kubernetes"'`,
	).Scan(&staleID)
	if err != sql.ErrNoRows {
		t.Fatalf("expected old mention removed from FTS5, got id=%q err=%v", staleID, err)
	}
	resNew, err := st.Search(ctx, SearchParams{Query: "@carol-dev", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil || resNew.Count != 1 || resNew.Results[0].ID != "ment-1" {
		t.Fatalf("expected updated mention searchable, got %+v err=%v", resNew, err)
	}

	// UpdateMemoryConsolidated refreshes mentions too.
	cons, err := st.UpdateMemoryConsolidated(ctx, "ment-1", "Consolidated", "Moved to PostgreSQL with @dan.", []string{"db"}, 2, 0, nil)
	if err != nil {
		t.Fatalf("UpdateMemoryConsolidated: %v", err)
	}
	wantCons := []string{"PostgreSQL", "@dan"}
	if !slices.Equal(cons.Mentions, wantCons) {
		t.Fatalf("consolidated.Mentions = %#v, want %#v", cons.Mentions, wantCons)
	}

	// Memory without mentions stores [] in SQLite and omits in JSON.
	plain, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "ment-empty",
		Bucket:  "personal",
		Scope:   "global",
		Title:   "short note",
		Content: "always check everything carefully",
	})
	if err != nil {
		t.Fatalf("UpsertMemory empty: %v", err)
	}
	if plain.Mentions != nil {
		t.Fatalf("expected nil Mentions for stopword-only note, got %#v", plain.Mentions)
	}
	var rawMentions string
	if err := st.DB().QueryRowContext(ctx, "SELECT mentions FROM memories WHERE id = 'ment-empty'").Scan(&rawMentions); err != nil {
		t.Fatalf("select raw mentions: %v", err)
	}
	if rawMentions != "[]" {
		t.Fatalf("expected SQLite mentions column = '[]', got %q", rawMentions)
	}
}

func TestMentionsMigrationOnLegacyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pre-v12.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}

	stmts := []string{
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
		`CREATE VIRTUAL TABLE memories_fts USING fts5(memory_id UNINDEXED, title, content, tags, scope)`,
		`INSERT INTO memories (id, bucket, scope, title, content, tags_json, source_harness, embedding_json, occurrence_count, access_count, last_accessed_at, created_at, updated_at, expires_at)
		 VALUES ('old-1', 'team', 'backend', 'Legacy note', 'Alice reviewed 0ttr-hq/holt with @bob.', '["ops"]', 'legacy', NULL, 1, 0, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', NULL)`,
		`INSERT INTO memories_fts (memory_id, title, content, tags, scope)
		 VALUES ('old-1', 'Legacy note', 'Alice reviewed 0ttr-hq/holt with @bob.', 'ops', 'backend')`,
	}
	for _, stmt := range stmts {
		if _, err := rawDB.Exec(stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("exec legacy stmt: %v", err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	ctx := context.Background()
	st, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}

	// Verify backfilled mentions on migrated memory.
	mem, err := st.GetMemory(ctx, "old-1", "test", WithNoTrack(true))
	if err != nil {
		_ = st.Close()
		t.Fatalf("GetMemory old-1: %v", err)
	}
	want := []string{"Alice", "0ttr-hq/holt", "@bob"}
	if !slices.Equal(mem.Mentions, want) {
		_ = st.Close()
		t.Fatalf("backfilled mentions = %#v, want %#v", mem.Mentions, want)
	}

	// Verify memories_fts has the mentions column and matches the backfilled data.
	var ftsID string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT memory_id FROM memories_fts WHERE memories_fts MATCH 'mentions:"bob"'`,
	).Scan(&ftsID); err != nil || ftsID != "old-1" {
		_ = st.Close()
		t.Fatalf("migrated FTS5 mentions match failed: id=%q err=%v", ftsID, err)
	}

	res, err := st.Search(ctx, SearchParams{Query: "0ttr-hq/holt", Bucket: "team", Limit: 5, NoTrack: true})
	if err != nil || res.Count != 1 || res.Results[0].ID != "old-1" {
		_ = st.Close()
		t.Fatalf("Search after migration failed: res=%+v err=%v", res, err)
	}

	// New upserts succeed after migration.
	_, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "new-1",
		Bucket:  "team",
		Scope:   "backend",
		Title:   "Post migration",
		Content: "Configured Ollama with @eve.",
	})
	if err != nil || !created {
		_ = st.Close()
		t.Fatalf("UpsertMemory post migration: created=%v err=%v", created, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated db: %v", err)
	}

	// Re-open to verify idempotency.
	st2, err := Open(dbPath, nil)
	if err != nil {
		t.Fatalf("re-Open migrated db: %v", err)
	}
	defer st2.Close()

	cnt, err := st2.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 rows after re-open, got cnt=%d err=%v", cnt, err)
	}
	mem2, err := st2.GetMemory(ctx, "old-1", "test", WithNoTrack(true))
	if err != nil || !slices.Equal(mem2.Mentions, want) {
		t.Fatalf("mentions changed on re-open: mem=%+v err=%v", mem2, err)
	}
}
