package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func seedReplaced(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "top", OccurredAt: day("2026-01-01"), Content: "harbor harbor harbor"})
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "harbor harbor crane limit is ten"})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve.", Supersedes: []string{"old"}})
	for i := range 4 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("other%d", i), OccurredAt: day("2026-01-05"),
			Content: "harbor " + strings.Repeat(fmt.Sprintf("filler%d ", i), 12+4*i)})
	}
}

func TestReplacementTakesThePlaceOfAMemoryReplacedInFull(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 2, Superseded: "include"}), "top", "old", "new")
	for _, mode := range []string{"demote", "exclude"} {
		wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 2, Superseded: mode}), "top", "new")
		wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 1, Superseded: mode}), "top")
	}
}

func TestReplacementAnswersWhenOnlyTheReplacedMemoryMatches(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	put(t, st, UpsertInput{ID: "newest", OccurredAt: day("2026-03-10"), Content: "Lifts are capped at fifteen.", Supersedes: []string{"new"}})
	res := search(t, st, SearchParams{Query: "crane", Superseded: "exclude"})
	wantIDs(t, res, "newest")
	if res.Status != "ok" {
		t.Fatalf("status = %q", res.Status)
	}
	wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 1}), "newest")
	wantIDs(t, search(t, st, SearchParams{Query: "crane", MaxTokens: 1}), "newest")
}

func TestReplacementAlreadyInTheListKeepsItsPlace(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "harbor harbor harbor"})
	put(t, st, UpsertInput{ID: "top", OccurredAt: day("2026-01-11"), Content: "harbor harbor quay"})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "harbor and a much longer text about cranes", Supersedes: []string{"old"}})
	wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 2}), "top", "new")
	wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 2, Superseded: "exclude"}), "top", "new")
}

func TestReplacementIsNotPushedOutByAnother(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old1", OccurredAt: day("2026-01-10"), Content: "harbor harbor harbor harbor"})
	put(t, st, UpsertInput{ID: "old2", OccurredAt: day("2026-01-10"), Content: "harbor harbor harbor pier"})
	put(t, st, UpsertInput{ID: "top", OccurredAt: day("2026-01-11"), Content: "harbor harbor quay stone wall"})
	put(t, st, UpsertInput{ID: "new1", OccurredAt: day("2026-02-10"), Content: "Ask the foreman.", Supersedes: []string{"old1"}})
	put(t, st, UpsertInput{ID: "new2", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve.", Supersedes: []string{"old2"}})
	for _, mode := range []string{"demote", "exclude"} {
		wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 2, Superseded: mode}), "new1", "new2")
	}
}

func TestReplacementOfSeveralMemoriesIsListedOnce(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	put(t, st, UpsertInput{ID: "last", OccurredAt: day("2026-03-01"), Content: "Ask the foreman.", Supersedes: []string{"new", "top"}})
	wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 1}), "last")
	ids := resultIDs(search(t, st, SearchParams{Query: "harbor", Limit: 3, Superseded: "exclude"}))
	slices.Sort(ids)
	if want := []string{"last", "other0", "other1"}; !slices.Equal(ids, want) {
		t.Fatalf("results = %v, want %v", ids, want)
	}
}

func TestReplacementFromAfterTheRangeAskedAboutTakesNoPlace(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	res := search(t, st, SearchParams{Query: "harbor in january 2026", Limit: 3, Now: fixedNow})
	if slices.Contains(resultIDs(res), "new") {
		t.Fatalf("results = %v, want none from after the range", resultIDs(res))
	}
	if res := search(t, st, SearchParams{Query: "harbor in february 2026", Limit: 3, Now: fixedNow}); !slices.Contains(resultIDs(res), "new") {
		t.Fatalf("results = %v, want new", resultIDs(res))
	}
}

func TestLiftedReplacementReportsItsOpenConflict(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane moves thirty boxes an hour."})
	put(t, st, UpsertInput{ID: "middle", OccurredAt: day("2026-01-20"), Content: "Ask the foreman.", Supersedes: []string{"old"}})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "relay.limit = 40", Supersedes: []string{"middle"}})
	put(t, st, UpsertInput{ID: "rival", OccurredAt: day("2026-02-10"), Content: "relay.limit = 60"})
	put(t, st, UpsertInput{ID: "weak", OccurredAt: day("2026-01-05"), Content: "A long list of yard equipment that has one crane somewhere in it, " +
		"next to the ladders, the ropes, the buckets, and the spare tyres."})
	want := []Conflict{{Slot: "relay.limit", Values: []ConflictValue{{Value: "40", MemoryID: "new"}, {Value: "60", MemoryID: "rival"}}}}
	for _, tc := range []struct {
		mode  string
		limit int
		ids   []string
	}{
		{"demote", 1, []string{"new", "rival"}},
		{"exclude", 1, []string{"new", "rival"}},
		{"demote", 10, []string{"new", "rival", "weak", "old", "middle"}},
		{"exclude", 10, []string{"new", "rival", "weak"}},
	} {
		res := search(t, st, SearchParams{Query: "crane", Limit: tc.limit, Superseded: tc.mode})
		wantIDs(t, res, tc.ids...)
		if res.Status != "conflict" || !reflect.DeepEqual(res.Conflicts, want) {
			t.Fatalf("%s limit %d: status %q, conflicts %+v, want conflict and %+v", tc.mode, tc.limit, res.Status, res.Conflicts, want)
		}
	}
}

func TestReplacementBringsWhatTheReplacedMemoryWouldHavePulledIn(t *testing.T) {
	weak := UpsertInput{ID: "weak", OccurredAt: day("2026-01-05"), Content: "A long note on the yard that mentions the crane once, near the end of it, after the ropes and the buckets."}
	withGates := func(t *testing.T, st *Store, from string) {
		put(t, st, UpsertInput{ID: "gates", OccurredAt: day("2026-03-10"), Content: "Gates open at seven now."})
		link(t, st, LinkInput{EarlierID: from, LaterID: "gates", EarlierQuote: "The yard opens at six", LaterQuote: "Gates open at seven now"})
	}
	t.Run("statement link", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane crane crane moves ten tons. The yard opens at six."})
		put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve."})
		put(t, st, weak)
		replaceBy(t, st, [2]string{"old", "new"})
		withGates(t, st, "old")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2}), "new", "weak", "gates")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2, Superseded: "exclude"}), "new", "weak")
	})
	t.Run("conflict on the replacement", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane crane crane moves ten tons. The yard opens at six."})
		put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "relay.limit = 40"})
		put(t, st, UpsertInput{ID: "rival", OccurredAt: day("2026-02-10"), Content: "relay.limit = 60"})
		put(t, st, weak)
		replaceBy(t, st, [2]string{"old", "new"})
		withGates(t, st, "old")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2}), "new", "rival", "weak", "gates")
		for budget := 5; budget <= 60; budget += 5 {
			ids := resultIDs(search(t, st, SearchParams{Query: "crane", Limit: 2, MaxTokens: budget}))
			if ids[0] != "new" || (len(ids) > 1 && ids[1] != "rival") {
				t.Fatalf("budget %d: results = %v, want new, then rival before anything else", budget, ids)
			}
		}
	})
	t.Run("no replacement takes its place", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane crane crane crane moves ten tons."})
		put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve."})
		put(t, st, UpsertInput{ID: "a", OccurredAt: day("2026-01-11"), Content: "The crane crane crane moves. The yard opens at six."})
		put(t, st, UpsertInput{ID: "b", OccurredAt: day("2026-01-12"), Content: "Ask the foreman."})
		replaceBy(t, st, [2]string{"old", "new"}, [2]string{"a", "b"}, [2]string{"b", "a"})
		withGates(t, st, "a")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2}), "new", "gates", "old", "b")
	})
	t.Run("replacement on the page by its own rank", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane crane crane moves ten tons. The yard opens at six."})
		put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "The crane crane crane is capped at twelve tons."})
		put(t, st, UpsertInput{ID: "inspections", OccurredAt: day("2026-02-11"), Content: "Crane crane inspections run on Mondays."})
		put(t, st, weak)
		replaceBy(t, st, [2]string{"old", "new"})
		withGates(t, st, "old")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2}), "new", "inspections")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 3}), "new", "inspections", "weak")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 4}), "new", "inspections", "weak", "gates", "old")
	})
	t.Run("stale claims", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "old", Title: "Crane crane crane", OccurredAt: day("2026-01-10"), Content: "relay.limit = 40\nrelay.port = 9100"})
		put(t, st, UpsertInput{ID: "limit", OccurredAt: day("2026-02-10"), Content: "relay.limit = 60"})
		put(t, st, UpsertInput{ID: "port", OccurredAt: day("2026-03-10"), Content: "relay.port = 9200"})
		put(t, st, weak)
		if by := supersededBy(t, st, "old"); by == "" {
			t.Fatal("setup: old is not replaced in full")
		}
		if ids := resultIDs(search(t, st, SearchParams{Query: "crane", Limit: 1, Superseded: "include"})); ids[0] != "old" {
			t.Fatalf("setup: results = %v, want old first", ids)
		}
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2}), "weak", "limit")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 4}), "weak", "limit", "port", "old")
		wantIDs(t, search(t, st, SearchParams{Query: "crane", Limit: 2, Superseded: "exclude"}), "weak", "limit")
	})
}

func replaceBy(t *testing.T, st *Store, pairs ...[2]string) {
	t.Helper()
	for _, p := range pairs {
		if _, err := st.DB().Exec("UPDATE memories SET superseded_by = ? WHERE id = ?", p[1], p[0]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplacementCycleTakesNoPlace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pairs [][2]string
		stale []string
	}{
		{"two", [][2]string{{"a", "b"}, {"b", "a"}}, []string{"a", "b"}},
		{"chain into a cycle", [][2]string{{"a", "b"}, {"b", "c"}, {"c", "b"}}, []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			put(t, st, UpsertInput{ID: "a", Content: "harbor harbor harbor"})
			put(t, st, UpsertInput{ID: "b", Content: "harbor harbor crane limit is ten"})
			put(t, st, UpsertInput{ID: "c", Content: "Lifts are capped at twelve."})
			put(t, st, UpsertInput{ID: "current", Content: "A long note on the yard that mentions the harbor once, near the end of it."})
			replaceBy(t, st, tc.pairs...)
			for limit := 1; limit <= 5; limit++ {
				wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: limit, Superseded: "exclude"}), "current")
				ids := resultIDs(search(t, st, SearchParams{Query: "harbor", Limit: limit}))
				if ids[0] != "current" {
					t.Fatalf("limit %d: results = %v, want current first", limit, ids)
				}
				if limit == 1 && len(ids) != 1 {
					t.Fatalf("results = %v, want current alone", ids)
				}
				slices.Sort(ids)
				if len(slices.Compact(slices.Clone(ids))) != len(ids) {
					t.Fatalf("limit %d: results = %v, want no duplicates", limit, ids)
				}
				if limit == 5 && !slices.Equal(ids, append(slices.Clone(tc.stale), "current")) {
					t.Fatalf("results = %v, want %v and current", ids, tc.stale)
				}
			}
		})
	}
}

func TestEndOfAReplacementChainTakesThePlace(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", OccurredAt: day("2026-01-10"), Content: "harbor harbor crane limit is ten"})
	put(t, st, UpsertInput{ID: "b", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve.", Supersedes: []string{"a"}})
	put(t, st, UpsertInput{ID: "c", OccurredAt: day("2026-03-10"), Content: "Ask the foreman.", Supersedes: []string{"b"}})
	put(t, st, UpsertInput{ID: "d", OccurredAt: day("2026-04-10"), Content: "The rule is on the notice board.", Supersedes: []string{"c"}})
	put(t, st, UpsertInput{ID: "weak", OccurredAt: day("2026-01-05"), Content: "A long note on the yard that mentions the harbor once, near the end of it."})
	for _, mode := range []string{"demote", "exclude"} {
		wantIDs(t, search(t, st, SearchParams{Query: "harbor", Limit: 1, Superseded: mode}), "d")
	}
	wantIDs(t, search(t, st, SearchParams{Query: "harbor", Superseded: "exclude"}), "d", "weak")
	res := search(t, st, SearchParams{Query: "harbor"})
	if ids := resultIDs(res); !slices.Equal(ids[:2], []string{"d", "weak"}) {
		t.Fatalf("results = %v, want d then weak ahead of the replaced memories", ids)
	}
	if a := result(t, res, "a"); !a.Superseded || a.SupersededBy != "d" {
		t.Fatalf("a = superseded %v by %q, want d", a.Superseded, a.SupersededBy)
	}
}

func TestReplacementOutOfReachIsNeverLifted(t *testing.T) {
	expired := "2020-01-01T00:00:00Z"
	for _, tc := range []struct {
		name  string
		new   UpsertInput
		first string
		chain bool
	}{
		{"another scope", UpsertInput{Scope: "other"}, "old", false},
		{"another bucket", UpsertInput{Bucket: "personal"}, "old", false},
		{"expired", UpsertInput{ExpiresAt: &expired}, "old", false},
		{"another scope at the end of a chain", UpsertInput{Scope: "other"}, "middle", true},
		{"another bucket at the end of a chain", UpsertInput{Bucket: "personal"}, "middle", true},
		{"expired at the end of a chain", UpsertInput{ExpiresAt: &expired}, "middle", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			put(t, st, UpsertInput{ID: "old", Content: "harbor harbor crane limit is ten"})
			put(t, st, UpsertInput{ID: "weak", Content: "A long note on the yard that mentions the harbor once, near the end of it."})
			tc.new.ID, tc.new.Content = "new", "Lifts are capped at twelve."
			put(t, st, tc.new)
			if tc.chain {
				put(t, st, UpsertInput{ID: "middle", Content: "Ask the foreman."})
				replaceBy(t, st, [2]string{"old", "middle"}, [2]string{"middle", "new"})
			} else {
				replaceBy(t, st, [2]string{"old", "new"})
			}
			for _, mode := range []string{"demote", "exclude"} {
				for _, p := range []SearchParams{{Bucket: "team", Scope: "ops"}, {Scope: "ops"}, {Bucket: "team"}, {}} {
					p.Query, p.Superseded, p.Limit = "harbor", mode, 1
					wantIDs(t, search(t, st, p), tc.first)
					p.Limit = 10
					res := search(t, st, p)
					ids := resultIDs(res)
					if !slices.Equal(ids[:2], []string{tc.first, "weak"}) || slices.Contains(ids, "new") {
						t.Fatalf("%s %+v: results = %v, want %s then weak, without new", mode, p, ids, tc.first)
					}
					if r := res.Results[0]; r.Superseded || r.SupersededBy != "" {
						t.Fatalf("%s: %s is superseded by %q, want current", mode, r.ID, r.SupersededBy)
					}
				}
			}
		})
	}
}

func TestIndexPagesKeepReplacedMemoriesLast(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	put(t, st, UpsertInput{ID: "newest", OccurredAt: day("2026-03-10"), Content: "Ask the foreman.", Supersedes: []string{"new"}})
	page := func(offset, limit int) []string {
		idx, err := st.Index(context.Background(), IndexParams{Query: "harbor", Offset: offset, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if idx.Total != 7 {
			t.Fatalf("offset %d limit %d: total = %d, want 7", offset, limit, idx.Total)
		}
		ids := make([]string, len(idx.Items))
		for i, item := range idx.Items {
			ids[i] = item.ID
		}
		return ids
	}
	want := []string{"top", "other0", "other1", "other2", "other3", "old", "new"}
	for limit := 1; limit <= 8; limit++ {
		var got []string
		for offset := 0; offset < len(want); offset += limit {
			got = append(got, page(offset, limit)...)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("pages of %d = %v, want %v", limit, got, want)
		}
	}
}

func TestReplacementsNeverGrowThePage(t *testing.T) {
	st := openTest(t, nil)
	seedReplaced(t, st)
	put(t, st, UpsertInput{ID: "gone", OccurredAt: day("2026-01-11"), Content: "harbor harbor harbor pier"})
	put(t, st, UpsertInput{ID: "last", OccurredAt: day("2026-02-11"), Content: "Ask the foreman.", Supersedes: []string{"gone"}})
	for mode, all := range map[string]int{"demote": 9, "exclude": 7} {
		for limit := 1; limit <= 10; limit++ {
			res := search(t, st, SearchParams{Query: "harbor", Limit: limit, Superseded: mode})
			if want := min(limit, all); res.Count != want {
				t.Errorf("%s limit %d: results = %v, want %d", mode, limit, resultIDs(res), want)
			}
		}
	}
}

func TestLiftedFirstResultIsKeptOverBudget(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "harbor harbor crane limit is ten"})
	put(t, st, UpsertInput{ID: "middle", OccurredAt: day("2026-01-20"), Content: "Ask the foreman.", Supersedes: []string{"old"}})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: strings.Repeat("Lifts are capped at twelve. ", 30), Supersedes: []string{"middle"}})
	put(t, st, UpsertInput{ID: "weak", OccurredAt: day("2026-01-05"), Content: "A long note on the yard that mentions the harbor once, near the end of it."})
	for _, mode := range []string{"demote", "exclude"} {
		alone := search(t, st, SearchParams{Query: "harbor", Limit: 1, Superseded: mode})
		wantIDs(t, alone, "new")
		for _, budget := range []int{1, 50, alone.EstimatedTokens} {
			res := search(t, st, SearchParams{Query: "harbor", MaxTokens: budget, Superseded: mode})
			wantIDs(t, res, "new")
			if res.EstimatedTokens != alone.EstimatedTokens {
				t.Fatalf("%s budget %d: %d tokens, want %d", mode, budget, res.EstimatedTokens, alone.EstimatedTokens)
			}
		}
	}
}

func TestLiftedReplacementThatIsItselfOutdated(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		seed        func(*testing.T, *Store)
		want        LeftOut
	}{
		{"statement link", "crane", func(t *testing.T, st *Store) {
			put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "The crane crane moves ten tons."})
			put(t, st, UpsertInput{ID: "middle", OccurredAt: day("2026-01-20"), Content: "Ask the foreman.", Supersedes: []string{"old"}})
			put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Lifts are capped at twelve.", Supersedes: []string{"middle"}})
			put(t, st, UpsertInput{ID: "newer", OccurredAt: day("2026-03-10"), Content: "The cap on lifts is now fifteen."})
			link(t, st, LinkInput{EarlierID: "new", LaterID: "newer", EarlierQuote: "Lifts are capped at twelve", LaterQuote: "The cap on lifts is now fifteen"})
		}, LeftOut{ID: "new", Outdated: OutdatedNote, OccurredAt: "2026-02-10T00:00:00Z", Statements: []string{"Lifts are capped at twelve"}}},
		{"stale claim", "crane limit", func(t *testing.T, st *Store) {
			put(t, st, UpsertInput{ID: "old", Title: "Crane limit crane limit", OccurredAt: day("2026-01-10"), Content: "Crane limit."})
			put(t, st, UpsertInput{ID: "middle", OccurredAt: day("2026-01-20"), Content: "Ask the foreman.", Supersedes: []string{"old"}})
			put(t, st, UpsertInput{ID: "sign", Title: "Crane limit", OccurredAt: day("2026-01-05"), Content: "The crane limit sign is red."})
			put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "relay.limit = 40\nrelay.owner = harbor crew", Supersedes: []string{"middle"}})
			put(t, st, UpsertInput{ID: "newer", OccurredAt: day("2026-03-10"), Content: "relay.limit = 60"})
		}, LeftOut{ID: "new", Outdated: OutdatedForQuestion, OccurredAt: "2026-02-10T00:00:00Z", Statements: []string{"relay.limit = 40"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			tc.seed(t, st)
			put(t, st, UpsertInput{ID: "weak", Title: "Crane limit", OccurredAt: day("2026-01-05"), Content: "The crane limit sign is yellow."})
			if ids := resultIDs(search(t, st, SearchParams{Query: tc.query, Limit: 1, Superseded: "include"})); ids[0] != "old" {
				t.Fatalf("setup: results = %v, want old first", ids)
			}
			idx, err := st.Index(context.Background(), IndexParams{Query: tc.query, Limit: 1})
			if err != nil || idx.Items[0].ID == "new" || idx.Items[0].ID == "newer" {
				t.Fatalf("setup: index = %+v, %v, want another note ahead of new and newer", idx.Items, err)
			}

			demote := search(t, st, SearchParams{Query: tc.query, Limit: 1})
			wantIDs(t, demote, "newer", "new")
			if r := demote.Results[1]; r.Outdated != tc.want.Outdated || r.ReplacedBy != "newer" || r.Superseded {
				t.Fatalf("new = outdated %q by %q, superseded %v", r.Outdated, r.ReplacedBy, r.Superseded)
			}
			exclude := search(t, st, SearchParams{Query: tc.query, Limit: 1, Superseded: "exclude"})
			wantIDs(t, exclude, "newer")
			if got := exclude.Results[0].Replaces; !reflect.DeepEqual(got, []LeftOut{tc.want}) {
				t.Fatalf("replaces = %+v, want %+v", got, tc.want)
			}

			for limit := 1; limit <= 5; limit++ {
				for budget := 0; budget <= 120; budget += 5 {
					res := search(t, st, SearchParams{Query: tc.query, Limit: limit, MaxTokens: budget, Superseded: "exclude"})
					ids, left := resultIDs(res), leftOut(res)
					settled := left["new"] == "newer" && !slices.Contains(ids, "new")
					if slices.Contains(ids, "old") || settled != slices.Contains(ids, "newer") || (!settled && (limit == 1 || budget == 0)) {
						t.Fatalf("limit %d budget %d: results %v, left out %v", limit, budget, ids, left)
					}
					if budget > 0 {
						continue
					}
					for _, r := range res.Results {
						for _, s := range r.OutdatedStatements {
							if !slices.Contains(ids, s.ReplacedBy) {
								t.Fatalf("limit %d budget %d: %s names the absent %s", limit, budget, r.ID, s.ReplacedBy)
							}
						}
					}
				}
			}
		})
	}
}
