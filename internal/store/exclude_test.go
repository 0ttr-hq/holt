package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func leftOut(res SearchResponse) map[string]string {
	out := make(map[string]string)
	for _, r := range res.Results {
		for _, l := range r.Replaces {
			out[l.ID] = r.ID
		}
	}
	return out
}

func sameResponse(t *testing.T, name string, got, want SearchResponse) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s: responses differ\n got %s\nwant %s", name, g, w)
	}
}

func seedGymChain(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "a", Title: "Gym", OccurredAt: day("2026-01-10"), Content: "Gym membership costs 30 a month."})
	put(t, st, UpsertInput{ID: "b", Title: "Gym", OccurredAt: day("2026-02-10"), Content: "Gym membership now costs 35 a month."})
	put(t, st, UpsertInput{ID: "c", Title: "Gym", OccurredAt: day("2026-03-10"), Content: "Gym membership went up again, to 40 a month."})
	link(t, st, LinkInput{EarlierID: "a", LaterID: "b", EarlierQuote: "Gym membership costs 30 a month", LaterQuote: "Gym membership now costs 35 a month"})
	link(t, st, LinkInput{EarlierID: "b", LaterID: "c", EarlierQuote: "Gym membership now costs 35 a month", LaterQuote: "Gym membership went up again, to 40 a month"})
}

func seedLongChain(t *testing.T, st *Store) {
	t.Helper()
	detail := strings.Repeat(" The front desk keeps the signed forms in a blue folder.", 8)
	put(t, st, UpsertInput{ID: "a", Title: "Gym gym gym membership cost", OccurredAt: day("2026-01-10"), Content: "Gym membership costs 30 a month."})
	put(t, st, UpsertInput{ID: "b", Title: "Gym gym membership cost", OccurredAt: day("2026-02-10"), Content: "Gym membership now costs 35 a month." + detail})
	put(t, st, UpsertInput{ID: "c", Title: "Gym", OccurredAt: day("2026-03-10"), Content: "Gym membership then costs 38 a month." + detail})
	put(t, st, UpsertInput{ID: "d", Title: "Gym", OccurredAt: day("2026-04-10"), Content: "Gym membership went up again, to 40 a month."})
	link(t, st, LinkInput{EarlierID: "a", LaterID: "b", EarlierQuote: "Gym membership costs 30 a month", LaterQuote: "Gym membership now costs 35 a month"})
	link(t, st, LinkInput{EarlierID: "b", LaterID: "c", EarlierQuote: "Gym membership now costs 35 a month", LaterQuote: "Gym membership then costs 38 a month"})
	link(t, st, LinkInput{EarlierID: "c", LaterID: "d", EarlierQuote: "Gym membership then costs 38 a month", LaterQuote: "Gym membership went up again, to 40 a month"})
}

func seedChangeBack(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "a", Title: "Pool", OccurredAt: day("2026-01-10"), Content: "The pool limit is 30 people."})
	put(t, st, UpsertInput{ID: "b", Title: "Pool", OccurredAt: day("2026-02-10"), Content: "The pool limit is now 40 people."})
	put(t, st, UpsertInput{ID: "c", Title: "Pool", OccurredAt: day("2026-03-10"), Content: "The pool limit change was reverted."})
	link(t, st, LinkInput{EarlierID: "a", LaterID: "b", EarlierQuote: "The pool limit is 30 people", LaterQuote: "The pool limit is now 40 people"})
	link(t, st, LinkInput{EarlierID: "b", LaterID: "c", EarlierQuote: "The pool limit is now 40 people", LaterQuote: "The pool limit change was reverted"})
}

func seedTrip(t *testing.T, st *Store, more string) {
	t.Helper()
	put(t, st, UpsertInput{ID: "plan", Title: "Bus bus leaves", OccurredAt: day("2026-01-10"),
		Content: "Bus leaves at eight. Lunch is at noon. Bring a coat." + more})
	put(t, st, UpsertInput{ID: "bus", Title: "Bus", OccurredAt: day("2026-02-10"), Content: "Bus leaves at nine."})
	put(t, st, UpsertInput{ID: "lunch", Title: "Food", OccurredAt: day("2026-02-11"),
		Content: "Lunch is at one. The kitchen asked for a head count by the evening before, and for a list of allergies."})
	link(t, st, LinkInput{EarlierID: "plan", LaterID: "bus", EarlierQuote: "Bus leaves at eight", LaterQuote: "Bus leaves at nine"})
	link(t, st, LinkInput{EarlierID: "plan", LaterID: "lunch", EarlierQuote: "Lunch is at noon", LaterQuote: "Lunch is at one"})
}

func seedPotteryWithOthers(t *testing.T, st *Store) {
	t.Helper()
	seedPottery(t, st)
	link(t, st, potteryLink())
	put(t, st, UpsertInput{ID: "glaze", Title: "Glaze", OccurredAt: day("2026-01-20"), Content: "The pottery glaze order arrives on Friday."})
	put(t, st, UpsertInput{ID: "kiln", Title: "Kiln", OccurredAt: day("2026-01-21"), Content: "The class kiln needs a new door seal."})
}

func seedLedger(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "old", Title: "Ledger", OccurredAt: day("2026-01-10"), Content: "ledger.port = 9100\nledger.owner = harbor crew"})
	put(t, st, UpsertInput{ID: "new", Title: "Ledger move", OccurredAt: day("2026-02-10"), Content: "ledger.port = 9200"})
}

func seedSupersededMiddle(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "first", Title: "Relay shelf", OccurredAt: day("2026-01-10"), Content: "We keep thirty crates on the relay shelf."})
	put(t, st, UpsertInput{ID: "middle", Title: "Relay", OccurredAt: day("2026-02-10"), Content: "relay.limit = 40"})
	put(t, st, UpsertInput{ID: "last", Title: "Relay", OccurredAt: day("2026-03-10"), Content: "relay.limit = 60"})
	link(t, st, LinkInput{EarlierID: "first", LaterID: "middle", EarlierQuote: "We keep thirty crates on the relay shelf", LaterQuote: "relay.limit = 40"})
}

func TestExcludeNamesALeftOutResultOnItsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, stale, live string
		seed              func(*testing.T, *Store)
		want              LeftOut
	}{
		{"statement link", "where does the pottery class meet", "should I bring an apron to pottery class",
			func(t *testing.T, st *Store) { seedPottery(t, st); link(t, st, potteryLink()) },
			LeftOut{ID: "old", Outdated: OutdatedForQuestion, OccurredAt: "2026-01-10T00:00:00Z", Statements: []string{"Pottery class meets in the annex"}}},
		{"claim", "ledger port", "ledger owner", seedLedger,
			LeftOut{ID: "old", Outdated: OutdatedForQuestion, OccurredAt: "2026-01-10T00:00:00Z", Statements: []string{"ledger.port = 9100"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			tc.seed(t, st)
			res := search(t, st, SearchParams{Query: tc.stale, Superseded: "exclude"})
			wantIDs(t, res, "new")
			if got := res.Results[0].Replaces; !reflect.DeepEqual(got, []LeftOut{tc.want}) {
				t.Fatalf("replaces = %+v, want %+v", got, tc.want)
			}
			live := search(t, st, SearchParams{Query: tc.live})
			result(t, live, "old")
			for _, mode := range []string{"exclude", "include"} {
				sameResponse(t, mode+" on a question about the part that holds", search(t, st, SearchParams{Query: tc.live, Superseded: mode}), live)
			}
		})
	}
}

func TestExcludeCollapsesAChainAtEveryLimitAndBudget(t *testing.T) {
	for _, tc := range []struct {
		name, query, last string
		seed              func(*testing.T, *Store)
		gone              []string
	}{
		{"chain", "how much does the gym membership cost", "c", seedGymChain, []string{"a", "b"}},
		{"long chain", "how much does the gym membership cost", "d", seedLongChain, []string{"a", "b", "c"}},
		{"change back", "what is the pool limit", "c", seedChangeBack, []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			tc.seed(t, st)
			full := search(t, st, SearchParams{Query: tc.query, Superseded: "exclude"})
			wantIDs(t, full, tc.last)
			var got []string
			for _, l := range full.Results[0].Replaces {
				got = append(got, l.ID)
			}
			if slices.Sort(got); !slices.Equal(got, tc.gone) {
				t.Fatalf("left out %v, want %v", got, tc.gone)
			}
			for _, limit := range []int{1, 3} {
				for budget := 0; budget <= 300; budget += 15 {
					res := search(t, st, SearchParams{Query: tc.query, Superseded: "exclude", Limit: limit, MaxTokens: budget})
					wantIDs(t, res, tc.last)
					if len(leftOut(res)) != len(tc.gone) {
						t.Fatalf("limit %d budget %d: left out %v, want %v", limit, budget, leftOut(res), tc.gone)
					}
				}
			}
		})
	}
}

func TestExcludeKeepsAMarkedResultWhenLeavingItOutIsUnsafe(t *testing.T) {
	where, annex := "where does the pottery class meet", "pottery class annex"
	disputeOf := func(id, content string) func(*testing.T, *Store) {
		return func(t *testing.T, st *Store) {
			seedPottery(t, st)
			on := map[string]string{"old": "2026-01-10", "new": "2026-02-10"}[id]
			put(t, st, UpsertInput{ID: id, Title: "Pottery", OccurredAt: day(on), Content: content + "\nkiln.limit = 40"})
			put(t, st, UpsertInput{ID: "rival", Title: "Sheet", OccurredAt: day(on), Content: "kiln.limit = 60"})
			link(t, st, potteryLink())
		}
	}
	oldText, newText := "Pottery class meets in the annex on Wednesdays.", "The pottery class now meets in the main hall."
	disputeLink := func(t *testing.T, st *Store, id string) {
		seedPottery(t, st)
		link(t, st, potteryLink())
		on := map[string]string{"old": "2026-01-10", "new": "2026-02-10"}[id]
		quote := map[string]string{"old": "Bring your own apron", "new": "pottery class now meets in the main hall"}[id]
		put(t, st, UpsertInput{ID: "rival", Title: "Sheet", OccurredAt: day(on), Content: "Smocks are handed out at the door."})
		if out := link(t, st, LinkInput{EarlierID: id, LaterID: "rival", EarlierQuote: quote, LaterQuote: "Smocks are handed out at the door"}); out.Link.State != LinkConflict {
			t.Fatalf("setup: link = %+v, want a conflict", out)
		}
	}
	for _, tc := range []struct {
		name, query, status string
		seed                func(*testing.T, *Store)
		marked              string
	}{
		{"why-question", "why does gym membership cost more", statusOK, seedGymChain, "a"},
		{"claim conflict on the outdated note", annex, statusConflict, disputeOf("old", oldText), "old"},
		{"claim conflict on the replacement", where, statusConflict, disputeOf("new", newText), "old"},
		{"unreported claim conflict on the replacement", annex, statusOK, disputeOf("new", newText), "old"},
		{"unreported conflict link on the outdated note", where, statusOK, func(t *testing.T, st *Store) { disputeLink(t, st, "old") }, "old"},
		{"conflict link on the replacement", where, statusConflict, func(t *testing.T, st *Store) { disputeLink(t, st, "new") }, "old"},
		{"the rest names a person", "who runs the standup at 9:30", statusOK, func(t *testing.T, st *Store) {
			put(t, st, UpsertInput{ID: "n1", Title: "Standup", OccurredAt: day("2026-01-05"), Content: "The team standup is at 9:30. The notes go to Alice."})
			put(t, st, UpsertInput{ID: "n2", Title: "Standup change", OccurredAt: day("2026-03-05"), Content: "The team standup is now at 10:00."})
			link(t, st, LinkInput{EarlierID: "n1", LaterID: "n2", EarlierQuote: "The team standup is at 9:30", LaterQuote: "The team standup is now at 10:00"})
		}, "n1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			tc.seed(t, st)
			demote := search(t, st, SearchParams{Query: tc.query})
			if r := result(t, demote, tc.marked); r.Outdated == "" || demote.Status != tc.status {
				t.Fatalf("setup: %s is marked %q, status %q, want a mark and %q", tc.marked, r.Outdated, demote.Status, tc.status)
			}
			sameResponse(t, "exclude", search(t, st, SearchParams{Query: tc.query, Superseded: "exclude"}), demote)
		})
	}
}

func TestExcludeUnderABudget(t *testing.T) {
	for _, more := range []string{"", strings.Repeat(" The hill path is steep and gets slippery after rain.", 12)} {
		st := openTest(t, nil)
		seedTrip(t, st, more)
		q := "bus at eight"
		full := search(t, st, SearchParams{Query: q, Superseded: "exclude"})
		wantIDs(t, full, "bus", "lunch")
		if got := leftOut(full); got["plan"] != "bus" {
			t.Fatalf("left out %v, want plan on bus", got)
		}
		var cut, fits, planCut int
		for budget := 1; budget <= 300; budget += 7 {
			exclude := search(t, st, SearchParams{Query: q, Superseded: "exclude", MaxTokens: budget})
			demote := search(t, st, SearchParams{Query: q, MaxTokens: budget})
			if !slices.Contains(resultIDs(demote), "lunch") {
				sameResponse(t, fmt.Sprintf("budget %d", budget), exclude, demote)
				cut++
				continue
			}
			fits++
			if !slices.Contains(resultIDs(demote), "plan") {
				planCut++
			}
			wantIDs(t, exclude, "bus", "lunch")
			if len(leftOut(exclude)) != 1 {
				t.Fatalf("budget %d: plan is not left out", budget)
			}
		}
		if cut == 0 || fits == 0 || (more != "" && planCut == 0) {
			t.Fatalf("budgets did not cover every case: cut %d, fits %d, plan cut %d", cut, fits, planCut)
		}
	}
}

func TestExcludeKeepsAChainWhoseCurrentNoteTheBudgetCuts(t *testing.T) {
	st := openTest(t, nil)
	seedGymChain(t, st)
	put(t, st, UpsertInput{ID: "c", Title: "Gym", OccurredAt: day("2026-03-10"), Content: "Gym membership went up again, to 40 a month. " +
		strings.Repeat("The front desk keeps the signed forms in a blue folder. ", 20)})
	link(t, st, LinkInput{EarlierID: "b", LaterID: "c", EarlierQuote: "Gym membership now costs 35 a month", LaterQuote: "Gym membership went up again, to 40 a month"})
	put(t, st, UpsertInput{ID: "top", Title: "Gym membership cost", OccurredAt: day("2025-12-01"), Content: "How much does the gym membership cost? Ask how much the gym membership cost is."})
	q := "how much does the gym membership cost"
	full := search(t, st, SearchParams{Query: q, Superseded: "exclude"})
	wantIDs(t, full, "top", "c")
	if got := leftOut(full); len(got) != 2 {
		t.Fatalf("left out %v, want a and b", got)
	}
	demote := search(t, st, SearchParams{Query: q, MaxTokens: 100})
	if ids := resultIDs(demote); slices.Contains(ids, "c") || !slices.Contains(ids, "a") || !slices.Contains(ids, "b") {
		t.Fatalf("setup: results within the budget = %v", ids)
	}
	sameResponse(t, "exclude", search(t, st, SearchParams{Query: q, Superseded: "exclude", MaxTokens: 100}), demote)
}

func TestExcludeGivesFreedRoomToTheNextResultAndNeverRefills(t *testing.T) {
	st := openTest(t, nil)
	seedPotteryWithOthers(t, st)
	q := "where does the pottery class meet"
	demote := search(t, st, SearchParams{Query: q})
	exclude := search(t, st, SearchParams{Query: q, Superseded: "exclude"})
	if ids := resultIDs(demote); !slices.Equal(ids[:2], []string{"new", "old"}) || len(ids) != 4 {
		t.Fatalf("setup: demote order = %v", ids)
	}
	if want := append([]string{"new"}, resultIDs(demote)[2:]...); !slices.Equal(resultIDs(exclude), want) {
		t.Fatalf("exclude = %v, want %v", resultIDs(exclude), want)
	}
	budget := exclude.EstimatedTokens
	if got := search(t, st, SearchParams{Query: q, MaxTokens: budget}); slices.Equal(resultIDs(got), resultIDs(demote)) || got.Results[1].ID != "old" {
		t.Fatalf("setup: demote at %d tokens = %v", budget, resultIDs(got))
	}
	sameResponse(t, "exclude at its own size", search(t, st, SearchParams{Query: q, Superseded: "exclude", MaxTokens: budget}), exclude)
	if got := search(t, st, SearchParams{Query: q, Superseded: "exclude", Limit: 2}); got.Count != 1 {
		t.Fatalf("limit 2 returned %v, want the replacement alone", resultIDs(got))
	}
}

func TestExcludeInvariantsAcrossLimitsAndBudgets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seed    func(*testing.T, *Store)
		queries []string
	}{
		{"pottery", seedPotteryWithOthers, []string{"where does the pottery class meet", "pottery class wednesdays", "why did the pottery class move"}},
		{"chain", seedGymChain, []string{"how much does the gym membership cost", "gym membership cost in february 2026"}},
		{"long chain", seedLongChain, []string{"how much does the gym membership cost", "gym front desk forms"}},
		{"change back", seedChangeBack, []string{"what is the pool limit", "pool limit 30"}},
		{"trip", func(t *testing.T, st *Store) { seedTrip(t, st, "") }, []string{"bus at eight", "when does the bus leave at eight", "when is lunch at noon", "coat"}},
		{"ledger", seedLedger, []string{"ledger port", "ledger owner", "who is the ledger port owner"}},
		{"superseded middle", seedSupersededMiddle, []string{"crates on the relay shelf", "relay limit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTest(t, nil)
			tc.seed(t, st)
			for _, q := range tc.queries {
				for _, limit := range []int{1, 2, 5} {
					full := search(t, st, SearchParams{Query: q, Limit: limit, Superseded: "exclude"})
					demote := search(t, st, SearchParams{Query: q, Limit: limit})
					allowed := leftOut(full)
					if !slices.ContainsFunc(demote.Results, func(r SearchResult) bool { return r.Superseded }) {
						want := demote
						want.Results = nil
						for _, r := range demote.Results {
							if _, gone := allowed[r.ID]; !gone {
								want.Results = append(want.Results, r)
							}
						}
						got := full
						got.Results = slices.Clone(full.Results)
						for i := range got.Results {
							got.Results[i].Replaces = nil
						}
						want.Count, want.EstimatedTokens = got.Count, got.EstimatedTokens
						sameResponse(t, fmt.Sprintf("%q limit %d", q, limit), got, want)
					}
					for budget := 0; budget <= 320; budget += 20 {
						at := fmt.Sprintf("%q limit %d budget %d", q, limit, budget)
						res := search(t, st, SearchParams{Query: q, Limit: limit, MaxTokens: budget, Superseded: "exclude"})
						ids, left := resultIDs(res), leftOut(res)
						named := 0
						for _, r := range res.Results {
							named += len(r.Replaces)
							if len(r.Replaces) > 0 && r.Outdated != "" {
								t.Errorf("%s: %s is marked and carries replaces", at, r.ID)
							}
						}
						if named != len(left) {
							t.Errorf("%s: a left-out result is named twice", at)
						}
						for id := range left {
							if slices.Contains(ids, id) {
								t.Errorf("%s: %s is both returned and left out", at, id)
							}
							if _, ok := allowed[id]; !ok {
								t.Errorf("%s: the budget left out %s", at, id)
							}
							r := result(t, demote, id)
							var by []string
							for _, c := range r.StaleClaims {
								by = append(by, c.SupersededBy)
							}
							for _, s := range r.OutdatedStatements {
								by = append(by, s.ReplacedBy)
							}
							for _, b := range by {
								if _, gone := left[b]; !gone && !slices.Contains(ids, b) {
									t.Errorf("%s: %s is left out, but %s is neither returned nor left out", at, id, b)
								}
							}
						}
					}
				}
			}
		})
	}
}

func TestLeftOutStatementsOrderCapAndSkipping(t *testing.T) {
	quote := func(by, text string) OutdatedStatement { return OutdatedStatement{ReplacedBy: by, Text: text} }
	claim := func(by, slot, value string) StaleClaim { return StaleClaim{SupersededBy: by, Slot: slot, Value: value} }
	for _, tc := range []struct {
		name   string
		quotes []OutdatedStatement
		claims []StaleClaim
		want   []string
	}{
		{"this result's quotes and claims come first",
			[]OutdatedStatement{quote("x", "tea at four"), quote("b", "bus at eight")},
			[]StaleClaim{claim("x", "tea.room", "attic"), claim("b", "bus.stop", "quay")},
			[]string{"bus at eight", "bus.stop = quay", "tea at four"}},
		{"other claims come last", nil,
			[]StaleClaim{claim("x", "tea.room", "attic"), claim("b", "bus.stop", "quay")},
			[]string{"bus.stop = quay", "tea.room = attic"}},
		{"a claim inside a listed quote is skipped",
			[]OutdatedStatement{quote("b", "the port is 9100")}, []StaleClaim{claim("b", "ledger.port", "9100"), claim("x", "relay.port", "9100")},
			[]string{"the port is 9100"}},
		{"only whole words count",
			[]OutdatedStatement{quote("b", "the van holds 1,500 kilos")}, []StaleClaim{claim("b", "van.seats", "1"), claim("b", "van.load", "500")},
			[]string{"the van holds 1,500 kilos", "van.seats = 1", "van.load = 500"}},
		{"a quote listed after a claim does not hide it",
			[]OutdatedStatement{quote("x", "the port is 9100")}, []StaleClaim{claim("b", "ledger.port", "9100")},
			[]string{"ledger.port = 9100", "the port is 9100"}},
		{"long statements are cut", nil, []StaleClaim{claim("b", strings.Repeat("é", 250), "1")}, []string{strings.Repeat("é", 200)}},
	} {
		if got := leftOutStatements("b", tc.quotes, tc.claims); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExcludeWritesOnlyAccessOfReturnedResults(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	id := link(t, st, potteryLink()).Link.ID
	state := func() string {
		var out string
		if err := st.DB().QueryRow(`SELECT (SELECT group_concat(id || content || updated_at || COALESCE(superseded_by, '') || COALESCE(adjudicated_at, '')) FROM memories) ||
			(SELECT group_concat(id || state || reason || decided_at) FROM statement_links) || (SELECT COUNT(*) FROM memory_revisions)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out + dumpDerived(t, st.DB())
	}
	before := state()
	params := SearchParams{Query: "where does the pottery class meet", Superseded: "exclude", Limit: 10}
	res, err := st.Search(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, res, "new")
	if after := state(); after != before {
		t.Fatalf("a search changed stored state\nbefore %s\nafter  %s", before, after)
	}
	for id, want := range map[string]int{"old": 0, "new": 1} {
		if n := count(t, st, "SELECT COUNT(*) FROM access_log WHERE memory_id = ? AND action = 'search'", id); n != want {
			t.Errorf("%s has %d logged searches, want %d", id, n, want)
		}
		if n := count(t, st, "SELECT access_count FROM memories WHERE id = ?", id); n != want {
			t.Errorf("%s has access_count %d, want %d", id, n, want)
		}
	}
	if err := st.RejectStatementLink(context.Background(), id, "test"); err != nil {
		t.Fatal(err)
	}
	params.NoTrack = true
	restored := search(t, st, params)
	if old := result(t, restored, "old"); old.Outdated != "" || len(leftOut(restored)) != 0 {
		t.Fatalf("after the link is rejected: %+v", restored.Results)
	}
}

func TestLinkIntoAMemoryReplacedInFullLeavesTheOlderNoteUnmarked(t *testing.T) {
	st := openTest(t, nil)
	seedSupersededMiddle(t, st)
	res := search(t, st, SearchParams{Query: "crates on the relay shelf", Superseded: "exclude"})
	first := result(t, res, "first")
	if first.Outdated != "" || len(first.OutdatedStatements) != 1 || first.OutdatedStatements[0].ReplacedBy != "middle" {
		t.Fatalf("first = %+v", first)
	}
	if slices.Contains(resultIDs(res), "middle") || len(leftOut(res)) != 0 {
		t.Fatalf("results %v, left out %v", resultIDs(res), leftOut(res))
	}
}
