package store

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func day(s string) *string { return &s }

func seedPottery(t *testing.T, st *Store) {
	t.Helper()
	put(t, st, UpsertInput{ID: "old", Title: "Pottery", OccurredAt: day("2026-01-10"),
		Content: "Pottery class meets in the annex on Wednesdays. Bring your own apron."})
	put(t, st, UpsertInput{ID: "new", Title: "Pottery room", OccurredAt: day("2026-02-10"),
		Content: "The pottery class now meets in the main hall."})
}

func link(t *testing.T, st *Store, in LinkInput) LinkOutcome {
	t.Helper()
	out, err := st.AddStatementLink(context.Background(), in)
	if err != nil {
		t.Fatalf("AddStatementLink: %v", err)
	}
	return out
}

func potteryLink() LinkInput {
	return LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"}
}

func TestStatementLinkIsRefusedUnlessBothQuotesAreNoteText(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	put(t, st, UpsertInput{ID: "elsewhere", Scope: "other", OccurredAt: day("2026-03-01"),
		Content: "The pottery class now meets in the main hall."})
	put(t, st, UpsertInput{ID: "echo", OccurredAt: day("2026-03-02"),
		Content: "Reminder that pottery class meets in the annex on Wednesdays, and the kiln is booked."})
	for _, tc := range []struct {
		name string
		in   LinkInput
		want string
	}{
		{"earlier quote is not in the earlier note", LinkInput{EarlierID: "old", LaterID: "new",
			EarlierQuote: "pottery class meets in the cellar", LaterQuote: "pottery class now meets in the main hall"}, LinkRejectNoQuote},
		{"later quote is a paraphrase", LinkInput{EarlierID: "old", LaterID: "new",
			EarlierQuote: "pottery class meets in the annex", LaterQuote: "pottery moved to the main hall"}, LinkRejectNoQuote},
		{"quote joins separate passages", LinkInput{EarlierID: "old", LaterID: "new",
			EarlierQuote: "Pottery class meets Bring your own apron", LaterQuote: "pottery class now meets in the main hall"}, LinkRejectNoQuote},
		{"quote is a single word", LinkInput{EarlierID: "old", LaterID: "new",
			EarlierQuote: "annex", LaterQuote: "pottery class now meets in the main hall"}, LinkRejectShortQuote},
		{"later note only repeats the earlier one", LinkInput{EarlierID: "old", LaterID: "echo",
			EarlierQuote: "pottery class meets in the annex", LaterQuote: "pottery class meets in the annex on Wednesdays"}, LinkRejectRestated},
		{"dates say the pair is the other way round", LinkInput{EarlierID: "new", LaterID: "old",
			EarlierQuote: "pottery class now meets in the main hall", LaterQuote: "pottery class meets in the annex"}, LinkRejectDirection},
		{"notes are in different scopes", LinkInput{EarlierID: "old", LaterID: "elsewhere",
			EarlierQuote: "pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"}, LinkRejectUnknown},
		{"a note does not exist", LinkInput{EarlierID: "old", LaterID: "ghost",
			EarlierQuote: "pottery class meets in the annex", LaterQuote: "anything at all"}, LinkRejectUnknown},
		{"a note is compared with itself", LinkInput{EarlierID: "old", LaterID: "old",
			EarlierQuote: "pottery class meets in the annex", LaterQuote: "Bring your own apron"}, LinkRejectUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out := link(t, st, tc.in); out.Reject != tc.want {
				t.Fatalf("outcome = %+v, want reject %q", out, tc.want)
			}
		})
	}
	if n := count(t, st, "SELECT COUNT(*) FROM statement_links"); n != 0 {
		t.Fatalf("%d links stored from refused judgments", n)
	}
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("a refused judgment marked a result: %+v", r)
	}
}

func TestStatementLinkMarksOnlyTheQuestionItAnswersWrongly(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	out := link(t, st, potteryLink())
	if out.Link.State != LinkActive || out.Link.OldQuote != "Pottery class meets in the annex" {
		t.Fatalf("link = %+v", out)
	}

	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	old := result(t, res, "old")
	if old.Outdated != OutdatedForQuestion || old.ReplacedBy != "new" {
		t.Fatalf("old = outdated %q replaced by %q, want question/new", old.Outdated, old.ReplacedBy)
	}
	if old.Superseded || old.SupersededBy != "" {
		t.Fatalf("a statement link made the whole memory superseded: %+v", old)
	}
	if len(old.OutdatedStatements) != 1 || old.OutdatedStatements[0].Replacement != "pottery class now meets in the main hall" ||
		old.OutdatedStatements[0].ReplacedBy != "new" || !strings.HasPrefix(old.OutdatedStatements[0].Since, "2026-02-10") {
		t.Fatalf("outdated statements = %+v", old.OutdatedStatements)
	}
	if ids := resultIDs(res); slices.Index(ids, "new") > slices.Index(ids, "old") {
		t.Fatalf("the outdated memory ranks ahead of its replacement: %v", ids)
	}
	if r := result(t, res, "new"); r.Outdated != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("the replacement is marked: %+v", r)
	}

	res = search(t, st, SearchParams{Query: "should I bring an apron to pottery class"})
	old = result(t, res, "old")
	if old.Outdated != "" {
		t.Fatalf("a question about the part that still holds marked the memory %q", old.Outdated)
	}
	if len(old.OutdatedStatements) != 1 {
		t.Fatalf("the replaced statement is not listed: %+v", old.OutdatedStatements)
	}

	if by := supersededBy(t, st, "old"); by != "" {
		t.Fatalf("superseded_by = %q; a statement link must not set it", by)
	}
	gone, err := st.ListReplacedIDs(context.Background(), time.Now().AddDate(1, 0, 0))
	if err != nil || len(gone) != 0 {
		t.Fatalf("ListReplacedIDs = %v, %v; a linked memory must never be offered for pruning", gone, err)
	}
}

func TestIncludeModeKeepsRankOrderOfOutdatedMemories(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	plain := resultIDs(search(t, st, SearchParams{Query: "pottery class meets annex", Superseded: "include"}))
	link(t, st, potteryLink())
	res := search(t, st, SearchParams{Query: "pottery class meets annex", Superseded: "include"})
	if got := resultIDs(res); !slices.Equal(got, plain) || got[0] != "old" {
		t.Fatalf("include mode order = %v, want unchanged %v led by old", got, plain)
	}
	if result(t, res, "old").Outdated != OutdatedForQuestion {
		t.Fatal("include mode dropped the mark")
	}
	if got := resultIDs(search(t, st, SearchParams{Query: "pottery class meets annex"})); got[0] != "new" {
		t.Fatalf("default order = %v, want the replacement first", got)
	}
}

func TestWhollyReplacedMemoryIsMarkedForAnyQuestion(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "Kiln firing costs 12 per shelf."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "Kiln firing went up to 15 per shelf, glaze is extra."})
	link(t, st, LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Kiln firing costs 12 per shelf", LaterQuote: "Kiln firing went up to 15 per shelf"})
	res := search(t, st, SearchParams{Query: "is glaze extra for kiln firing"})
	if r := result(t, res, "old"); r.Outdated != OutdatedNote || r.ReplacedBy != "new" || r.Superseded {
		t.Fatalf("old = %+v, want outdated note replaced by new and not superseded", r)
	}
}

func TestQuestionAboutAPeriodOrACauseReadsThePast(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	link(t, st, potteryLink())
	for _, tc := range []struct{ query, want string }{
		{"what changed about the pottery class in February 2026", OutdatedForQuestion},
		{"where did the pottery class meet in January 2026", ""},
		{"why did the pottery class meet in the annex", ""},
	} {
		res := search(t, st, SearchParams{Query: tc.query, Now: fixedNow})
		if got := result(t, res, "old").Outdated; got != tc.want {
			t.Errorf("%q: outdated = %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestLinkBetweenNotesThatDatesCannotOrderIsAConflict(t *testing.T) {
	for _, tc := range []struct {
		name             string
		firstDay, second *string
		reason           string
	}{
		{"same day", day("2026-04-02"), day("2026-04-02"), LinkReasonSameDay},
		{"undated", nil, day("2026-04-09"), LinkReasonUndated},
	} {
		for _, swap := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				st := openTest(t, nil)
				put(t, st, UpsertInput{ID: "a", OccurredAt: tc.firstDay, Content: "Choir rehearsal starts at seven. Sheet music is in the green folder."})
				put(t, st, UpsertInput{ID: "b", OccurredAt: tc.second, Content: "Choir rehearsal starts at half past six."})
				in := LinkInput{EarlierID: "a", LaterID: "b",
					EarlierQuote: "Choir rehearsal starts at seven", LaterQuote: "Choir rehearsal starts at half past six"}
				if swap {
					in = LinkInput{EarlierID: "b", LaterID: "a", EarlierQuote: in.LaterQuote, LaterQuote: in.EarlierQuote}
				}
				out := link(t, st, in)
				if out.Link.State != LinkConflict || out.Link.Reason != tc.reason {
					t.Fatalf("link = %+v, want conflict %s", out, tc.reason)
				}
				res := search(t, st, SearchParams{Query: "when does choir rehearsal start"})
				for _, id := range []string{"a", "b"} {
					if r := result(t, res, id); r.Outdated != "" || r.Superseded || len(r.OutdatedStatements) != 0 {
						t.Fatalf("%s is marked outdated by a conflict link: %+v", id, r)
					}
				}
				if res.Status != "conflict" || len(res.Conflicts) != 1 || res.Conflicts[0].Slot != "" || len(res.Conflicts[0].Values) != 2 {
					t.Fatalf("status %q conflicts %+v, want one statement conflict", res.Status, res.Conflicts)
				}
				res = search(t, st, SearchParams{Query: "which folder has the choir sheet music"})
				if res.Status == "conflict" {
					t.Fatalf("a question about another part of the note reports a conflict: %+v", res.Conflicts)
				}
			})
		}
	}
}

func TestLaterNoteOfLowerAuthorityHoldsTheLink(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "Kiln firing costs 12 per shelf."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Authority: "inferred", Content: "Kiln firing seems to be 15 per shelf these days."})
	out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Kiln firing costs 12 per shelf", LaterQuote: "Kiln firing seems to be 15 per shelf"})
	if out.Link.State != LinkHeld || out.Link.Reason != LinkReasonAuthority {
		t.Fatalf("link = %+v, want held", out)
	}
	res := search(t, st, SearchParams{Query: "kiln firing cost per shelf"})
	if r := result(t, res, "old"); r.Outdated != "" || len(r.OutdatedStatements) != 0 || res.Status == "conflict" {
		t.Fatalf("a held link changed the result: %+v status %q", r, res.Status)
	}
}

func TestLinkStopsCountingWhenEitherNoteIsEdited(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	link(t, st, potteryLink())
	if _, err := st.MarkAdjudicated(context.Background(), "old", result(t, search(t, st, SearchParams{Query: "pottery"}), "old").UpdatedAt); err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "old", Title: "Pottery", OccurredAt: day("2026-01-10"),
		Content: "Pottery class meets in the annex on Wednesdays again. Bring your own apron."})
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("a link made about an earlier text still marks the edited memory: %+v", r)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'old' AND adjudicated_at IS NULL"); n != 1 {
		t.Fatal("an edited memory is not queued for comparison again")
	}
}

func TestRejectedLinkStaysRejected(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	seedPottery(t, st)
	out := link(t, st, potteryLink())
	if err := st.RejectStatementLink(ctx, out.Link.ID, "caller"); err != nil {
		t.Fatal(err)
	}
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != "" || len(r.OutdatedStatements) != 0 {
		t.Fatalf("a rejected link still marks: %+v", r)
	}
	again := potteryLink()
	again.EarlierQuote = "meets in the annex on Wednesdays"
	for _, in := range []LinkInput{potteryLink(), again} {
		if got := link(t, st, in); got.Reject != LinkRejectReverted {
			t.Fatalf("re-adding a rejected pair = %+v, want %s", got, LinkRejectReverted)
		}
	}
	links, err := st.ListStatementLinks(ctx, "old")
	if err != nil || len(links) != 1 || links[0].State != LinkRejected {
		t.Fatalf("links = %+v, %v", links, err)
	}
	if err := st.RejectStatementLink(ctx, 9999, "caller"); err != ErrNotFound {
		t.Fatalf("rejecting an unknown link: %v", err)
	}
}

func TestLinksPerPairAreCappedAndGoWithTheirMemory(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"),
		Content: "Bus leaves at eight. Lunch is at noon. Tickets cost four pounds. Return is at five. Bring boots."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"),
		Content: "Bus leaves at nine. Lunch is at one. Tickets cost six pounds. Return is at six."})
	pairs := [][2]string{{"Bus leaves at eight", "Bus leaves at nine"}, {"Lunch is at noon", "Lunch is at one"},
		{"Tickets cost four pounds", "Tickets cost six pounds"}, {"Return is at five", "Return is at six"}}
	for i, p := range pairs {
		out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: p[0], LaterQuote: p[1]})
		if want := i >= maxLinksPerPair; (out.Reject == LinkRejectTooMany) != want {
			t.Fatalf("link %d = %+v", i, out)
		}
	}
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new", EarlierQuote: pairs[0][0], LaterQuote: pairs[0][1], DryRun: true}); out.Reject != "" {
		t.Fatalf("repeating a stored link = %+v", out)
	}
	if _, err := st.DeleteMemory(context.Background(), "new"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM statement_links"); n != 0 {
		t.Fatalf("%d links outlive their memory", n)
	}
}

func TestDryRunLinkStoresNothing(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	in := potteryLink()
	in.DryRun = true
	if out := link(t, st, in); out.Link.State != LinkActive {
		t.Fatalf("dry run outcome = %+v", out)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM statement_links"); n != 0 {
		t.Fatalf("dry run stored %d links", n)
	}
}

func TestReplacedClaimMarksOnlyQuestionsAboutIt(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"),
		Content: "atlas.replicas = 3\nThe atlas runbook lives in the wiki under Operations."})
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "atlas.replicas = 5"})
	res := search(t, st, SearchParams{Query: "how many atlas replicas"})
	old := result(t, res, "old")
	if old.Superseded || len(old.StaleClaims) != 1 {
		t.Fatalf("setup: old = %+v", old)
	}
	if old.Outdated != OutdatedForQuestion || old.ReplacedBy != "new" {
		t.Fatalf("old = outdated %q replaced by %q, want question/new", old.Outdated, old.ReplacedBy)
	}
	if ids := resultIDs(res); ids[0] != "new" {
		t.Fatalf("order = %v, want the replacement first", ids)
	}
	res = search(t, st, SearchParams{Query: "where is the atlas runbook"})
	if r := result(t, res, "old"); r.Outdated != "" {
		t.Fatalf("a question about the live part marked the memory %q", r.Outdated)
	}
	res = search(t, st, SearchParams{Query: "atlas"})
	if r := result(t, res, "old"); r.Outdated != "" {
		t.Fatalf("a question naming only the shared subject marked the memory %q", r.Outdated)
	}
}

func TestSearchResultWithoutLinksKeepsItsShape(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	raw, err := json.Marshal(search(t, st, SearchParams{Query: "where does the pottery class meet"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"outdated", "replaced_by", "outdated_statements"} {
		if strings.Contains(string(raw), "\""+key+"\"") {
			t.Errorf("response without links carries %q: %s", key, raw)
		}
	}
}

func TestRelatedMemoriesNeedsNoEmbeddings(t *testing.T) {
	st := openTest(t, nil)
	seedPottery(t, st)
	for i, text := range []string{"Bins go out on Tuesday night.", "The boiler was serviced in spring.",
		"Parking permits renew each April.", "Hall keys are with the caretaker."} {
		put(t, st, UpsertInput{ID: "other" + string(rune('a'+i)), OccurredAt: day("2026-01-20"), Content: text})
	}
	focus, related, err := st.RelatedMemories(context.Background(), "new", "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if focus.ID != "new" || focus.Date != "2026-02-10" || len(related) != 1 || related[0].ID != "old" {
		t.Fatalf("focus %s %s related %+v, want only old", focus.ID, focus.Date, related)
	}
}

func TestStoreWithoutLinkSchemaIsUpgradedOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "holt.db")
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "old", OccurredAt: day("2026-01-10"), Content: "Pottery class meets in the annex on Wednesdays."})
	for _, stmt := range []string{"DROP TABLE statement_links", "ALTER TABLE memories DROP COLUMN adjudicated_at"} {
		if _, err := st.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	put(t, st, UpsertInput{ID: "new", OccurredAt: day("2026-02-10"), Content: "The pottery class now meets in the main hall."})
	if out := link(t, st, LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"}); out.Link.State != LinkActive {
		t.Fatalf("link on an upgraded store = %+v", out)
	}
	pending, err := st.ListUnadjudicated(context.Background(), "", "", 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %d, %v; want both memories queued", len(pending), err)
	}
}

// Set HOLT_OLDER_BINARY to a holt binary built before statement links existed.
func TestOlderBinaryOpensDatabaseWithLinks(t *testing.T) {
	older := os.Getenv("HOLT_OLDER_BINARY")
	if older == "" {
		t.Skip("HOLT_OLDER_BINARY is not set")
	}
	path := filepath.Join(t.TempDir(), "holt.db")
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	seedPottery(t, st)
	link(t, st, potteryLink())
	if _, err := st.DB().Exec("UPDATE memories SET adjudicated_at = updated_at"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(older, "distill", "-db", path, "-ollama-url", "", "-json")
	cmd.Env = append(os.Environ(), "MEMORY_SERVICE_TOKEN=local-test-token")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("older binary failed on a database with links: %v\n%s", err, out)
	}
	var summary map[string]any
	if err := json.Unmarshal(out[strings.Index(string(out), "{"):], &summary); err != nil {
		t.Fatalf("older binary printed no summary: %v\n%s", err, out)
	}

	st, err = Open(path, nil)
	if err != nil {
		t.Fatalf("reopen after the older binary: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	res := search(t, st, SearchParams{Query: "where does the pottery class meet"})
	if r := result(t, res, "old"); r.Outdated != OutdatedForQuestion || r.ReplacedBy != "new" {
		t.Fatalf("link lost after the older binary ran: %+v", r)
	}
}
