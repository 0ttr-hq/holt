package distill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/store"
)

func compareLLM(reply string, calls *int) stubLLM {
	return stubLLM{fn: func(_ context.Context, sys, user string) (string, error) {
		if sys != adjudicatePrompt {
			return "{}", nil
		}
		*calls++
		return reply, nil
	}}
}

func seedPottery(t *testing.T, st *store.Store) {
	t.Helper()
	put(t, st, "old", "Pottery class meets in the annex on Wednesdays. Bring your own apron.", "2026-01-10")
	put(t, st, "new", "The pottery class now meets in the main hall.", "2026-02-10")
}

func judgment(earlier, later, earlierQuote, laterQuote string, sure bool) string {
	return fmt.Sprintf("{\"earlier_id\": %q, \"later_id\": %q, \"earlier_quote\": %q, \"later_quote\": %q, \"sure\": %t}",
		earlier, later, earlierQuote, laterQuote, sure)
}

func outcomes(sum Summary) []string {
	var out []string
	for _, l := range sum.Links {
		out = append(out, strings.TrimSpace(l.Outcome+" "+l.Reason))
	}
	return out
}

func outdated(t *testing.T, st *store.Store, query, id string) store.SearchResult {
	t.Helper()
	res := searchStatus(t, st, query)
	for _, r := range res.Results {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("%s missing from results for %q", id, query)
	return store.SearchResult{}
}

func TestComparisonStoresOnlyJudgmentsTheNotesBearOut(t *testing.T) {
	st := openStore(t)
	seedPottery(t, st)
	put(t, st, "apron", "Aprons for the pottery class hang by the annex door.", "2026-03-01")
	var calls int
	reply := "{\"judgments\": [" + strings.Join([]string{
		judgment("old", "new", "Pottery class meets in the annex", "pottery class now meets in the main hall", true),
		judgment("old", "new", "class is held in the annex", "pottery class now meets in the main hall", true),
		judgment("old", "apron", "Bring your own apron", "Aprons for the pottery class hang by the annex door", false),
		judgment("new", "old", "pottery class now meets in the main hall", "Bring your own apron", true),
		judgment("old", "ghost", "Bring your own apron", "no such note", true),
	}, ",") + "]}"
	sum := runDistill(t, st, compareLLM(reply, &calls), DefaultConfig())

	want := []string{"active", "rejected " + store.LinkRejectNoQuote, "unsure", "rejected " + store.LinkRejectDirection, "rejected " + LinkUnknownPair}
	if got := outcomes(sum); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("outcomes = %q, want %q", got, want)
	}
	if calls != 1 || sum.AdjudicateCalls != 1 || sum.AdjudicateScanned != 3 || sum.AdjudicateChars < len(adjudicatePrompt) {
		t.Fatalf("calls %d, summary %d calls %d notes %d chars", calls, sum.AdjudicateCalls, sum.AdjudicateScanned, sum.AdjudicateChars)
	}
	if r := outdated(t, st, "where does the pottery class meet", "old"); r.Outdated != store.OutdatedForQuestion || r.ReplacedBy != "new" || r.Superseded {
		t.Fatalf("old = %+v, want outdated for the question and not superseded", r)
	}
	if r := outdated(t, st, "should I bring an apron to pottery class", "old"); r.Outdated != "" {
		t.Fatalf("an unsure judgment marked the memory %q", r.Outdated)
	}

	for range 3 {
		again := runDistill(t, st, compareLLM(reply, &calls), DefaultConfig())
		if len(again.Pruned) != 0 || again.AdjudicateCalls != 0 {
			t.Fatalf("later run pruned %v with %d comparison calls", again.Pruned, again.AdjudicateCalls)
		}
	}
	if calls != 1 {
		t.Fatalf("%d comparison calls for notes that did not change", calls)
	}
	for _, id := range []string{"old", "new", "apron"} {
		if !live(t, st, id) {
			t.Fatalf("%s was archived on a model's comparison", id)
		}
	}
}

func TestComparisonOfSameDayNotesIsAConflict(t *testing.T) {
	st := openStore(t)
	put(t, st, "a", "Choir rehearsal starts at seven. Sheet music is in the green folder.", "2026-04-02")
	put(t, st, "b", "Choir rehearsal starts at half past six.", "2026-04-02")
	var calls int
	for _, pair := range [][2]string{{"a", "b"}, {"b", "a"}} {
		quotes := map[string]string{"a": "Choir rehearsal starts at seven", "b": "Choir rehearsal starts at half past six"}
		reply := "{\"judgments\": [" + judgment(pair[0], pair[1], quotes[pair[0]], quotes[pair[1]], true) + "]}"
		if _, err := st.DB().Exec("UPDATE memories SET adjudicated_at = NULL"); err != nil {
			t.Fatal(err)
		}
		sum := runDistill(t, st, compareLLM(reply, &calls), DefaultConfig())
		if got := outcomes(sum); len(got) != 1 || got[0] != "conflict "+store.LinkReasonSameDay {
			t.Fatalf("%v: outcomes = %q", pair, got)
		}
		res := searchStatus(t, st, "when does choir rehearsal start")
		if res.Status != "conflict" {
			t.Fatalf("%v: status = %q, want conflict", pair, res.Status)
		}
		for _, r := range res.Results {
			if r.Outdated != "" || r.Superseded {
				t.Fatalf("%v: %s marked outdated on a same-day pair", pair, r.ID)
			}
		}
	}
}

func TestComparisonIsBoundedPerRun(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	for _, scope := range []string{"club", "home", "work"} {
		for _, n := range []struct{ id, text, day string }{
			{"old", "Pottery class meets in the annex on Wednesdays.", "2026-01-10"},
			{"new", "The pottery class now meets in the main hall.", "2026-02-10"},
		} {
			if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{ID: scope + "-" + n.id, Bucket: "team", Scope: scope,
				Title: "Pottery", Content: n.text, OccurredAt: &n.day}); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(t, st, "lone", "The boiler was serviced in spring.", "2026-01-05")

	var calls int
	cfg := DefaultConfig()
	cfg.MaxAdjudicatePerRun = 2
	sum := runDistill(t, st, compareLLM("{\"judgments\": []}", &calls), cfg)
	if calls != 2 || sum.AdjudicateCalls != 2 {
		t.Fatalf("first run made %d calls (summary %d), want the cap of 2", calls, sum.AdjudicateCalls)
	}
	sum = runDistill(t, st, compareLLM("{\"judgments\": []}", &calls), cfg)
	if calls != 3 || sum.AdjudicateCalls != 1 {
		t.Fatalf("second run made %d calls in total (summary %d), want the one scope left over", calls, sum.AdjudicateCalls)
	}
	sum = runDistill(t, st, compareLLM("{\"judgments\": []}", &calls), cfg)
	if calls != 3 || sum.AdjudicateScanned != 0 {
		t.Fatalf("third run compared %d notes with %d calls in total", sum.AdjudicateScanned, calls)
	}

	cfg.MaxAdjudicatePerRun = -1
	put(t, st, "late", "Pottery class is cancelled this Wednesday only.", "2026-03-01")
	if sum = runDistill(t, st, compareLLM("{\"judgments\": []}", &calls), cfg); calls != 3 || sum.AdjudicateCalls != 0 {
		t.Fatalf("a negative cap still made calls: %d", calls)
	}
}

func TestNoteWithNothingRelatedCostsNoCall(t *testing.T) {
	st := openStore(t)
	put(t, st, "boiler", "The boiler was serviced in spring.", "2026-01-05")
	put(t, st, "bins", "Bins go out on Tuesday night.", "2026-01-06")
	var calls int
	sum := runDistill(t, st, compareLLM("{\"judgments\": []}", &calls), DefaultConfig())
	if calls != 0 || sum.AdjudicateScanned != 2 {
		t.Fatalf("%d calls, %d notes compared; want 0 and 2", calls, sum.AdjudicateScanned)
	}
}

func TestFailedOrDryComparisonLeavesNotesQueued(t *testing.T) {
	pending := func(t *testing.T, st *store.Store) int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow("SELECT COUNT(*) FROM memories WHERE adjudicated_at IS NULL").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	links := func(t *testing.T, st *store.Store) int {
		t.Helper()
		var n int
		if err := st.DB().QueryRow("SELECT COUNT(*) FROM statement_links").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	good := "{\"judgments\": [" + judgment("old", "new", "Pottery class meets in the annex", "pottery class now meets in the main hall", true) + "]}"

	t.Run("LLM error", func(t *testing.T) {
		st := openStore(t)
		seedPottery(t, st)
		failing := stubLLM{fn: func(_ context.Context, sys, _ string) (string, error) {
			if sys == adjudicatePrompt {
				return "", errors.New("model unavailable")
			}
			return "{}", nil
		}}
		sum := runDistill(t, st, failing, DefaultConfig())
		if pending(t, st) == 0 || links(t, st) != 0 || len(sum.Warnings) == 0 {
			t.Fatalf("pending %d links %d warnings %v", pending(t, st), links(t, st), sum.Warnings)
		}
		var calls int
		if got := outcomes(runDistill(t, st, compareLLM(good, &calls), DefaultConfig())); len(got) != 1 || got[0] != "active" {
			t.Fatalf("the pair was not asked again after the failure: %q", got)
		}
	})
	t.Run("reply that is not the expected JSON", func(t *testing.T) {
		st := openStore(t)
		seedPottery(t, st)
		var calls int
		sum := runDistill(t, st, compareLLM("{\"verdict\": \"all outdated\"}", &calls), DefaultConfig())
		if pending(t, st) == 0 || links(t, st) != 0 || len(sum.Warnings) == 0 {
			t.Fatalf("pending %d links %d warnings %v", pending(t, st), links(t, st), sum.Warnings)
		}
		if got := outcomes(runDistill(t, st, compareLLM(good, &calls), DefaultConfig())); len(got) != 1 || got[0] != "active" {
			t.Fatalf("the pair was not asked again after the bad reply: %q", got)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		st := openStore(t)
		seedPottery(t, st)
		var calls int
		cfg := DefaultConfig()
		cfg.DryRun = true
		sum := runDistill(t, st, compareLLM(good, &calls), cfg)
		if got := outcomes(sum); len(got) != 1 || got[0] != "active" {
			t.Fatalf("dry run outcomes = %q", got)
		}
		if pending(t, st) != 2 || links(t, st) != 0 {
			t.Fatalf("dry run wrote: pending %d links %d", pending(t, st), links(t, st))
		}
	})
	t.Run("enrich only", func(t *testing.T) {
		st := openStore(t)
		seedPottery(t, st)
		var calls int
		cfg := DefaultConfig()
		cfg.EnrichOnly = true
		runDistill(t, st, compareLLM(good, &calls), cfg)
		if calls != 0 || links(t, st) != 0 {
			t.Fatalf("enrich-only made %d comparison calls and %d links", calls, links(t, st))
		}
	})
}

func TestComparisonPromptCarriesOnlyTheGroupedNotes(t *testing.T) {
	st := openStore(t)
	seedPottery(t, st)
	put(t, st, "boiler", "The boiler was serviced in spring.", "2026-01-05")
	var seen string
	llm := stubLLM{fn: func(_ context.Context, sys, user string) (string, error) {
		if sys == adjudicatePrompt {
			seen += user
		}
		return "{\"judgments\": []}", nil
	}}
	runDistill(t, st, llm, DefaultConfig())
	if !strings.Contains(seen, "main hall") || !strings.Contains(seen, "2026-02-10") || strings.Contains(seen, "boiler") {
		t.Fatalf("prompt = %s", seen)
	}
	if n := strings.Count(seen, "\"focus\""); n != 1 {
		t.Fatalf("%d groups sent for one pair; a pair must be asked once", n)
	}
}

func TestComparisonPromptClipsLongTitles(t *testing.T) {
	st := openStore(t)
	title := strings.Repeat("pottery annex kiln ", 2000)
	for _, n := range [][2]string{{"a", "2026-01-01"}, {"b", "2026-01-02"}} {
		if _, _, err := st.UpsertMemory(context.Background(), store.UpsertInput{ID: n[0], Bucket: "team", Scope: "ops",
			Title: title, Content: "Pottery class meets in the annex " + n[0], OccurredAt: &n[1]}); err != nil {
			t.Fatal(err)
		}
	}
	var longest int
	llm := stubLLM{fn: func(_ context.Context, sys, user string) (string, error) {
		if sys == adjudicatePrompt {
			longest = max(longest, utf8.RuneCountInString(user))
		}
		return "{\"judgments\": []}", nil
	}}
	runDistill(t, st, llm, DefaultConfig())
	if longest == 0 || longest > 2*(maxAdjudicateNoteRunes+500) {
		t.Fatalf("comparison prompt for two notes is %d runes", longest)
	}
}

func TestSummaryOffersUndoOnlyForStoredLinks(t *testing.T) {
	links := []LinkAction{
		{EarlierID: "old", LaterID: "new", EarlierQuote: "class meets in the annex", LaterQuote: "class meets in the hall", Outcome: store.LinkActive},
		{EarlierID: "old", LaterID: "new", EarlierQuote: "Bring your own apron", LaterQuote: "aprons provided", Outcome: LinkUnsure},
		{EarlierID: "old", LaterID: "ghost", EarlierQuote: "x y", LaterQuote: "z w", Outcome: LinkNotStored, Reason: LinkUnknownPair},
	}
	var b strings.Builder
	(&Summary{Links: links}).FormatText(&b)
	out := b.String()
	head, rest, ok := strings.Cut(out, "DELETE")
	if !ok || !strings.Contains(rest, "class meets in the annex") {
		t.Fatalf("stored link is not offered for undo:\n%s", out)
	}
	if undo, _, _ := strings.Cut(rest, "\n\n"); strings.Contains(undo, "apron") || strings.Contains(undo, "ghost") {
		t.Fatalf("judgments that stored nothing are listed for undo:\n%s", out)
	}
	if !strings.Contains(head+rest, "ghost") || !strings.Contains(head+rest, "apron") {
		t.Fatalf("judgments that stored nothing are missing:\n%s", out)
	}
	b.Reset()
	(&Summary{DryRun: true, Links: links[:1]}).FormatText(&b)
	if strings.Contains(b.String(), "DELETE") {
		t.Fatalf("a dry run offers to undo a link it never stored:\n%s", b.String())
	}
}
