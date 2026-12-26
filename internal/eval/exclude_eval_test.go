package eval

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

type excludeCheck struct {
	leftOut, absentNamed, breaches int
}

func (c *excludeCheck) add(o excludeCheck) {
	c.leftOut += o.leftOut
	c.absentNamed += o.absentNamed
	c.breaches += o.breaches
}

func searchAt(ctx context.Context, st *store.Store, q Query, limit, budget int, mode string) (store.SearchResponse, error) {
	return st.Search(ctx, store.SearchParams{Query: q.Query, Limit: limit, NoTrack: true, MaxTokens: budget, Superseded: mode,
		Now: func() time.Time { return EvalNow }})
}

// checkExclude searches once in exclude mode and counts what it left out, the
// results whose outdated_statements name a memory neither returned nor left
// out, and breaches of the exclude contract. demote is the same search in the
// default mode with no budget.
func checkExclude(ctx context.Context, st *store.Store, q Query, limit, budget int, demote store.SearchResponse) (excludeCheck, error) {
	res, err := searchAt(ctx, st, q, limit, budget, "exclude")
	if err != nil {
		return excludeCheck{}, err
	}
	var c excludeCheck
	var kept []string
	left := map[string]bool{}
	for _, r := range res.Results {
		kept = append(kept, r.ID)
		if len(r.Replaces) > 0 && r.Outdated != "" {
			c.breaches++
		}
		for _, l := range r.Replaces {
			if left[l.ID] {
				c.breaches++
			}
			left[l.ID] = true
		}
	}
	c.leftOut = len(left)
	held := func(id string) bool { return left[id] || slices.Contains(kept, id) }
	for _, r := range res.Results {
		if left[r.ID] {
			c.breaches++
		}
		if slices.ContainsFunc(r.OutdatedStatements, func(s store.OutdatedStatement) bool { return !held(s.ReplacedBy) }) {
			c.absentNamed++
		}
	}
	for id := range left {
		i := slices.IndexFunc(demote.Results, func(r store.SearchResult) bool { return r.ID == id })
		if i < 0 {
			c.breaches++
			continue
		}
		r := demote.Results[i]
		for _, s := range r.StaleClaims {
			if !held(s.SupersededBy) {
				c.breaches++
			}
		}
		for _, s := range r.OutdatedStatements {
			if !held(s.ReplacedBy) {
				c.breaches++
			}
		}
	}
	return c, nil
}

// excludeContract checks every query at several limits and budgets; asked
// counts only the searches made as the eval makes them.
func excludeContract(ctx context.Context, st *store.Store, qs []Query) (asked excludeCheck, breaches int, err error) {
	for _, q := range qs {
		for _, limit := range []int{1, 2, 5} {
			demote, err := searchAt(ctx, st, q, limit, 0, "")
			if err != nil {
				return asked, breaches, err
			}
			budgets := []int{0}
			if q.MaxTokens > 0 {
				budgets = append(budgets, q.MaxTokens)
			}
			for _, budget := range budgets {
				c, err := checkExclude(ctx, st, q, limit, budget, demote)
				if err != nil {
					return asked, breaches, err
				}
				breaches += c.breaches
				if limit == 5 && budget == q.MaxTokens {
					asked.add(c)
				}
			}
		}
	}
	return asked, breaches, nil
}

func TestExcludeContractOnEvalSets(t *testing.T) {
	type source struct {
		name    string
		corpus  func() ([]Memory, error)
		queries func() ([]Query, error)
	}
	sets := []source{
		{"dev", LoadCorpus, LoadDev},
		{"heldout", LoadCorpus, LoadHeldout},
		{"fresh", LoadFreshCorpus, LoadFresh},
		{"loose", LoadLooseCorpus, LoadLoose},
	}
	if fieldSelected() {
		sets = append(sets, source{"field", LoadFieldCorpus, LoadField})
	}
	ctx := context.Background()
	for _, set := range sets {
		corpus, err := set.corpus()
		if err != nil {
			t.Fatal(err)
		}
		qs, err := set.queries()
		if err != nil {
			t.Fatal(err)
		}
		eng, err := OpenEngine(ctx, corpus)
		if err != nil {
			t.Fatal(err)
		}
		asked, breaches, err := excludeContract(ctx, eng.(*storeEngine).st, qs)
		eng.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("set=%s superseded=exclude no-llm: left out %d, results naming an absent memory %d, contract breaches %d",
			set.name, asked.leftOut, asked.absentNamed, breaches)
		if breaches > 0 {
			t.Errorf("set=%s: %d breaches of the exclude contract", set.name, breaches)
		}
	}
}
