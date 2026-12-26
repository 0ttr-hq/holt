package store

import (
	"database/sql"
	"strings"
	"testing"
)

func TestQuoteCannotEndInsideANumberOrName(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "Wren said the van holds 1,500 kilos of cargo. It parks on db-01.example.internal."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Wren says the van holds 1,800 kilos of cargo after the refit."})
	for _, quote := range []string{"van holds 1", "500 kilos of cargo", "parks on db", "parks on db-01.example"} {
		out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: quote, LaterQuote: "van holds 1,800 kilos of cargo", DryRun: true})
		if out.Reject != LinkRejectNoQuote {
			t.Errorf("quote %q: outcome = %+v, want reject %q", quote, out, LinkRejectNoQuote)
		}
	}
	for _, quote := range []string{"van holds 1,500 kilos", "the van holds 1,500 kilos of cargo."} {
		out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: quote, LaterQuote: "van holds 1,800 kilos of cargo", DryRun: true})
		if out.Reject != "" || out.Link.State != LinkActive {
			t.Errorf("quote %q: outcome = %+v, want active", quote, out)
		}
	}
}

func TestStaleValueFollowedByAPortStillMarksTheQuestion(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "kiln.controller = 10.0.4.7:8080\nThe kiln manual is on the shelf."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "kiln.controller = 10.0.4.9"})
	old := result(t, search(t, st, SearchParams{Query: "kiln controller address"}), "old")
	if len(old.StaleClaims) != 1 || old.Outdated != OutdatedForQuestion {
		t.Fatalf("old = %+v, want a stale claim and a question mark", old)
	}
}

func TestSubjectOnlyQuestionIsSettledByWhatItAsksFor(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "yoga.fee = 12\nyoga.teacher = Petra"})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "yoga.fee = 15"})
	put(t, st, UpsertInput{ID: "mats", OccurredAt: day("2026-01-10"), Content: "pilates.fee = 9\npilates.mat_rental = 2"})
	put(t, st, UpsertInput{ID: "mats2", OccurredAt: day("2026-02-10"), Content: "pilates.fee = 11"})
	for _, tc := range []struct{ query, id, want string }{
		{"How much is yoga?", "old", OutdatedForQuestion},
		{"Who teaches yoga?", "old", ""},
		{"yoga", "old", ""},
		{"How much is pilates?", "mats", ""},
	} {
		r := result(t, search(t, st, SearchParams{Query: tc.query}), tc.id)
		if len(r.StaleClaims) != 1 {
			t.Fatalf("%q: setup, %s has stale claims %+v", tc.query, tc.id, r.StaleClaims)
		}
		if r.Outdated != tc.want {
			t.Errorf("%q: %s outdated = %q, want %q", tc.query, tc.id, r.Outdated, tc.want)
		}
	}
}

func TestRaisingTheEarlierNotesAuthorityStopsItsLinks(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	if out := link(t, st, potteryLink()); out.Link.State != LinkActive {
		t.Fatalf("link = %+v", out)
	}
	put(t, st, UpsertInput{ID: "old", Title: "Pottery", OccurredAt: day("2026-01-10"), Authority: "system",
		Content: "Pottery class meets in the annex on Wednesdays. Bring your own apron."})
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != "" || r.ReplacedBy != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("a lower-authority note still marks the system note: %+v", r)
	}
}

func TestChainedReplacementPointsAtTheCurrentNote(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", OccurredAt: day("2026-01-10"), Content: "The gym fee is 30 dollars a month."})
	put(t, st, UpsertInput{ID: "b", OccurredAt: day("2026-02-10"), Content: "The gym fee is now 40 dollars a month."})
	put(t, st, UpsertInput{ID: "c", OccurredAt: day("2026-03-10"), Content: "The gym fee went back to 30 dollars a month."})
	for _, in := range []LinkInput{
		{EarlierID: "a", LaterID: "b", EarlierQuote: "gym fee is 30 dollars a month", LaterQuote: "gym fee is now 40 dollars a month"},
		{EarlierID: "b", LaterID: "c", EarlierQuote: "gym fee is now 40 dollars a month", LaterQuote: "gym fee went back to 30 dollars a month"},
	} {
		if out := link(t, st, in); out.Link.State != LinkActive {
			t.Fatalf("link %s -> %s = %+v", in.EarlierID, in.LaterID, out)
		}
	}
	res := search(t, st, SearchParams{Query: "how much is the gym fee"})
	if b := result(t, res, "b"); b.Outdated == "" || b.ReplacedBy != "c" {
		t.Fatalf("b = outdated %q replaced by %q, want replaced by c", b.Outdated, b.ReplacedBy)
	}
	if a := result(t, res, "a"); a.ReplacedBy == "b" {
		t.Fatalf("a is said to be replaced by b, which is itself outdated: %+v", a)
	}
	if ids := resultIDs(res); ids[0] != "c" {
		t.Fatalf("order = %v, want the current note first", ids)
	}
}

func TestSearchWithoutLinksRunsNoLinkJoin(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	rec := recordingDB{st.DB(), make(map[string][]any)}
	searchQueries = func(*sql.DB) searchDB { return rec }
	t.Cleanup(func() { searchQueries = func(db *sql.DB) searchDB { return db } })
	joins := func() int {
		n := 0
		for q := range rec.queries {
			if strings.Contains(q, "FROM statement_links l") {
				n++
			}
		}
		return n
	}
	search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if n := joins(); n != 0 {
		t.Fatalf("search ran %d link joins with no links stored", n)
	}
	link(t, st, potteryLink())
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if joins() == 0 || result(t, res, "old").Outdated != OutdatedForQuestion {
		t.Fatal("search skipped stored links")
	}
}

func TestQuoteOfOnlyFillerWordsIsRefused(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Title: "Standup", OccurredAt: day("2026-01-10"), Content: "Standup is at 9am. It is in room 4."})
	put(t, st, UpsertInput{ID: "new", Title: "Note", OccurredAt: day("2026-02-10"), Content: "It was cancelled. Standup is at 10am."})
	for _, q := range [][2]string{{"It is", "It was"}, {"is at", "was cancelled"}, {"It is in room 4", "It was"}} {
		out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: q[0], LaterQuote: q[1], DryRun: true})
		if out.Reject != LinkRejectShortQuote {
			t.Errorf("%q -> %q: outcome = %+v, want reject %q", q[0], q[1], out, LinkRejectShortQuote)
		}
	}
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: "It is in room 4", LaterQuote: "It was cancelled", DryRun: true}); out.Link.State != LinkActive {
		t.Errorf("a quote with one content word = %+v, want active", out)
	}
}

func TestPairLimitCountsOnlyLinksStillInEffect(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"),
		Content: "Bus leaves at eight. Lunch is at noon. Tickets cost four pounds. Return is at five."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"),
		Content: "Bus leaves at nine. Lunch is at one. Tickets cost six pounds."})
	for _, p := range [][2]string{{"Bus leaves at eight", "Bus leaves at nine"}, {"Lunch is at noon", "Lunch is at one"},
		{"Tickets cost four pounds", "Tickets cost six pounds"}} {
		if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: p[0], LaterQuote: p[1]}); out.Link.State != LinkActive {
			t.Fatalf("setup link %q = %+v", p[0], out)
		}
	}
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"),
		Content: "Bus leaves at half past eight. Lunch is at one. Return is at six."})
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: "Return is at five", LaterQuote: "Return is at six"}); out.Link.State != LinkActive {
		t.Fatalf("a link after an edit made the earlier links inert = %+v, want active", out)
	}
}

func TestEarlierQuoteTheLaterNoteRepeatsIsRefused(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Title: "Flat", OccurredAt: day("2026-01-10"), Content: "Rent is 500 a month. Parking costs 50 a month."})
	put(t, st, UpsertInput{ID: "new", Title: "Flat update", OccurredAt: day("2026-02-10"), Content: "Rent is 500 a month. Parking costs 60 a month."})
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: "Rent is 500 a month", LaterQuote: "Parking costs 60 a month"}); out.Reject != LinkRejectStillStated {
		t.Fatalf("outcome = %+v, want reject %q", out, LinkRejectStillStated)
	}
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: "Parking costs 50 a month", LaterQuote: "Parking costs 60 a month"}); out.Link.State != LinkActive {
		t.Fatalf("the real change = %+v, want active", out)
	}
	if r := result(t, search(t, st, SearchParams{Query: "how much is the rent"}), "old"); r.Outdated != "" {
		t.Fatalf("old is marked %q for the rent, which the later note repeats", r.Outdated)
	}
}
