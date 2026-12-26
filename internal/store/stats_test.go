package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type recordingDB struct {
	*sql.DB
	queries map[string][]any
}

func (r recordingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.queries[query] = args
	return r.DB.QueryContext(ctx, query, args...)
}

func TestSearchPlansWithoutStatistics(t *testing.T) {
	st := openTest(t, nil)
	c := newScaleCorpus(2)
	for i := range 80 {
		title, content := c.memory(i)
		put(t, st, UpsertInput{Title: title, Content: content, Tags: []string{"bench"}})
	}
	if _, err := st.DB().Exec("DROP TABLE IF EXISTS sqlite_stat1; DROP TABLE IF EXISTS sqlite_stat4; ANALYZE sqlite_schema"); err != nil {
		t.Fatal(err)
	}
	rec := recordingDB{st.DB(), make(map[string][]any)}
	searchQueries = func(*sql.DB) searchDB { return rec }
	t.Cleanup(func() { searchQueries = func(db *sql.DB) searchDB { return db } })
	for i := range 10 {
		for _, q := range []string{c.title[i*7], "why did " + c.title[i*5+3] + " fail", c.words[i] + " " + c.words[i+20]} {
			search(t, st, SearchParams{Query: q, Bucket: "team", Scope: "ops", Now: fixedNow})
		}
	}

	for _, hot := range []string{"SELECT s.entity_id", "FROM entities e", "FROM causal_edges e", "FROM claims c",
		"m.superseded_by IS NOT NULL", "FROM memories m WHERE m.id IN"} {
		found := false
		for q := range rec.queries {
			found = found || strings.Contains(q, hot)
		}
		if !found {
			t.Errorf("no search query containing %q ran", hot)
		}
	}
	for q, args := range rec.queries {
		if !strings.Contains(q, "JOIN") && !strings.Contains(q, "m.id IN") {
			continue
		}
		rows, err := st.DB().Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		for _, step := range plan {
			if strings.Contains(step, "idx_memories_bucket_scope (bucket=? AND scope=?)") ||
				strings.Contains(step, "idx_claims_slot (bucket=? AND scope=?)") {
				t.Errorf("query scans a whole bucket and scope without statistics:\n%s\nplan:\n%s", q, strings.Join(plan, "\n"))
				break
			}
		}
	}
}

func TestCloseDoesNotWaitForAnotherWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "busy.db")
	c := newScaleCorpus(3)
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		title, content := c.memory(i)
		put(t, st, UpsertInput{Title: title, Content: content})
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err = Open(path, nil); err != nil {
		t.Fatal(err)
	}
	for i := 20; i < 420; i++ {
		title, content := c.memory(i)
		put(t, st, UpsertInput{Title: title, Content: content})
	}
	search(t, st, SearchParams{Query: c.title[7], Bucket: "team", Scope: "ops", Now: fixedNow})

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	start := time.Now()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("Close waited %v for another connection's write lock", took)
	}
}

func TestStoreLeavesNoPlannerStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.db")
	writeScaleBaseline(t, path, 60)
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WaitBackfill(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := newScaleCorpus(4)
	for i := range 600 {
		title, content := c.memory(i)
		put(t, st, UpsertInput{Title: title, Content: content})
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'sqlite_stat%'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("found %d planner statistics tables; older binaries rank differently when they exist", n)
	}
}
