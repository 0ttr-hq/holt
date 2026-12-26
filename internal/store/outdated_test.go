package store

import (
	"slices"
	"strings"
	"testing"
)

func TestBudgetNeverKeepsAMarkWithoutItsReplacement(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "top", OccurredAt: day("2026-01-01"),
		Content: "Where does the pottery class meet? The pottery class meet schedule question pottery class meet where."})
	put(t, st, UpsertInput{ID: "old", Title: "Pottery", OccurredAt: day("2026-01-10"), Content: "Pottery class meets in the annex."})
	put(t, st, UpsertInput{ID: "new", Title: "Pottery room", OccurredAt: day("2026-02-10"),
		Content: "The pottery class now meets in the main hall. " + strings.Repeat("Notes about kilns, glazes, and clay bodies. ", 40)})
	link(t, st, potteryLink())
	for _, budget := range []int{0, 40, 60, 80, 120} {
		res := search(t, st, SearchParams{Query: "where does the pottery class meet", MaxTokens: budget})
		ids := resultIDs(res)
		if budget == 0 && result(t, res, "old").ReplacedBy != "new" {
			t.Fatalf("setup: old is not marked without a budget: %+v", result(t, res, "old"))
		}
		for _, r := range res.Results {
			if r.ReplacedBy != "" && !slices.Contains(ids, r.ReplacedBy) {
				t.Errorf("budget %d: %s is marked %q, replaced by %s, which is not among %v", budget, r.ID, r.Outdated, r.ReplacedBy, ids)
			}
		}
	}
}

func TestBudgetSpendsTheOutdatedResultsRankOnItsReplacement(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Title: "When deploys happen", OccurredAt: day("2026-01-10"), Content: "Deploys happen on Tuesdays after the standup."})
	put(t, st, UpsertInput{ID: "other", Title: "Dashboards", OccurredAt: day("2025-11-20"), Content: "When deploys happen, check the dashboards and the error budget first."})
	put(t, st, UpsertInput{ID: "new", Title: "Release day", OccurredAt: day("2026-02-10"), Content: "Deploys now happen on Thursdays. " +
		"The team also renamed the release channel, moved the changelog to the wiki, and set up a new on-call rota for the quarter."})
	q := "when do deploys happen"
	if ids := resultIDs(search(t, st, SearchParams{Query: q})); !slices.Equal(ids, []string{"old", "other", "new"}) {
		t.Fatalf("setup: order without links = %v", ids)
	}
	link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: "Deploys happen on Tuesdays", LaterQuote: "Deploys now happen on Thursdays"})
	if ids := resultIDs(search(t, st, SearchParams{Query: q})); !slices.Equal(ids, []string{"new", "old", "other"}) {
		t.Errorf("order = %v, want the replacement in the outdated result's place", ids)
	}
	for _, budget := range []int{5, 20, 40} {
		res := search(t, st, SearchParams{Query: q, MaxTokens: budget})
		if ids := resultIDs(res); ids[0] != "new" {
			t.Errorf("budget %d: results %v, want the replacement first", budget, ids)
		}
	}
}

func TestDateCorrectionStopsALinkThatNoLongerPointsForward(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	link(t, st, potteryLink())
	put(t, st, UpsertInput{ID: "new", Title: "Pottery room", OccurredAt: day("2025-06-01"),
		Content: "The pottery class now meets in the main hall."})
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != "" || r.ReplacedBy != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("old is still marked by a note now dated before it: %+v", r)
	}
	if out := link(t, st, LinkInput{EarlierID: "new", LaterID: "old",
		EarlierQuote: "pottery class now meets in the main hall", LaterQuote: "Pottery class meets in the annex"}); out.Link.State != LinkActive {
		t.Fatalf("reverse link = %+v", out)
	}
	res = search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if result(t, res, "old").Outdated != "" || result(t, res, "new").ReplacedBy != "old" {
		t.Fatalf("after the reverse link: old %+v new %+v", result(t, res, "old"), result(t, res, "new"))
	}
}

func TestChainOfLinksPullsInTheCurrentNote(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Title: "Gym", OccurredAt: day("2026-01-10"), Content: "Gym membership costs 30 a month."})
	put(t, st, UpsertInput{ID: "b", Title: "Gym", OccurredAt: day("2026-02-10"), Content: "Gym membership now costs 35 a month."})
	put(t, st, UpsertInput{ID: "c", Title: "Gym", OccurredAt: day("2026-03-10"), Content: "Gym membership went up again, to 40 a month."})
	link(t, st, LinkInput{EarlierID: "a", LaterID: "b", EarlierQuote: "Gym membership costs 30 a month", LaterQuote: "Gym membership now costs 35 a month"})
	link(t, st, LinkInput{EarlierID: "b", LaterID: "c", EarlierQuote: "Gym membership now costs 35 a month", LaterQuote: "Gym membership went up again, to 40 a month"})
	res := search(t, st, SearchParams{Query: "how much does the gym membership cost 30", Limit: 1})
	ids := resultIDs(res)
	if !slices.Contains(ids, "c") || ids[0] != "c" {
		t.Fatalf("results %v, want the current note c first", ids)
	}
	for _, id := range []string{"a", "b"} {
		if r := result(t, res, id); r.Outdated == "" || r.ReplacedBy != "c" {
			t.Errorf("%s = outdated %q replaced by %q, want replaced by c", id, r.Outdated, r.ReplacedBy)
		}
	}
}

func TestSubjectWordsOfAReplacedStatementLeaveOtherQuestionsAlone(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "n1", Title: "Standup", OccurredAt: day("2026-01-05"), Content: "The team standup is at 9:30 in room B. Alice runs it."})
	put(t, st, UpsertInput{ID: "n2", Title: "Standup change", OccurredAt: day("2026-03-05"), Content: "The team standup is now at 10:00."})
	link(t, st, LinkInput{EarlierID: "n1", LaterID: "n2", EarlierQuote: "The team standup is at 9:30", LaterQuote: "The team standup is now at 10:00"})
	for _, tc := range []struct{ query, want string }{
		{"Who leads the standup?", ""},
		{"Where is the team standup held?", ""},
		{"When is the team standup?", OutdatedForQuestion},
		{"is the standup at 9:30", OutdatedForQuestion},
	} {
		if got := result(t, search(t, st, SearchParams{Query: tc.query}), "n1").Outdated; got != tc.want {
			t.Errorf("%q: n1 outdated = %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestNameAfterAColonCountsAsAPerson(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "t1", Title: "Release sync", OccurredAt: day("2026-01-05"), Content: "Release sync: Tuesdays with Omar. Release sync owner: Dana."})
	put(t, st, UpsertInput{ID: "t2", Title: "Release sync day", OccurredAt: day("2026-03-05"), Content: "Release sync: Thursdays with Omar."})
	link(t, st, LinkInput{EarlierID: "t1", LaterID: "t2", EarlierQuote: "Release sync: Tuesdays with Omar", LaterQuote: "Release sync: Thursdays with Omar"})
	res := search(t, st, SearchParams{Query: "Who handles release sync?"})
	if r := result(t, res, "t1"); r.Outdated != "" {
		t.Fatalf("the note naming the current owner is marked %q for a who question", r.Outdated)
	}
	if got := result(t, search(t, st, SearchParams{Query: "When is release sync?"}), "t1").Outdated; got != OutdatedForQuestion {
		t.Fatalf("when question: t1 outdated = %q, want question", got)
	}
}
