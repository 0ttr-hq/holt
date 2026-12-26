package eval

import (
	"context"
	"testing"
)

type cannedEngine struct {
	replies map[string]Reply
	force   string
}

func (e cannedEngine) Search(_ context.Context, q Query, _ Config) (Reply, error) {
	rep := e.replies[q.ID]
	if e.force != "" {
		rep.Status = e.force
	}
	return rep, nil
}

func (cannedEngine) Close() error { return nil }

func answerablePassed(r Report) int {
	n := 0
	for _, qr := range r.Results {
		if qr.Pass && qr.Query.Expect != "abstain" && qr.Query.Expect != "conflict" {
			n++
		}
	}
	return n
}

func TestFlaggingEveryReplyWeakCannotScoreHigher(t *testing.T) {
	gold := Hit{ID: "g", Content: "atlas listens on port 8443"}
	other := Hit{ID: "x", Content: "the cache is warm"}
	fact := []string{"8443"}
	qs := []Query{
		{ID: "a1", Expect: "answer", GoldIDs: []string{"g"}, RequiredFacts: fact},
		{ID: "a2", Expect: "answer", GoldIDs: []string{"g"}, RequiredFacts: fact},
		{ID: "a3", Expect: "answer", GoldIDs: []string{"g"}, RequiredFacts: fact},
		{ID: "a4", Expect: "answer", GoldIDs: []string{"g"}, RequiredFacts: fact},
		{ID: "n1", Expect: "abstain"},
		{ID: "n2", Expect: "abstain"},
		{ID: "c1", Expect: "conflict", GoldIDs: []string{"g"}},
	}
	replies := map[string]Reply{
		"a1": {Status: "ok", Hits: []Hit{gold}},
		"a2": {Status: "ok", Hits: []Hit{gold, other}},
		"a3": {Status: "ok", Hits: []Hit{other}},
		"a4": {Status: "weak", Hits: []Hit{gold}},
		"n1": {Status: "ok", Hits: []Hit{other}},
		"n2": {Status: "abstain"},
		"c1": {Status: "conflict", Hits: []Hit{gold, other}},
	}
	ctx := context.Background()
	real, err := RunWith(ctx, cannedEngine{replies: replies}, "canned", qs, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	if got := answerablePassed(real); got != 2 {
		t.Fatalf("real engine passed %d answerable queries, want 2", got)
	}
	if real.Overall.FalseSignals != 1 {
		t.Errorf("real engine false signals = %d, want 1", real.Overall.FalseSignals)
	}
	for _, status := range []string{"weak", "abstain", "conflict"} {
		forced, err := RunWith(ctx, cannedEngine{replies: replies, force: status}, "canned", qs, ConfigDefault)
		if err != nil {
			t.Fatal(err)
		}
		if got := answerablePassed(forced); got > answerablePassed(real) || got != 0 {
			t.Errorf("forcing %q passed %d answerable queries, the real engine %d", status, got, answerablePassed(real))
		}
		if got := forced.Overall.FalseSignalRate(); got != 1 {
			t.Errorf("forcing %q: false signal rate %v, want 1", status, got)
		}
	}
}

func TestAbstainScoringIsUnchanged(t *testing.T) {
	q := Query{ID: "n", Expect: "abstain"}
	for _, rep := range []Reply{
		{Status: "abstain", Hits: []Hit{{ID: "x"}}},
		{Status: "weak", Hits: []Hit{{ID: "x"}}},
		{Status: "ok"},
	} {
		if qr := Score(q, rep); !qr.Pass || !qr.AbstainedRight {
			t.Errorf("%+v should count as abstaining", rep)
		}
	}
	if qr := Score(q, Reply{Status: "ok", Hits: []Hit{{ID: "x"}}}); qr.Pass {
		t.Errorf("a confident answer passed an abstain query")
	}
}

func TestRequiredFactsMustComeFromAGoldHit(t *testing.T) {
	q := Query{Expect: "answer", GoldIDs: []string{"gold"}, RequiredFacts: []string{"port 20"}}
	elsewhere := Score(q, Reply{Status: "ok", Hits: []Hit{{ID: "gold", Content: "The relay port changed."}, {ID: "other", Content: "Use port 20 for ftp."}}})
	if elsewhere.Pass || elsewhere.FactsFound != 0 {
		t.Fatalf("a fact from a non-gold hit counted: pass %v, facts %.2f", elsewhere.Pass, elsewhere.FactsFound)
	}
	inGold := Score(q, Reply{Status: "ok", Hits: []Hit{{ID: "other"}, {ID: "gold", Content: "The relay now uses port 20."}}})
	if !inGold.Pass || inGold.FactsFound != 1 {
		t.Fatalf("a fact in the gold hit was missed: pass %v, facts %.2f", inGold.Pass, inGold.FactsFound)
	}
}
