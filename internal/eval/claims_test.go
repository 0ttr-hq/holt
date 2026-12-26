package eval

import (
	"context"
	"testing"
)

// Memories that state the same fact share an id up to its last letter.
func family(id string) string { return id[:len(id)-1] }

func TestCorpusClaimsOnlyMeetTheirOwnUpdates(t *testing.T) {
	ctx := context.Background()
	corpus, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ingest(ctx, corpus)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	rows, err := eng.st.DB().Query(`SELECT a.slot_key, a.memory_id, b.memory_id,
			a.superseded_by IS NOT NULL OR b.superseded_by IS NOT NULL
		FROM claims a JOIN claims b ON b.bucket = a.bucket AND b.scope = a.scope AND b.slot_key = a.slot_key AND b.id > a.id
		WHERE a.superseded_by IS NOT NULL OR b.superseded_by IS NOT NULL OR a.conflict_group IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	superseded, conflicts := 0, 0
	for rows.Next() {
		var (
			slot, a, b string
			stale      bool
		)
		if err := rows.Scan(&slot, &a, &b, &stale); err != nil {
			t.Fatal(err)
		}
		if family(eng.toID[a]) != family(eng.toID[b]) {
			t.Errorf("%s: unrelated memories %s and %s meet", slot, eng.toID[a], eng.toID[b])
		}
		if stale {
			superseded++
		} else {
			conflicts++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var claims, shared int
	if err := eng.st.DB().QueryRow("SELECT COUNT(*) FROM claims").Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if err := eng.st.DB().QueryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM claims
		GROUP BY bucket, scope, slot_key HAVING COUNT(DISTINCT memory_id) > 1)`).Scan(&shared); err != nil {
		t.Fatal(err)
	}
	t.Logf("claims=%d shared=%d superseded=%d conflicts=%d", claims, shared, superseded, conflicts)
	if superseded == 0 || conflicts == 0 {
		t.Fatalf("superseded = %d, conflicts = %d, want both above zero", superseded, conflicts)
	}
}
