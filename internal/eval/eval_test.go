package eval

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mustSets(t *testing.T) (dev, held []Query) {
	t.Helper()
	dev, err := LoadDev()
	if err != nil {
		t.Fatal(err)
	}
	held, err = LoadHeldout()
	if err != nil {
		t.Fatal(err)
	}
	return dev, held
}

var knownDimensions = map[string]bool{
	"exact_fact": true, "multi_hop": true, "temporal": true, "distractor": true, "token_budget": true,
	"superseding": true, "collateral_fact": true, "conflict": true, "causal_chain": true,
	"temporal_range": true, "salience": true, "abstain": true, "answerable_rare": true,
}

func checkCorpus(t *testing.T, name string, corpus []Memory) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	for _, m := range corpus {
		if m.ID == "" || m.Title == "" || m.Content == "" || m.Bucket == "" || m.Scope == "" {
			t.Errorf("%s: incomplete memory %+v", name, m)
		}
		if ids[m.ID] {
			t.Errorf("%s: duplicate corpus id %s", name, m.ID)
		}
		ids[m.ID] = true
		switch m.Authority {
		case "system", "verified", "user", "inferred":
		default:
			t.Errorf("%s %s: bad authority %q", name, m.ID, m.Authority)
		}
		if m.OccurredAt == "" {
			t.Errorf("%s %s: missing occurred_at", name, m.ID)
		}
	}
	return ids
}

func checkQueries(t *testing.T, name string, qs []Query, ids map[string]bool, seen map[string]bool) {
	t.Helper()
	for _, q := range qs {
		if seen[q.ID] {
			t.Errorf("duplicate query id %s", q.ID)
		}
		seen[q.ID] = true
		if q.Query == "" || !knownDimensions[q.Dimension] {
			t.Errorf("%s %s: bad query or dimension", name, q.ID)
		}
		var refs []string
		refs = append(refs, q.GoldIDs...)
		refs = append(refs, q.ForbiddenIDs...)
		refs = append(refs, q.NotStaleIDs...)
		for _, id := range refs {
			if !ids[id] {
				t.Errorf("%s %s: unknown id %s", name, q.ID, id)
			}
		}
		switch q.Expect {
		case "answer", "conflict":
			if len(q.GoldIDs) == 0 {
				t.Errorf("%s %s: no gold ids", name, q.ID)
			}
		case "abstain":
			if len(q.GoldIDs) != 0 {
				t.Errorf("%s %s: abstain with gold ids", name, q.ID)
			}
		default:
			t.Errorf("%s %s: bad expect %q", name, q.ID, q.Expect)
		}
	}
}

func TestFixturesConsistent(t *testing.T) {
	corpus, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	dev, held := mustSets(t)
	if len(corpus) == 0 || len(dev) == 0 || len(held) == 0 {
		t.Fatal("empty fixture")
	}
	ids := checkCorpus(t, "corpus", corpus)
	seen := map[string]bool{}
	checkQueries(t, "dev", dev, ids, seen)
	checkQueries(t, "heldout", held, ids, seen)
}

func TestFreshFixturesConsistent(t *testing.T) {
	corpus, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := LoadFreshCorpus()
	if err != nil {
		t.Fatal(err)
	}
	qs, err := LoadFresh()
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) == 0 || len(qs) == 0 {
		t.Fatal("empty fixture")
	}
	ids := checkCorpus(t, "fresh_corpus", fresh)
	seen := map[string]bool{}
	checkQueries(t, "fresh", qs, ids, seen)
	oldIDs := map[string]bool{}
	oldTitles := map[string]bool{}
	for _, m := range corpus {
		oldIDs[m.ID] = true
		oldTitles[strings.ToLower(m.Title)] = true
	}
	titles := map[string]bool{}
	byID := map[string]Memory{}
	for _, m := range fresh {
		byID[m.ID] = m
		if oldIDs[m.ID] {
			t.Errorf("fresh memory %s shares an id with corpus.jsonl", m.ID)
		}
		lt := strings.ToLower(m.Title)
		if oldTitles[lt] {
			t.Errorf("fresh memory %s shares title %q with corpus.jsonl", m.ID, m.Title)
		}
		if titles[lt] {
			t.Errorf("duplicate fresh title %q", m.Title)
		}
		titles[lt] = true
	}
	for _, q := range qs {
		if q.Expect == "abstain" {
			continue
		}
		var hay strings.Builder
		for _, id := range q.GoldIDs {
			hay.WriteString(strings.ToLower(byID[id].Title + " " + byID[id].Content + " "))
		}
		for _, f := range q.RequiredFacts {
			if !strings.Contains(hay.String(), strings.ToLower(f)) {
				t.Errorf("%s: required fact %q not in gold notes", q.ID, f)
			}
		}
	}
}

func runAllInfo(t *testing.T, cfg Config) (d, h Report, di, hi IngestInfo) {
	t.Helper()
	dev, held := mustSets(t)
	corpus, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	d, di, err = RunOnInfo(ctx, "dev", corpus, dev, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, hi, err = RunOnInfo(ctx, "heldout", corpus, held, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d, h, di, hi
}

func runAll(t *testing.T, cfg Config) (Report, Report) {
	t.Helper()
	d, h, _, _ := runAllInfo(t, cfg)
	return d, h
}

func TestDeterministic(t *testing.T) {
	d1, h1 := runAll(t, ConfigDefault)
	d2, h2 := runAll(t, ConfigDefault)
	if !reflect.DeepEqual(d1, d2) || !reflect.DeepEqual(h1, h2) {
		t.Fatal("two runs produced different reports")
	}
	if d1.Table() != d2.Table() {
		t.Fatal("tables differ")
	}
}

func TestBudgetNeverExceededBeyondFirstItem(t *testing.T) {
	for _, cfg := range StandardConfigurations {
		d, h := runAll(t, cfg)
		for _, rep := range []Report{d, h} {
			for _, qr := range rep.Results {
				q := qr.Query
				if q.MaxTokens <= 0 || len(qr.Reply.Hits) < 2 {
					continue
				}
				first := qr.Reply.Hits[0]
				rest := qr.Reply.Tokens - EstimateTokens(first.Title, first.Content)
				if rest > q.MaxTokens {
					t.Errorf("%s/%s/%s: tokens %d beyond first item exceed budget %d", cfg.Name, rep.Set, q.ID, rest, q.MaxTokens)
				}
			}
		}
	}
}

// fieldSelected reports whether HOLT_EVAL_SETS names the field set. It runs
// only on request, so that routine test runs leave the validation set unseen.
func fieldSelected() bool {
	for _, name := range strings.Split(os.Getenv("HOLT_EVAL_SETS"), ",") {
		if strings.TrimSpace(name) == "field" {
			return true
		}
	}
	return false
}

func staleChecks(r Report) string {
	checked, falseStale, falseConflict := 0, 0, 0
	for _, qr := range r.Results {
		if len(qr.Query.NotStaleIDs) == 0 && !qr.Query.NotConflict {
			continue
		}
		checked++
		keep := map[string]bool{}
		for _, id := range qr.Query.NotStaleIDs {
			keep[id] = true
		}
		for _, h := range qr.Reply.Hits {
			if keep[h.ID] && h.Superseded {
				falseStale++
				break
			}
		}
		if qr.Query.NotConflict && qr.Reply.Status == "conflict" {
			falseConflict++
		}
	}
	return fmt.Sprintf("set=%s config=%s not-stale/not-conflict checks: n=%d falsely_superseded=%d falsely_conflict=%d\n", r.Set, r.Config.Name, checked, falseStale, falseConflict)
}

func runScored(t *testing.T, set string, loadCorpus func() ([]Memory, error), loadQueries func() ([]Query, error), cfg Config) (Report, string, IngestInfo) {
	t.Helper()
	corpus, err := loadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	qs, err := loadQueries()
	if err != nil {
		t.Fatal(err)
	}
	lenient, strict, info, err := RunOnScored(context.Background(), set, corpus, qs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return lenient, ScoringTables(lenient, strict), info
}

func TestEvalReport(t *testing.T) {
	for _, cfg := range StandardConfigurations {
		_, d, di := runScored(t, "dev", LoadCorpus, LoadDev, cfg)
		_, h, hi := runScored(t, "heldout", LoadCorpus, LoadHeldout, cfg)
		f, ft, fi := runScored(t, "fresh", LoadFreshCorpus, LoadFresh, cfg)
		t.Log("\n" + di.Header(true) + d)
		t.Log("\n" + hi.Header(false) + h)
		t.Log("\n" + fi.Header(false) + ft + staleChecks(f))
		if fieldSelected() {
			v, vt, vi := runScored(t, "field", LoadFieldCorpus, LoadField, cfg)
			t.Log("\n" + vi.Header(false) + vt + staleChecks(v))
		}
	}
}

// sourceMentions reports, for each Go file under internal and cmd, the ids of
// the queries whose text or required facts of 12 or more bytes it contains.
// Test files count unless skipTests is set.
func sourceMentions(t *testing.T, qs []Query, skipTests bool) map[string][]string {
	t.Helper()
	needles := map[string]string{}
	for _, q := range qs {
		for _, n := range append([]string{q.Query}, q.RequiredFacts...) {
			if len(n) >= 12 {
				needles[strings.ToLower(n)] = q.ID
			}
		}
	}
	found := map[string][]string{}
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || (skipTests && strings.HasSuffix(path, "_test.go")) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			src := strings.ToLower(string(data))
			for n, id := range needles {
				if strings.Contains(src, n) {
					found[path] = append(found[path], id)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return found
}

func TestHeldoutNotInSource(t *testing.T) {
	held, err := LoadHeldout()
	if err != nil {
		t.Fatal(err)
	}
	for path, ids := range sourceMentions(t, held, true) {
		t.Errorf("%s contains text from held-out queries %v", path, ids)
	}
}

func TestFreshNotInSource(t *testing.T) {
	fresh, err := LoadFresh()
	if err != nil {
		t.Fatal(err)
	}
	for path, ids := range sourceMentions(t, fresh, false) {
		t.Errorf("%s contains text from fresh queries %v", path, ids)
	}
}
