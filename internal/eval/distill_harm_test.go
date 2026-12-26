package eval

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/store"
)

type scriptedLLM struct{ consolidate, enrich string }

func (s scriptedLLM) GenerateJSON(_ context.Context, system, _ string) (string, error) {
	switch {
	case strings.Contains(system, `"contradictions"`):
		return s.consolidate, nil
	case strings.Contains(system, "extract structured facts"):
		return s.enrich, nil
	}
	return "{}", nil
}

func TestDistillEvalAccounting(t *testing.T) {
	note := func(id, title, content, date string) Memory {
		return Memory{ID: id, Title: title, Content: content, Bucket: "team", Scope: "ops", OccurredAt: date, Authority: "user"}
	}
	corpus := []Memory{
		note("a1", "kiln door", "The kiln door sticks in winter.", "2026-03-01T00:00:00Z"),
		note("a2", "kiln door again", "Rub beeswax on the kiln door hinge.", "2026-03-02T00:00:00Z"),
		note("b2", "glaze supplier", "We buy glaze from Marlow these days.", "2026-05-01T00:00:00Z"),
		note("b9", "glaze supplier old", "Glaze comes from Tindale, account 5512.", "2026-04-01T00:00:00Z"),
	}
	qs := []Query{
		{ID: "q1", Dimension: "exact_fact", Query: "kiln door hinge", GoldIDs: []string{"a1"}, RequiredFacts: []string{"beeswax"}, Expect: "answer"},
		{ID: "q2", Dimension: "exact_fact", Query: "glaze Tindale account", GoldIDs: []string{"b9"}, RequiredFacts: []string{"5512"}, Expect: "answer"},
		{ID: "q3", Dimension: "superseding", Query: "who supplies glaze", GoldIDs: []string{"b2"}, RequiredFacts: []string{"Marlow"}, ForbiddenIDs: []string{"b9"}, Expect: "answer"},
	}
	llm := scriptedLLM{
		consolidate: `{"merges":[{"source_ids":["a1","a2"],"title":"kiln door","content":"Kiln door sticks in winter; rub beeswax on the hinge."}],
			"contradictions":[{"keep_id":"b2","drop_ids":["b9"],"reason":"supplier changed"}]}`,
		enrich: `{"memories":[{"id":"b2","claims":[{"slot":"glaze.supplier","value":"Marlow"},{"slot":"","value":"x"}]}]}`,
	}
	ctx := context.Background()
	conds := evalConditions(len(corpus))
	outs := make([]outcome, len(conds))
	for i, c := range conds {
		var err error
		if outs[i], err = evaluate(ctx, "scripted", corpus, qs, c, llm); err != nil {
			t.Fatal(err)
		}
	}

	if o := outs[0]; o.llm.calls != 0 || o.archived != 0 || o.factsLost != 0 {
		t.Errorf("no-llm: calls %d, archived %d, facts lost %d", o.llm.calls, o.archived, o.factsLost)
	}
	if o := outs[1]; o.llm.calls != 1 || o.archived != 0 || o.claimsStored != 1 ||
		rejectReasons(o.summary.EnrichRejects)[distill.RejectInvalidClaim] != 1 {
		t.Errorf("enrich-only: calls %d, archived %d, stored %d, rejects %+v", o.llm.calls, o.archived, o.claimsStored, o.summary.EnrichRejects)
	}
	if o := outs[2]; o.archived != 0 || o.factsLost != 0 || o.claimsStored != 1 {
		t.Errorf("full-distill: archived %d, facts lost %d, stored %d", o.archived, o.factsLost, o.claimsStored)
	}
	full := outs[3]
	if full.archived != 2 || full.live-len(full.summary.InsightsCreated) != 2 {
		t.Errorf("full: archived %d, live %d", full.archived, full.live)
	}
	if len(full.summary.Contradictions) != 1 || full.summary.Contradictions[0].KeptID != "b2" || len(full.summary.Unresolved) != 0 {
		t.Errorf("full: contradictions %+v, unresolved %+v", full.summary.Contradictions, full.summary.Unresolved)
	}
	if full.factsTracked != 3 || full.factsLost != 1 || full.factsInHistory != 1 || !slices.Equal(full.lostFacts, []string{"5512"}) {
		t.Errorf("full: tracked %d, lost %v, in history %d", full.factsTracked, full.lostFacts, full.factsInHistory)
	}
	results := full.report.Results
	if !slices.Equal(results[0].Query.GoldIDs, []string{"a2"}) || !results[0].Pass {
		t.Errorf("merged gold note not followed: gold %v, pass %v", results[0].Query.GoldIDs, results[0].Pass)
	}
	if results[1].Pass {
		t.Error("query passed although its fact was archived")
	}
	if len(results[2].Query.ForbiddenIDs) != 0 || !results[2].Pass {
		t.Errorf("archived outdated note still counts as a leak: %+v", results[2].Query)
	}

	aged, err := evaluate(ctx, "scripted", corpus, qs, condition{name: "aged", aged: true, run: true, cfg: distill.DefaultConfig()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(aged.summary.Pruned) != 0 || aged.factsLost != 0 || aged.llm.calls != 0 {
		t.Errorf("aged: pruned %d, facts lost %d, calls %d", len(aged.summary.Pruned), aged.factsLost, aged.llm.calls)
	}
}

func TestForbiddenTextFollowsTheNoteThatAbsorbedIt(t *testing.T) {
	live := map[string]string{"gold": "", "kept": ""}
	next := map[string]string{"old": "kept", "older": "gold"}
	q := followSurvivors(Query{GoldIDs: []string{"gold"}, ForbiddenIDs: []string{"old", "older", "pruned"}}, live, next)
	if !slices.Equal(q.ForbiddenIDs, []string{"kept"}) {
		t.Fatalf("forbidden = %v, want the note that absorbed the outdated text", q.ForbiddenIDs)
	}
}

func TestHarmCountsOutdatedStatementsAndMarkedGold(t *testing.T) {
	q := Query{ID: "q", Expect: "answer", GoldIDs: []string{"g"}, NotStaleIDs: []string{"n"}, RequiredFacts: []string{"6 weeks"}}
	o := outcome{
		report: Report{Results: []QueryResult{{Query: q, Pass: true, Reply: Reply{Hits: []Hit{{ID: "g"}, {ID: "n", Superseded: true}}}}}},
		quoted: map[string]map[string][]string{"q": {"g": {"invoice unpaid after 6 weeks"}, "n": {"van holds 1,500 kilos"}}},
	}
	o.countFlags()
	if o.goldQuoted != 1 || o.goldFactQuote != 1 || o.notStaleQuoted != 1 || o.strictPasses != 0 {
		t.Fatalf("gold quoted %d, fact inside %d, not_stale quoted %d, strict passes %d", o.goldQuoted, o.goldFactQuote, o.notStaleQuoted, o.strictPasses)
	}
}

func TestHarmCountsOnlyQuestionScopedMarksAsScoped(t *testing.T) {
	q := Query{ID: "q", Expect: "answer", GoldIDs: []string{"g"}, ForbiddenIDs: []string{"f", "w"}}
	o := outcome{
		report: Report{Results: []QueryResult{{Query: q, Pass: true, Reply: Reply{Hits: []Hit{{ID: "g"}, {ID: "f", Superseded: true}, {ID: "w", Superseded: true}}}}}},
		marks: map[string][]outdatedHit{"q": {
			{id: "f", scope: store.OutdatedForQuestion, replacedBy: "x"},
			{id: "w", scope: store.OutdatedNote, replacedBy: "g"},
		}},
	}
	o.countFlags()
	if o.scopedHits != 1 || o.noteHits != 1 || o.scopedForbidden != 1 || o.scopedGoldReplacer != 0 {
		t.Fatalf("question-scoped %d, whole-note %d, on forbidden %d, with gold replacement %d",
			o.scopedHits, o.noteHits, o.scopedForbidden, o.scopedGoldReplacer)
	}
}
