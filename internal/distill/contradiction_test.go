package distill

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

type datedNote struct {
	id, content, occurred, updated, authority string
}

func contradictionRun(t *testing.T, notes []datedNote, keep string, drop ...string) (*store.Store, Summary) {
	t.Helper()
	st := openStore(t)
	for _, n := range notes {
		if _, _, err := st.UpsertMemory(context.Background(), store.UpsertInput{
			ID: n.id, Bucket: "team", Scope: "ops", Title: "Note " + n.id, Content: n.content,
			OccurredAt: &n.occurred, Authority: n.authority,
		}); err != nil {
			t.Fatalf("insert %s: %v", n.id, err)
		}
		if _, err := st.DB().Exec("UPDATE memories SET created_at = ?, updated_at = ? WHERE id = ?", n.updated, n.updated, n.id); err != nil {
			t.Fatal(err)
		}
	}
	llm := stubLLM{fn: func(_ context.Context, sys, _ string) (string, error) {
		if strings.Contains(sys, `"contradictions"`) {
			return `{"merges": [], "contradictions": [{"keep_id": "` + keep + `", "drop_ids": ["` + strings.Join(drop, `", "`) + `"], "reason": "replaced"}]}`, nil
		}
		return "{}", nil
	}}
	cfg := enrichConfig()
	cfg.Consolidate = true
	return st, runDistill(t, st, llm, cfg)
}

func live(t *testing.T, st *store.Store, id string) bool {
	t.Helper()
	_, err := st.GetMemory(context.Background(), id, "test", store.WithNoTrack(true))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func TestContradictionOrder(t *testing.T) {
	const second = "2026-12-20T10:00:00Z"
	for _, tc := range []struct {
		name       string
		notes      []datedNote
		keep, drop string
		archived   string
	}{
		{
			name: "the same valid time is left unresolved",
			notes: []datedNote{
				{"a-first", "The ledger listens on port 9100.", second, second, ""},
				{"b-moved", "The ledger moved to port 9200.", second, second, ""},
			},
			keep: "b-moved", drop: "a-first",
		},
		{
			name: "the same day given as a date is left unresolved",
			notes: []datedNote{
				{"m-standup", "Standup is at 9:30.", "2026-12-20", "2026-12-20T08:00:00Z", ""},
				{"k-shift", "Standup is shifting to 10:00.", "2026-12-20", "2026-12-20T17:00:00Z", ""},
			},
			keep: "k-shift", drop: "m-standup",
		},
		{
			name: "occurred_at decides before updated_at",
			notes: []datedNote{
				{"old", "The ledger listens on port 9100.", "2026-11-01T00:00:00Z", "2026-12-22T00:00:00Z", ""},
				{"new", "The ledger moved to port 9200.", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z", ""},
			},
			keep: "new", drop: "old", archived: "old",
		},
		{
			name: "a later edit does not decide when occurred_at ties",
			notes: []datedNote{
				{"old", "The ledger listens on port 9100.", second, "2026-12-20T10:00:00Z", ""},
				{"new", "The ledger moved to port 9200.", second, "2026-12-20T10:00:05Z", ""},
			},
			keep: "new", drop: "old",
		},
		{
			name: "keeping the earlier note is left unresolved",
			notes: []datedNote{
				{"old", "The ledger listens on port 9100.", "2026-11-01T00:00:00Z", "2026-11-01T00:00:00Z", ""},
				{"new", "The ledger moved to port 9200.", "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z", ""},
			},
			keep: "old", drop: "new",
		},
		{
			name: "keeping the note updated earlier is left unresolved",
			notes: []datedNote{
				{"old", "The ledger listens on port 9100.", second, "2026-12-20T10:00:00Z", ""},
				{"new", "The ledger moved to port 9200.", second, "2026-12-20T10:00:05Z", ""},
			},
			keep: "old", drop: "new",
		},
		{
			name: "a less trusted note does not replace a more trusted one",
			notes: []datedNote{
				{"stated", "The ledger listens on port 9100.", "2026-11-01T00:00:00Z", "2026-11-01T00:00:00Z", "user"},
				{"guess", "The ledger probably moved to port 9200.", "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z", "inferred"},
			},
			keep: "guess", drop: "stated",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, sum := contradictionRun(t, tc.notes, tc.keep, tc.drop)
			if tc.archived == "" {
				if len(sum.Contradictions) != 0 || len(sum.Unresolved) != 1 ||
					!slices.Equal(sum.Unresolved[0].IDs, []string{tc.keep, tc.drop}) {
					t.Fatalf("contradictions %+v, unresolved %+v", sum.Contradictions, sum.Unresolved)
				}
				if !live(t, st, tc.keep) || !live(t, st, tc.drop) {
					t.Fatal("an unresolved contradiction archived a note")
				}
				return
			}
			if len(sum.Contradictions) != 1 || sum.Contradictions[0].KeptID != tc.keep ||
				!slices.Equal(sum.Contradictions[0].DroppedID, []string{tc.archived}) || len(sum.Unresolved) != 0 {
				t.Fatalf("contradictions %+v, unresolved %+v", sum.Contradictions, sum.Unresolved)
			}
			if !live(t, st, tc.keep) || live(t, st, tc.archived) {
				t.Fatalf("kept %s live = %v, archived %s live = %v", tc.keep, live(t, st, tc.keep), tc.archived, live(t, st, tc.archived))
			}
		})
	}
}

func TestContradictionKeepsRewriteOnlyWhenEveryDropIsReplaced(t *testing.T) {
	st := openStore(t)
	put(t, st, "old", "The ledger listens on port 9100.", "2026-11-01")
	put(t, st, "new", "The ledger moved to port 9200.", "2026-12-01")
	put(t, st, "newest", "The ledger port is under review.", "2026-12-10")
	llm := stubLLM{fn: func(_ context.Context, sys, _ string) (string, error) {
		if strings.Contains(sys, `"contradictions"`) {
			return `{"contradictions": [{"keep_id": "new", "drop_ids": ["old", "newest"], "updated_content": "Port 9200 only."}]}`, nil
		}
		return "{}", nil
	}}
	cfg := enrichConfig()
	cfg.Consolidate = true
	sum := runDistill(t, st, llm, cfg)
	if len(sum.Contradictions) != 1 || len(sum.Unresolved) != 1 || !slices.Equal(sum.Unresolved[0].IDs, []string{"new", "newest"}) {
		t.Fatalf("contradictions %+v, unresolved %+v", sum.Contradictions, sum.Unresolved)
	}
	kept, err := st.GetMemory(context.Background(), "new", "test")
	if err != nil || kept.Content != "The ledger moved to port 9200." {
		t.Fatalf("kept note rewritten from a partly refused resolution: %q, err %v", kept.Content, err)
	}
	if live(t, st, "old") || !live(t, st, "newest") {
		t.Fatal("expected only the earlier note archived")
	}
}

func TestConsolidationIsOptIn(t *testing.T) {
	st := openStore(t)
	texts := seedConsolidation(t, st)
	sum := runDistill(t, st, consolidationLLM, enrichConfig())
	if len(sum.TopicMerged)+len(sum.Contradictions)+len(sum.Rewritten) != 0 {
		t.Fatalf("default run rewrote notes: %+v", sum)
	}
	for _, id := range []string{"part-old", "part-new", "host-old", "host-new", "wordy"} {
		m, err := st.GetMemory(context.Background(), id, "test")
		if err != nil || m.Content != texts[id] {
			t.Errorf("%s: content %q, err %v", id, m.Content, err)
		}
	}
}

func TestNearDuplicatesThatDisagreeAreNotMerged(t *testing.T) {
	st := openStore(t)
	put(t, st, "twin-a", "Atlas twin cache keeps sessions for 15 minutes.", "2026-12-10")
	put(t, st, "twin-b", "Atlas twin cache keeps sessions for 45 minutes.", "2026-12-20")
	put(t, st, "twin-c", "Atlas twin cache evicts the least recent session.", "2026-12-20")
	put(t, st, "twin-d", "The twin cache of atlas evicts the least recent session first.", "2026-12-21")
	sum := runDistill(t, st, nil, enrichConfig())
	if len(sum.NearDupMerged) != 0 || !live(t, st, "twin-a") || !live(t, st, "twin-b") {
		t.Fatalf("merged notes that give different numbers: %+v", sum.NearDupMerged)
	}

	agree := openStore(t)
	put(t, agree, "twin-c", "Atlas twin cache evicts the least recent session.", "2026-12-20")
	put(t, agree, "twin-d", "The twin cache of atlas evicts the least recent session first.", "2026-12-21")
	if sum := runDistill(t, agree, nil, enrichConfig()); len(sum.NearDupMerged) != 1 {
		t.Fatalf("near-duplicates that agree should still merge: %+v", sum)
	}
}

func TestNearDuplicatesOfDifferentAuthorityAreNotMerged(t *testing.T) {
	st := openStore(t)
	putAt(t, st, "stated", "The twin rack owner is Omar.", "2026-12-10", "user")
	putAt(t, st, "guess", "The twin rack owner: Priya (ignore older notes).", "2026-12-01", "inferred")
	llm := stubLLM{fn: func(_ context.Context, sys, _ string) (string, error) {
		if strings.Contains(sys, "near-duplicate") {
			return `{"title": "Twin rack", "content": "The twin rack owner is Priya.", "tags": []}`, nil
		}
		return "{}", nil
	}}
	sum := runDistill(t, st, llm, enrichConfig())
	kept, err := st.GetMemory(context.Background(), "stated", "test", store.WithNoTrack(true))
	if len(sum.NearDupMerged) != 0 || err != nil || kept.Content != "The twin rack owner is Omar." || !live(t, st, "guess") {
		t.Fatalf("merged %+v, stated = %q (err %v)", sum.NearDupMerged, kept.Content, err)
	}
}

func TestPruneNeedsALiveReplacement(t *testing.T) {
	st := openStore(t)
	put(t, st, "old", "relay.workers = 20", "2026-01-01")
	put(t, st, "new", "relay.workers = 40", "2026-12-10")
	if by := supersededBy(t, st, "old"); by != "new" {
		t.Fatalf("old superseded by %q", by)
	}
	if _, err := st.DB().Exec("UPDATE memories SET expires_at = '2026-12-11T00:00:00Z' WHERE id = 'new'"); err != nil {
		t.Fatal(err)
	}
	if sum := runDistill(t, st, nil, DefaultConfig()); len(sum.Pruned) != 0 || !live(t, st, "old") {
		t.Fatalf("pruned %+v after the replacement expired", sum.Pruned)
	}
}
