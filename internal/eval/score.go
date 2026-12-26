package eval

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Config selects the search variation under test.
type Config struct {
	Name       string
	Superseded string
	Abstain    string
}

// Standard configurations for comparison.
var (
	ConfigDefault          = Config{Name: "default"}
	ConfigAbstainStrict    = Config{Name: "abstain-strict", Abstain: "strict"}
	ConfigAbstainOff       = Config{Name: "abstain-off", Abstain: "off"}
	ConfigSupersededExcl   = Config{Name: "superseded-exclude", Superseded: "exclude"}
	StandardConfigurations = []Config{ConfigDefault, ConfigAbstainStrict, ConfigAbstainOff, ConfigSupersededExcl}
)

// Hit is one returned result in corpus-id terms. CorrectedBy lists the
// memories its stale claims point to as holding the current value.
type Hit struct {
	ID          string
	Title       string
	Content     string
	Superseded  bool
	CorrectedBy []string
}

// Reply is an engine response reduced to what scoring needs.
type Reply struct {
	Status string
	Hits   []Hit
	Tokens int
}

// Engine runs queries against an ingested corpus.
type Engine interface {
	Search(ctx context.Context, q Query, cfg Config) (Reply, error)
	Close() error
}

// QueryResult is the scored outcome of one query.
type QueryResult struct {
	Query          Query
	Reply          Reply
	Pass           bool
	Recall         float64
	RR             float64
	FactsFound     float64
	Leak           bool
	StrictLeak     bool
	ClaimFlagged   bool
	OverBudget     bool
	FalseSignal    bool
	AbstainedRight bool
}

// Stats aggregates a group of query results.
type Stats struct {
	N              int
	Passed         int
	AnswerN        int
	RecallSum      float64
	RRSum          float64
	LeakCheckedN   int
	Leaks          int
	StrictLeaks    int
	FalseSignals   int
	AbstainN       int
	AbstainedRight int
	TokenSum       int
}

// PassRate is the fraction of queries that passed.
func (s Stats) PassRate() float64 { return ratio(s.Passed, s.N) }

// MeanRecall is the mean recall at 5 over answer queries.
func (s Stats) MeanRecall() float64 { return ratioF(s.RecallSum, s.AnswerN) }

// MeanRR is the mean reciprocal rank over answer queries.
func (s Stats) MeanRR() float64 { return ratioF(s.RRSum, s.AnswerN) }

// LeakRate is the fraction of queries with forbidden ids that returned one unmarked.
func (s Stats) LeakRate() float64 { return ratio(s.Leaks, s.LeakCheckedN) }

// StrictLeakRate counts marked superseded results as leaks too.
func (s Stats) StrictLeakRate() float64 { return ratio(s.StrictLeaks, s.LeakCheckedN) }

// FalseSignalRate is the fraction of answerable queries flagged weak, conflict, or abstained.
func (s Stats) FalseSignalRate() float64 { return ratio(s.FalseSignals, s.AnswerN) }

// AbstainRecall is the fraction of abstain queries that were flagged weak, abstained, or returned nothing.
func (s Stats) AbstainRecall() float64 { return ratio(s.AbstainedRight, s.AbstainN) }

// MeanTokens is the mean estimated tokens per query.
func (s Stats) MeanTokens() float64 { return ratio(s.TokenSum, s.N) }

func ratio(n, d int) float64 {
	if d == 0 {
		return -1
	}
	return float64(n) / float64(d)
}

func ratioF(n float64, d int) float64 {
	if d == 0 {
		return -1
	}
	return n / float64(d)
}

// Report is the outcome of one run of a query set.
type Report struct {
	Set       string
	Config    Config
	Overall   Stats
	Dimension map[string]Stats
	Results   []QueryResult
}

// Dimensions lists the dimensions present, sorted.
func (r Report) Dimensions() []string {
	out := make([]string, 0, len(r.Dimension))
	for d := range r.Dimension {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// Failures returns the failing query results in file order.
func (r Report) Failures() []QueryResult {
	var out []QueryResult
	for _, qr := range r.Results {
		if !qr.Pass {
			out = append(out, qr)
		}
	}
	return out
}

// EstimateTokens mirrors the engine's token estimate for one item.
func EstimateTokens(title, content string) int {
	n := (len(title) + len(content)) / 4
	if n < 1 {
		return 1
	}
	return n
}

// Score evaluates one reply against its query. An answerable query fails when
// the reply is flagged weak or conflict or abstains, even if the right results
// came back. Required facts count only when a returned gold memory holds them.
// A forbidden result leaks unless the reply marks it outdated: either the whole
// memory is superseded, or the memory still holds a current fact (it is listed
// in not_stale_ids) and one of its claims is flagged stale with a gold memory
// named as the current source.
func Score(q Query, rep Reply) QueryResult {
	qr := QueryResult{Query: q, Reply: rep}
	abstained := rep.Status == "abstain" || rep.Status == "weak" || len(rep.Hits) == 0
	switch q.Expect {
	case "abstain":
		qr.AbstainedRight = abstained
		qr.Pass = abstained
		return qr
	case "conflict":
		qr.Pass = rep.Status == "conflict" && containsAll(rep.Hits, q.GoldIDs)
		return qr
	}

	top := rep.Hits
	if len(top) > 5 {
		top = top[:5]
	}
	gold := toSet(q.GoldIDs)
	found := 0
	for i, h := range top {
		if gold[h.ID] {
			found++
			if qr.RR == 0 {
				qr.RR = 1 / float64(i+1)
			}
		}
	}
	if len(gold) > 0 {
		qr.Recall = float64(found) / float64(len(gold))
	}

	var text strings.Builder
	for _, h := range rep.Hits {
		if len(gold) > 0 && !gold[h.ID] {
			continue
		}
		text.WriteString(strings.ToLower(h.Title))
		text.WriteByte(' ')
		text.WriteString(strings.ToLower(h.Content))
		text.WriteByte(' ')
	}
	hay := text.String()
	if len(q.RequiredFacts) == 0 {
		qr.FactsFound = 1
	} else {
		n := 0
		for _, f := range q.RequiredFacts {
			if strings.Contains(hay, strings.ToLower(f)) {
				n++
			}
		}
		qr.FactsFound = float64(n) / float64(len(q.RequiredFacts))
	}

	forbidden, partial := toSet(q.ForbiddenIDs), toSet(q.NotStaleIDs)
	for _, h := range rep.Hits {
		if forbidden[h.ID] {
			qr.StrictLeak = true
			switch {
			case h.Superseded:
			case partial[h.ID] && slices.ContainsFunc(h.CorrectedBy, func(id string) bool { return gold[id] }):
				qr.ClaimFlagged = true
			default:
				qr.Leak = true
			}
		}
	}
	if q.MaxTokens > 0 && float64(rep.Tokens) > 1.15*float64(q.MaxTokens) {
		qr.OverBudget = true
	}
	qr.FalseSignal = rep.Status == "abstain" || rep.Status == "weak" || rep.Status == "conflict"
	qr.Pass = qr.FactsFound == 1 && found > 0 && !qr.Leak && !qr.OverBudget && !qr.FalseSignal
	return qr
}

func toSet(ids []string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func containsAll(hits []Hit, ids []string) bool {
	have := make(map[string]bool, len(hits))
	for _, h := range hits {
		have[h.ID] = true
	}
	for _, id := range ids {
		if !have[id] {
			return false
		}
	}
	return true
}

func (s *Stats) add(qr QueryResult) {
	s.N++
	s.TokenSum += qr.Reply.Tokens
	if qr.Pass {
		s.Passed++
	}
	switch qr.Query.Expect {
	case "abstain":
		s.AbstainN++
		if qr.AbstainedRight {
			s.AbstainedRight++
		}
	case "conflict":
	default:
		s.AnswerN++
		s.RecallSum += qr.Recall
		s.RRSum += qr.RR
		if qr.FalseSignal {
			s.FalseSignals++
		}
		if len(qr.Query.ForbiddenIDs) > 0 {
			s.LeakCheckedN++
			if qr.Leak {
				s.Leaks++
			}
			if qr.StrictLeak {
				s.StrictLeaks++
			}
		}
	}
}

// Aggregate builds a report from scored results.
func Aggregate(set string, cfg Config, results []QueryResult) Report {
	rep := Report{Set: set, Config: cfg, Dimension: map[string]Stats{}, Results: results}
	for _, qr := range results {
		rep.Overall.add(qr)
		st := rep.Dimension[qr.Query.Dimension]
		st.add(qr)
		rep.Dimension[qr.Query.Dimension] = st
	}
	return rep
}

// RunWith scores every query against an already-open engine.
func RunWith(ctx context.Context, eng Engine, set string, qs []Query, cfg Config) (Report, error) {
	results := make([]QueryResult, 0, len(qs))
	for _, q := range qs {
		rep, err := eng.Search(ctx, q, cfg)
		if err != nil {
			return Report{}, fmt.Errorf("%s: %w", q.ID, err)
		}
		results = append(results, Score(q, rep))
	}
	return Aggregate(set, cfg, results), nil
}

// Run ingests the corpus into a fresh engine and scores the queries.
func Run(ctx context.Context, set string, qs []Query, cfg Config) (Report, error) {
	corpus, err := LoadCorpus()
	if err != nil {
		return Report{}, err
	}
	eng, err := OpenEngine(ctx, corpus)
	if err != nil {
		return Report{}, err
	}
	defer eng.Close()
	return RunWith(ctx, eng, set, qs, cfg)
}

func pct(v float64) string {
	if v < 0 {
		return "   -"
	}
	return fmt.Sprintf("%4.0f", v*100)
}

func num(v float64, format string) string {
	if v < 0 {
		return "    -"
	}
	return fmt.Sprintf(format, v)
}

// Table renders the report as a compact text table.
func (r Report) Table() string {
	var b strings.Builder
	fmt.Fprintf(&b, "set=%s config=%s\n", r.Set, r.Config.Name)
	fmt.Fprintf(&b, "%-17s %3s %5s %5s %5s %5s %6s %5s %5s %7s\n",
		"dimension", "n", "pass%", "R@5%", "MRR", "leak%", "strict%", "fsig%", "abst%", "tokens")
	row := func(name string, s Stats) {
		fmt.Fprintf(&b, "%-17s %3d %5s %5s %5s %5s %6s %5s %5s %7s\n",
			name, s.N, pct(s.PassRate()), pct(s.MeanRecall()), num(s.MeanRR(), "%5.2f"),
			pct(s.LeakRate()), pct(s.StrictLeakRate()), pct(s.FalseSignalRate()),
			pct(s.AbstainRecall()), num(s.MeanTokens(), "%7.1f"))
	}
	for _, d := range r.Dimensions() {
		row(d, r.Dimension[d])
	}
	row("OVERALL", r.Overall)
	return b.String()
}

// FailureTable renders each failing query with its returned ids.
func (r Report) FailureTable() string {
	var b strings.Builder
	for _, qr := range r.Failures() {
		ids := make([]string, 0, len(qr.Reply.Hits))
		for _, h := range qr.Reply.Hits {
			id := h.ID
			if h.Superseded {
				id += "(sup)"
			} else if len(h.CorrectedBy) > 0 {
				id += "(stale)"
			}
			ids = append(ids, id)
		}
		fmt.Fprintf(&b, "%s [%s] expect=%s status=%s gold=%v forbidden=%v facts=%.2f recall=%.2f overbudget=%v tokens=%d\n  q: %s\n  got: %v\n",
			qr.Query.ID, qr.Query.Dimension, qr.Query.Expect, qr.Reply.Status, qr.Query.GoldIDs, qr.Query.ForbiddenIDs,
			qr.FactsFound, qr.Recall, qr.OverBudget, qr.Reply.Tokens, qr.Query.Query, ids)
	}
	return b.String()
}
