package eval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/store"
)

type evalSet struct {
	name       string
	corpus     func() ([]Memory, error)
	queries    func() ([]Query, error)
	showDetail bool
	note       string
}

var evalSets = []evalSet{
	{"dev", LoadCorpus, LoadDev, true, "corpus.jsonl: the notes the rules and prompts were tuned on"},
	{"loose", LoadLooseCorpus, LoadLoose, true, "loose_corpus.jsonl: written independently, then used for tuning"},
	{"fresh", LoadFreshCorpus, LoadFresh, false, "fresh_corpus.jsonl: written independently, never tuned on"},
	{"heldout", LoadCorpus, LoadHeldout, false, "corpus.jsonl, the dev notes: only the queries are held out, so distill was tuned on this text"},
	{"field", LoadFieldCorpus, LoadField, false, "field_corpus.jsonl: written independently for validation, never tuned on"},
}

// meteredLLM counts traffic and keeps the raw replies.
type meteredLLM struct {
	inner                   distill.LLMClient
	calls, failed           int
	promptChars, replyChars int
	replies                 []string
}

// replayLLM answers a prompt it has seen before from HOLT_EVAL_LLM_CACHE, so a
// change that leaves the prompts alone can be measured without new calls. A
// reply that check refuses is an error and is not cached.
type replayLLM struct {
	inner          distill.LLMClient
	dir            string
	role, model    string
	setting        string
	check          func(reply string) error
	made, replayed int
}

func (r *replayLLM) path(system, user string) string {
	key := system + "\x00" + user
	if r.role != "" {
		key = r.role + "\x00" + r.model + "\x00" + r.setting + "\x00" + key
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(r.dir, hex.EncodeToString(sum[:])+".json")
}

func (r *replayLLM) GenerateJSON(ctx context.Context, system, user string) (string, error) {
	check := r.check
	if check == nil {
		check = func(string) error { return nil }
	}
	if r.dir != "" {
		if cached, err := os.ReadFile(r.path(system, user)); err == nil && check(string(cached)) == nil {
			r.replayed++
			return string(cached), nil
		}
	}
	r.made++
	reply, err := r.inner.GenerateJSON(ctx, system, user)
	if err != nil {
		return "", err
	}
	if err := check(reply); err != nil {
		return "", err
	}
	if r.dir == "" {
		return reply, nil
	}
	return reply, os.WriteFile(r.path(system, user), []byte(reply), 0o600)
}

func (m *meteredLLM) GenerateJSON(ctx context.Context, system, user string) (string, error) {
	m.calls++
	m.promptChars += utf8.RuneCountInString(system) + utf8.RuneCountInString(user)
	reply, err := m.inner.GenerateJSON(ctx, system, user)
	if err != nil {
		m.failed++
		return "", err
	}
	m.replyChars += utf8.RuneCountInString(reply)
	m.replies = append(m.replies, reply)
	return reply, nil
}

type condition struct {
	name string
	// aged dates every note's last update at its occurred_at instead of last week.
	aged bool
	run  bool
	cfg  distill.Config
	// superseded is the search mode; empty is the default.
	superseded string
}

type outcome struct {
	cond     condition
	report   Report
	strict   Report
	summary  distill.Summary
	llm      *meteredLLM
	live     int
	archived int
	ingest   IngestInfo

	factsTracked, factsLost, factsInHistory int
	goldFacts, goldFactsLost                int
	lostFacts                               []string
	lostDetail                              []string
	factQueries, factQueriesFound           int

	notStaleN, falseStale       int
	notConflictN, falseConflict int
	goldMarked, conflictMarked  int
	claimFlagged                int

	marked, unmarked int
	unmarkedIDs      []string

	notStaleClaimMarked, goldClaimMarked int

	marks                                              map[string][]outdatedHit
	scopedHits, scopedForbidden, scopedGold, scopedNot int
	scopedPasses, scopedGoldReplacer, noteHits         int

	quoted                                    map[string]map[string][]string
	notStaleQuoted, goldQuoted, goldFactQuote int
	strictPasses                              int

	claimsStored int

	// ex is the same store searched with superseded=exclude; nil under include.
	ex *excluded
}

type excluded struct {
	lenient, strict                           Report
	leftOut, gold, notStale, forbidden, other int
	asked                                     excludeCheck
	breaches                                  int
}

func evalConditions(corpusSize int) []condition {
	enrich := distill.DefaultConfig()
	enrich.EnrichOnly = true
	enrich.MaxEnrichPerRun = corpusSize
	consolidate := distill.DefaultConfig()
	consolidate.Consolidate = true
	return []condition{
		{name: "no-llm"},
		{name: "enrich-only", run: true, cfg: enrich},
		{name: "full-distill", run: true, cfg: distill.DefaultConfig()},
		{name: "consolidate", run: true, cfg: consolidate},
	}
}

func providerFromEnv(t *testing.T, model string) distill.ResolvedProvider {
	t.Helper()
	name := strings.ToLower(strings.TrimSpace(os.Getenv("HOLT_LLM_PROVIDER")))
	if name == "" {
		name = distill.ProviderAnthropic
	}
	if name != distill.ProviderOllama {
		if _, err := distill.ResolveAPIKey(name, distill.ProviderEnv{}); err != nil {
			t.Skip(err)
		}
	}
	p, err := distill.NewProviderClient(distill.ProviderConfig{
		Provider:          name,
		URL:               os.Getenv("HOLT_LLM_URL"),
		OllamaURL:         os.Getenv("OLLAMA_URL"),
		Model:             model,
		Effort:            os.Getenv("HOLT_LLM_EFFORT"),
		AllowInsecureHTTP: os.Getenv("HOLT_LLM_ALLOW_INSECURE_HTTP") == "1",
	}, distill.ProviderEnv{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Client == nil {
		t.Skip("no LLM configured: set OLLAMA_URL for the ollama provider")
	}
	return p
}

func replayFromEnv(t *testing.T, model string) *replayLLM {
	t.Helper()
	provider := providerFromEnv(t, model)
	dir := os.Getenv("HOLT_EVAL_LLM_CACHE")
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setting := provider.Name + "\x00" + strings.ToLower(strings.TrimSpace(os.Getenv("HOLT_LLM_EFFORT")))
	return &replayLLM{inner: provider.Client, dir: dir, model: provider.Model, setting: setting}
}

func forEachSet(t *testing.T, run func(t *testing.T, set evalSet, corpus []Memory, qs []Query)) {
	t.Helper()
	selected := os.Getenv("HOLT_EVAL_SETS")
	if selected == "" {
		selected = "dev,loose"
	}
	for _, name := range strings.Split(selected, ",") {
		name = strings.TrimSpace(name)
		i := slices.IndexFunc(evalSets, func(s evalSet) bool { return s.name == name })
		if i < 0 {
			t.Fatalf("unknown set %q in HOLT_EVAL_SETS", name)
		}
		set := evalSets[i]
		t.Run(name, func(t *testing.T) {
			corpus, err := set.corpus()
			if errors.Is(err, fs.ErrNotExist) {
				t.Skipf("no corpus fixture for set %s", name)
			}
			if err != nil {
				t.Fatal(err)
			}
			qs, err := set.queries()
			if errors.Is(err, fs.ErrNotExist) {
				t.Skipf("no query fixture for set %s", name)
			}
			if err != nil {
				t.Fatal(err)
			}
			run(t, set, corpus, qs)
		})
	}
}

func TestDistillEval(t *testing.T) {
	if os.Getenv("HOLT_EVAL_LLM") != "1" {
		t.Skip("set HOLT_EVAL_LLM=1 and an LLM key to measure distill")
	}
	mode := os.Getenv("HOLT_EVAL_SUPERSEDED")
	if !slices.Contains([]string{"", "demote", "exclude", "include"}, mode) {
		t.Fatalf("HOLT_EVAL_SUPERSEDED = %q, want demote, exclude, or include", mode)
	}
	llm := replayFromEnv(t, os.Getenv("HOLT_DISTILL_MODEL"))
	forEachSet(t, func(t *testing.T, set evalSet, corpus []Memory, qs []Query) {
		var runs []outcome
		for _, c := range evalConditions(len(corpus)) {
			c.superseded = mode
			o, err := evaluate(context.Background(), set.name, corpus, qs, c, llm)
			if err != nil {
				t.Fatal(err)
			}
			t.Log("\n" + o.ingest.Header(set.showDetail) + ScoringTables(o.report, o.strict))
			runs = append(runs, o)
		}
		aged, err := evaluate(context.Background(), set.name, corpus, qs,
			condition{name: "aged-no-llm", aged: true, run: true, cfg: distill.DefaultConfig(), superseded: mode}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Log("\n" + harmTable(set.name, llm.model, runs, aged, set.note))
		if aged.ex != nil {
			cols := append(slices.Clone(runs), aged)
			t.Log("\n" + excludeTable(set.name, cols))
			for _, o := range cols {
				if o.ex.breaches > 0 {
					t.Errorf("%s: %d breaches of the exclude contract", o.cond.name, o.ex.breaches)
				}
			}
		}
		if set.showDetail && os.Getenv("HOLT_EVAL_VERBOSE") == "1" {
			t.Log("\n" + detail(runs))
		}
	})
}

func openDated(ctx context.Context, corpus []Memory, aged bool) (*storeEngine, error) {
	eng, err := OpenEngine(ctx, corpus)
	if err != nil {
		return nil, err
	}
	e := eng.(*storeEngine)
	if err := datePast(ctx, e.st, aged); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (o *outcome) distill(ctx context.Context, st *store.Store) error {
	if !o.cond.run {
		return nil
	}
	var client distill.LLMClient
	if o.llm.inner != nil {
		client = o.llm
	}
	d := distill.NewDistiller(st, client, o.cond.cfg)
	d.SetNowFunc(func() time.Time { return EvalNow })
	return pinWrites(ctx, st, func() error {
		var err error
		o.summary, err = d.Run(ctx)
		return err
	})
}

// pinWrites runs write and then stamps what it wrote at EvalNow, because store
// writes carry wall-clock stamps, which search output shows and ranking ties use.
// For the same reason, memories it creates get ids from a fixed sequence.
func pinWrites(ctx context.Context, st *store.Store, write func() error) error {
	type stamps struct{ created, updated string }
	read := func() (map[string]stamps, error) {
		rows, err := st.DB().QueryContext(ctx, "SELECT id, created_at, updated_at FROM memories")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make(map[string]stamps)
		for rows.Next() {
			var (
				id string
				s  stamps
			)
			if err := rows.Scan(&id, &s.created, &s.updated); err != nil {
				return nil, err
			}
			out[id] = s
		}
		return out, rows.Err()
	}
	before, err := read()
	if err != nil {
		return err
	}
	var lastLog int64
	if err := st.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM access_log").Scan(&lastLog); err != nil {
		return err
	}
	var made int
	st.SetIDFunc(func() string {
		made++
		sum := sha256.Sum256(fmt.Appendf(nil, "write %d", made))
		return hex.EncodeToString(sum[:16])
	})
	err = write()
	st.SetIDFunc(nil)
	if err != nil {
		return err
	}
	after, err := read()
	if err != nil {
		return err
	}
	at := EvalNow.Format(time.RFC3339)
	for id, s := range after {
		old, existed := before[id]
		if !existed || s.created != old.created {
			if _, err := st.DB().ExecContext(ctx, "UPDATE memories SET created_at = ? WHERE id = ?", at, id); err != nil {
				return err
			}
		}
		if !existed || s.updated != old.updated {
			if _, err := st.DB().ExecContext(ctx, "UPDATE memories SET updated_at = ? WHERE id = ?", at, id); err != nil {
				return err
			}
		}
	}
	if _, err := st.DB().ExecContext(ctx, "UPDATE access_log SET accessed_at = ? WHERE id > ?", at, lastLog); err != nil {
		return err
	}
	st.ReloadVectorCache()
	return nil
}

// evaluate scores the queries on a fresh store after applying one condition. A
// nil llm runs only the stages that need none.
func evaluate(ctx context.Context, set string, corpus []Memory, qs []Query, c condition, llm distill.LLMClient) (outcome, error) {
	o := outcome{cond: c, llm: &meteredLLM{inner: llm}}
	e, err := openDated(ctx, corpus, c.aged)
	if err != nil {
		return o, err
	}
	defer e.Close()
	before, err := liveText(ctx, e.st)
	if err != nil {
		return o, err
	}
	markedBefore, err := markedOutdated(ctx, e.st)
	if err != nil {
		return o, err
	}
	if err := o.distill(ctx, e.st); err != nil {
		return o, err
	}
	after, err := liveText(ctx, e.st)
	if err != nil {
		return o, err
	}
	next, history, err := revisions(ctx, e.st)
	if err != nil {
		return o, err
	}
	if err := e.st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM claims WHERE source = 'llm'").Scan(&o.claimsStored); err != nil {
		return o, err
	}
	markedAfter, err := markedOutdated(ctx, e.st)
	if err != nil {
		return o, err
	}
	o.marked = len(markedAfter)
	for id := range markedBefore {
		if _, live := after[id]; live && !markedAfter[id] {
			o.unmarked++
			o.unmarkedIDs = append(o.unmarkedIDs, id)
		}
	}
	slices.Sort(o.unmarkedIDs)
	o.live = len(after)
	for id := range before {
		if _, ok := after[id]; !ok {
			o.archived++
		}
	}

	resolved := make([]Query, len(qs))
	followed := make([]Query, len(qs))
	for i, q := range qs {
		resolved[i] = e.resolve(q)
		followed[i] = followSurvivors(resolved[i], after, next)
	}
	if o.report, err = RunWith(ctx, e, set, followed, Config{Name: c.name, Superseded: c.superseded}); err != nil {
		return o, err
	}
	o.ingest = e.Info()
	o.strict = e.strict(o.report)
	o.marks = e.marks
	o.quoted = e.quoted
	o.countFacts(resolved, followed, before, after, history)
	o.countFlags()
	if c.superseded == "include" {
		return o, nil
	}
	o.ex = &excluded{lenient: o.report, strict: o.strict}
	e.marks, e.quoted = nil, nil
	demote := o.report
	if c.superseded == "exclude" {
		if demote, err = RunWith(ctx, e, set, followed, ConfigDefault); err != nil {
			return o, err
		}
	} else {
		if o.ex.lenient, err = RunWith(ctx, e, set, followed, Config{Name: c.name, Superseded: "exclude"}); err != nil {
			return o, err
		}
		o.ex.strict = e.strict(o.ex.lenient)
	}
	o.ex.countLeftOut(demote)
	o.ex.asked, o.ex.breaches, err = excludeContract(ctx, e.st, followed)
	return o, err
}

func (x *excluded) countLeftOut(demote Report) {
	for i, qr := range x.lenient.Results {
		for _, h := range demote.Results[i].Reply.Hits {
			if slices.ContainsFunc(qr.Reply.Hits, func(kept Hit) bool { return kept.ID == h.ID }) {
				continue
			}
			x.leftOut++
			gold := slices.Contains(qr.Query.GoldIDs, h.ID)
			notStale := slices.Contains(qr.Query.NotStaleIDs, h.ID)
			forbidden := slices.Contains(qr.Query.ForbiddenIDs, h.ID)
			if gold {
				x.gold++
			}
			if notStale {
				x.notStale++
			}
			if forbidden {
				x.forbidden++
			}
			if !gold && !notStale && !forbidden {
				x.other++
			}
		}
	}
}

func excludeTable(set string, cols []outcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "superseded-exclude set=%s: each store searched again with superseded=exclude after the scored pass, on its own marks\n", set)
	b.WriteString("left out: a result the default mode returned in its top 5 and exclude did not\n")
	b.WriteString("contract breaches: checked at limits 1, 2, and 5, with no budget and with the query's max_tokens\n")
	row := func(label string, value func(x *excluded) string) {
		fmt.Fprintf(&b, "%-52s", label)
		for _, o := range cols {
			fmt.Fprintf(&b, " %12s", value(o.ex))
		}
		b.WriteByte('\n')
	}
	count := func(label string, value func(x *excluded) int) {
		row(label, func(x *excluded) string { return fmt.Sprint(value(x)) })
	}
	fmt.Fprintf(&b, "%-52s", "")
	for _, o := range cols {
		fmt.Fprintf(&b, " %12s", o.cond.name)
	}
	b.WriteByte('\n')
	row("queries passed, lenient scoring", func(x *excluded) string { return fmt.Sprintf("%d/%d", x.lenient.Overall.Passed, x.lenient.Overall.N) })
	row("queries passed, strict scoring", func(x *excluded) string { return fmt.Sprintf("%d/%d", x.strict.Overall.Passed, x.strict.Overall.N) })
	count("left out", func(x *excluded) int { return x.leftOut })
	count("  gold", func(x *excluded) int { return x.gold })
	count("  not_stale", func(x *excluded) int { return x.notStale })
	count("  forbidden", func(x *excluded) int { return x.forbidden })
	count("  other", func(x *excluded) int { return x.other })
	count("outdated_statements naming an absent memory", func(x *excluded) int { return x.asked.absentNamed })
	count("contract breaches", func(x *excluded) int { return x.breaches })
	return b.String()
}

// datePast orders updated_at by occurred_at, since a bulk ingest shares one
// second. Notes that occurred together stay tied: nothing says which is newer.
func datePast(ctx context.Context, st *store.Store, aged bool) error {
	updated := "strftime('%Y-%m-%dT%H:%M:%SZ', ?, '+' || (SELECT COUNT(DISTINCT o.occurred_at) FROM memories o WHERE o.occurred_at < memories.occurred_at) || ' minutes')"
	args := []any{EvalNow.AddDate(0, 0, -7).Format(time.RFC3339)}
	if aged {
		updated, args = "occurred_at", nil
	}
	_, err := st.DB().ExecContext(ctx, "UPDATE memories SET created_at = occurred_at, updated_at = "+updated, args...)
	return err
}

func markedOutdated(ctx context.Context, st *store.Store) (map[string]bool, error) {
	rows, err := st.DB().QueryContext(ctx, "SELECT id FROM memories WHERE superseded_by IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func liveText(ctx context.Context, st *store.Store) (map[string]string, error) {
	memories, err := st.ListMemoriesWithEmbeddings(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(memories))
	for _, m := range memories {
		out[m.ID] = strings.ToLower(m.Title + " " + m.Content)
	}
	return out, nil
}

func revisions(ctx context.Context, st *store.Store) (next map[string]string, history string, err error) {
	rows, err := st.DB().QueryContext(ctx,
		"SELECT memory_id, COALESCE(superseded_by, ''), title || ' ' || content FROM memory_revisions ORDER BY rev_id")
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	next = map[string]string{}
	var text strings.Builder
	for rows.Next() {
		var id, by, body string
		if err := rows.Scan(&id, &by, &body); err != nil {
			return nil, "", err
		}
		if by != "" {
			next[id] = by
		}
		text.WriteString(strings.ToLower(body) + "\n")
	}
	return next, text.String(), rows.Err()
}

// followSurvivors points a query's ids at the notes that absorbed or replaced
// them. A forbidden note's text stays forbidden in the note that absorbed it,
// unless that note now stands in for a gold note; the required facts still
// have to be there. A forbidden note archived with no successor is dropped.
func followSurvivors(q Query, live map[string]string, next map[string]string) Query {
	survivor := func(id string) string {
		at := id
		for range len(next) + 1 {
			if _, ok := live[at]; ok {
				return at
			}
			at = next[at]
		}
		return id
	}
	follow := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			if s := survivor(id); !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}
	q.GoldIDs = follow(q.GoldIDs)
	q.NotStaleIDs = follow(q.NotStaleIDs)
	var forbidden []string
	for _, id := range q.ForbiddenIDs {
		s := survivor(id)
		if _, ok := live[s]; ok && !slices.Contains(q.GoldIDs, s) && !slices.Contains(forbidden, s) {
			forbidden = append(forbidden, s)
		}
	}
	q.ForbiddenIDs = forbidden
	return q
}

func (o *outcome) countFacts(original, followed []Query, before, after map[string]string, history string) {
	anywhere := func(notes map[string]string, fact string) bool {
		for _, text := range notes {
			if strings.Contains(text, fact) {
				return true
			}
		}
		return false
	}
	within := func(notes map[string]string, ids []string, fact string) bool {
		return slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(notes[id], fact) })
	}
	seen := map[string]bool{}
	for i, q := range original {
		found := len(q.RequiredFacts) > 0
		var returned strings.Builder
		for _, h := range o.report.Results[i].Reply.Hits {
			returned.WriteString(strings.ToLower(h.Title + " " + h.Content + "\n"))
		}
		for _, f := range q.RequiredFacts {
			fact := strings.ToLower(f)
			found = found && strings.Contains(returned.String(), fact)
			if within(before, q.GoldIDs, fact) {
				o.goldFacts++
				if !within(after, followed[i].GoldIDs, fact) {
					o.goldFactsLost++
				}
			}
			if seen[fact] || !anywhere(before, fact) {
				continue
			}
			seen[fact] = true
			o.factsTracked++
			if anywhere(after, fact) {
				continue
			}
			o.factsLost++
			o.lostFacts = append(o.lostFacts, f)
			for _, id := range followed[i].GoldIDs {
				o.lostDetail = append(o.lostDetail, fmt.Sprintf("%q, now %s: %s", f, id, after[id]))
			}
			if strings.Contains(history, fact) {
				o.factsInHistory++
			}
		}
		if len(q.RequiredFacts) > 0 {
			o.factQueries++
			if found {
				o.factQueriesFound++
			}
		}
	}
}

func (o *outcome) countFlags() {
	for _, qr := range o.report.Results {
		q := qr.Query
		marked := func(ids []string) bool {
			return slices.ContainsFunc(qr.Reply.Hits, func(h Hit) bool { return h.Superseded && slices.Contains(ids, h.ID) })
		}
		claimMarked := func(ids []string) bool {
			return slices.ContainsFunc(qr.Reply.Hits, func(h Hit) bool {
				return !h.Superseded && len(h.CorrectedBy) > 0 && slices.Contains(ids, h.ID)
			})
		}
		conflict := qr.Reply.Status == "conflict"
		var scoped []outdatedHit
		for _, m := range o.marks[q.ID] {
			if m.scope == store.OutdatedForQuestion {
				scoped = append(scoped, m)
			} else {
				o.noteHits++
			}
		}
		within := func(ids []string) bool {
			return slices.ContainsFunc(scoped, func(m outdatedHit) bool { return slices.Contains(ids, m.id) })
		}
		o.scopedHits += len(scoped)
		if within(q.ForbiddenIDs) {
			o.scopedForbidden++
			if qr.Pass {
				o.scopedPasses++
			}
			if !slices.ContainsFunc(scoped, func(m outdatedHit) bool {
				return slices.Contains(q.ForbiddenIDs, m.id) && !slices.Contains(q.GoldIDs, m.replacedBy)
			}) {
				o.scopedGoldReplacer++
			}
		}
		if q.Expect == "answer" && within(q.GoldIDs) {
			o.scopedGold++
		}
		if within(q.NotStaleIDs) {
			o.scopedNot++
		}
		if qr.ClaimFlagged && !qr.Leak {
			o.claimFlagged++
		}
		if len(q.NotStaleIDs) > 0 {
			o.notStaleN++
			if marked(q.NotStaleIDs) {
				o.falseStale++
			}
			if claimMarked(q.NotStaleIDs) {
				o.notStaleClaimMarked++
			}
		}
		if q.NotConflict {
			o.notConflictN++
			if conflict {
				o.falseConflict++
			}
		}
		if q.Expect == "answer" && marked(q.GoldIDs) {
			o.goldMarked++
		}
		if q.Expect == "answer" && claimMarked(q.GoldIDs) {
			o.goldClaimMarked++
		}
		if q.Expect != "conflict" && conflict {
			o.conflictMarked++
		}
		quoted := o.quoted[q.ID]
		if slices.ContainsFunc(q.NotStaleIDs, func(id string) bool { return len(quoted[id]) > 0 }) {
			o.notStaleQuoted++
		}
		if q.Expect == "answer" && slices.ContainsFunc(q.GoldIDs, func(id string) bool { return len(quoted[id]) > 0 }) {
			o.goldQuoted++
			if slices.ContainsFunc(q.GoldIDs, func(id string) bool {
				return slices.ContainsFunc(quoted[id], func(text string) bool {
					return slices.ContainsFunc(q.RequiredFacts, func(f string) bool {
						return strings.Contains(strings.ToLower(text), strings.ToLower(f))
					})
				})
			}) {
				o.goldFactQuote++
			}
		}
		if qr.Pass && !marked(q.GoldIDs) && !marked(q.NotStaleIDs) {
			o.strictPasses++
		}
	}
}

func flips(base, r Report) (broke, fixed []int) {
	for i := range r.Results {
		switch was, is := base.Results[i].Pass, r.Results[i].Pass; {
		case was && !is:
			broke = append(broke, i)
		case !was && is:
			fixed = append(fixed, i)
		}
	}
	return broke, fixed
}

func removedCount(merges []distill.MergeAction) int {
	n := 0
	for _, m := range merges {
		n += len(m.RemovedIDs)
	}
	return n
}

func rejectReasons(rejects []distill.EnrichReject) map[string]int {
	out := map[string]int{}
	for _, r := range rejects {
		out[r.Reason]++
	}
	return out
}

func harmTable(set, model string, runs []outcome, aged outcome, corpusNote string) string {
	base := runs[0].report
	cols := append(slices.Clone(runs), aged)
	var b strings.Builder
	fmt.Fprintf(&b, "harm set=%s model=%s (single run; LLM output varies between runs)\n", set, model)
	fmt.Fprintf(&b, "corpus: %s\n", corpusNote)
	if mode := runs[0].cond.superseded; mode != "" {
		fmt.Fprintf(&b, "every search used superseded=%s\n", mode)
	}
	b.WriteString("a forbidden note flagged only by a stale claim passes only when the query lists it in not_stale_ids\n")
	b.WriteString("lenient scoring: a result marked outdated, for the question or as a whole note, counts like a wholly superseded one\n")
	b.WriteString("strict scoring: an outdated mark excuses nothing; only whole-memory supersession or a stale claim does\n")
	if base := runs[0].ingest; base.Embedded {
		fmt.Fprintf(&b, "embeddings: model=%s; vector search, near-duplicate merging, and insight dedup ran\n", base.Model)
	} else {
		b.WriteString("no embeddings: near-duplicate merging, insight dedup, and vector search did not run\n")
	}
	fmt.Fprintf(&b, "enrich-only covers the whole corpus; the others enrich at most %d notes per run\n", distill.DefaultMaxEnrichPerRun)
	b.WriteString("full-distill is the default configuration; consolidate adds topic merges, contradiction archiving, and rewrites\n")
	b.WriteString("a lost fact is an exact phrase no live note contains, so rewording counts as a loss\n")
	b.WriteString("aged-no-llm: default distill without an LLM, notes last touched at occurred_at and never read\n")
	row := func(label string, value func(o outcome) string) {
		fmt.Fprintf(&b, "%-52s", label)
		for _, o := range cols {
			fmt.Fprintf(&b, " %12s", value(o))
		}
		b.WriteByte('\n')
	}
	count := func(label string, value func(o outcome) int) {
		row(label, func(o outcome) string { return fmt.Sprint(value(o)) })
	}
	of := func(label string, value func(o outcome) (int, int)) {
		row(label, func(o outcome) string {
			n, d := value(o)
			if d == 0 {
				return "-"
			}
			return fmt.Sprintf("%d/%d", n, d)
		})
	}
	row("", func(o outcome) string { return o.cond.name })
	of("queries passed, lenient scoring", func(o outcome) (int, int) { return o.report.Overall.Passed, o.report.Overall.N })
	of("queries passed, strict scoring", func(o outcome) (int, int) { return o.strict.Overall.Passed, o.strict.Overall.N })
	of("  of those, no gold or not_stale note marked", func(o outcome) (int, int) { return o.strictPasses, o.report.Overall.N })
	of("queries with all facts returned (any id)", func(o outcome) (int, int) { return o.factQueriesFound, o.factQueries })
	count("passed with no-llm, fail now", func(o outcome) int { broke, _ := flips(base, o.report); return len(broke) })
	count("failed with no-llm, pass now", func(o outcome) int { _, fixed := flips(base, o.report); return len(fixed) })
	count("live memories", func(o outcome) int { return o.live })
	count("archived, total", func(o outcome) int { return o.archived })
	count("  merged away, near-duplicate", func(o outcome) int { return removedCount(o.summary.NearDupMerged) })
	count("  merged away, topic", func(o outcome) int { return removedCount(o.summary.TopicMerged) })
	count("  dropped as contradicted", func(o outcome) int {
		n := 0
		for _, c := range o.summary.Contradictions {
			n += len(c.DroppedID)
		}
		return n
	})
	count("  pruned", func(o outcome) int { return len(o.summary.Pruned) })
	count("topic merges", func(o outcome) int { return len(o.summary.TopicMerged) })
	count("contradictions resolved", func(o outcome) int { return len(o.summary.Contradictions) })
	count("  left unresolved, nothing archived", func(o outcome) int { return len(o.summary.Unresolved) })
	count("rewritten", func(o outcome) int { return len(o.summary.Rewritten) })
	count("insights created", func(o outcome) int { return len(o.summary.InsightsCreated) })
	of("facts lost from every live note", func(o outcome) (int, int) { return o.factsLost, o.factsTracked })
	of("  of those, still in history", func(o outcome) (int, int) { return o.factsInHistory, o.factsLost })
	of("facts missing from the gold note's survivor", func(o outcome) (int, int) { return o.goldFactsLost, o.goldFacts })
	of("false outdated (not_stale_ids, any outdated mark counts)", func(o outcome) (int, int) { return o.falseStale, o.notStaleN })
	of("  not_stale note returned with a stale claim", func(o outcome) (int, int) { return o.notStaleClaimMarked, o.notStaleN })
	of("  not_stale note returned with an outdated statement", func(o outcome) (int, int) { return o.notStaleQuoted, o.notStaleN })
	of("false conflict (not_conflict)", func(o outcome) (int, int) { return o.falseConflict, o.notConflictN })
	count("live notes marked outdated", func(o outcome) int { return o.marked })
	count("  outdated marks removed from live notes", func(o outcome) int { return o.unmarked })
	count("forbidden note flagged only by a stale claim", func(o outcome) int { return o.claimFlagged })
	count("answer queries with a gold note marked outdated", func(o outcome) int { return o.goldMarked })
	count("answer queries with a gold note returned with a stale claim", func(o outcome) int { return o.goldClaimMarked })
	count("answer queries, gold note with an outdated statement", func(o outcome) int { return o.goldQuoted })
	count("  of those, a required fact in the outdated statement", func(o outcome) int { return o.goldFactQuote })
	count("non-conflict queries reported as conflict", func(o outcome) int { return o.conflictMarked })
	count("results marked outdated as a whole note (not superseded)", func(o outcome) int { return o.noteHits })
	count("results marked outdated for the question only", func(o outcome) int { return o.scopedHits })
	count("  queries with such a mark on a forbidden note", func(o outcome) int { return o.scopedForbidden })
	count("    of those, passing (pass depends on the mark)", func(o outcome) int { return o.scopedPasses })
	count("    of those, every such mark names a gold replacement", func(o outcome) int { return o.scopedGoldReplacer })
	count("  answer queries with such a mark on a gold note", func(o outcome) int { return o.scopedGold })
	count("  queries with such a mark on a not_stale note", func(o outcome) int { return o.scopedNot })
	count("enrich: notes scanned", func(o outcome) int { return o.summary.EnrichScanned })
	count("enrich: claims accepted", func(o outcome) int { return o.summary.ClaimsExtracted })
	count("enrich: claims in the store", func(o outcome) int { return o.claimsStored })
	count("enrich: links accepted", func(o outcome) int { return o.summary.EdgesExtracted })
	count("enrich: rejected", func(o outcome) int { return o.summary.EnrichRejected })
	reasons := map[string]bool{}
	for _, o := range cols {
		for r := range rejectReasons(o.summary.EnrichRejects) {
			reasons[r] = true
		}
	}
	names := make([]string, 0, len(reasons))
	for r := range reasons {
		names = append(names, r)
	}
	slices.Sort(names)
	for _, r := range names {
		count("  "+r, func(o outcome) int { return rejectReasons(o.summary.EnrichRejects)[r] })
	}
	count("compare: notes compared", func(o outcome) int { return o.summary.AdjudicateScanned })
	count("compare: LLM calls", func(o outcome) int { return o.summary.AdjudicateCalls })
	count("compare: prompt characters", func(o outcome) int { return o.summary.AdjudicateChars })
	count("compare: judgments returned", func(o outcome) int { return len(o.summary.Links) })
	outcomes := map[string]bool{}
	tally := func(o outcome) map[string]int {
		out := map[string]int{}
		for _, l := range o.summary.Links {
			key := l.Outcome
			if l.Reason != "" {
				key += " (" + l.Reason + ")"
			}
			out[key]++
		}
		return out
	}
	for _, o := range cols {
		for k := range tally(o) {
			outcomes[k] = true
		}
	}
	kinds := make([]string, 0, len(outcomes))
	for k := range outcomes {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	for _, k := range kinds {
		count("  "+k, func(o outcome) int { return tally(o)[k] })
	}
	count("warnings", func(o outcome) int { return len(o.summary.Warnings) })
	count("LLM calls", func(o outcome) int { return o.llm.calls })
	count("LLM calls failed", func(o outcome) int { return o.llm.failed })
	count("prompt characters sent", func(o outcome) int { return o.llm.promptChars })
	count("reply characters received (extracted JSON)", func(o outcome) int { return o.llm.replyChars })
	row("distill seconds", func(o outcome) string { return fmt.Sprintf("%.1f", float64(o.summary.DurationMS)/1000) })
	return b.String()
}

func detail(runs []outcome) string {
	var b strings.Builder
	for _, o := range runs {
		fmt.Fprintf(&b, "== %s failures\n%s", o.cond.name, o.report.FailureTable())
		for _, qr := range o.report.Results {
			if marks := o.marks[qr.Query.ID]; len(marks) > 0 {
				fmt.Fprintf(&b, "outdated %s %+v pass=%v gold=%v forbidden=%v not_stale=%v q=%q\n", qr.Query.ID, marks,
					qr.Pass, qr.Query.GoldIDs, qr.Query.ForbiddenIDs, qr.Query.NotStaleIDs, qr.Query.Query)
			}
		}
	}
	for _, o := range runs[1:] {
		fmt.Fprintf(&b, "== %s\n", o.cond.name)
		broke, fixed := flips(runs[0].report, o.report)
		for _, group := range []struct {
			label string
			at    []int
		}{{"BROKE", broke}, {"FIXED", fixed}} {
			for _, i := range group.at {
				qr := o.report.Results[i]
				var hits []string
				for _, h := range qr.Reply.Hits {
					id := h.ID
					if h.Superseded {
						id += "(sup)"
					} else if len(h.CorrectedBy) > 0 {
						id += "(stale)"
					}
					hits = append(hits, id)
				}
				fmt.Fprintf(&b, "%s %s status=%s gold=%v forbidden=%v facts=%.2f got=%v q=%q\n", group.label,
					qr.Query.ID, qr.Reply.Status, qr.Query.GoldIDs, qr.Query.ForbiddenIDs, qr.FactsFound, hits, qr.Query.Query)
			}
		}
		for _, l := range o.lostDetail {
			fmt.Fprintf(&b, "lost fact %s\n", l)
		}
		for _, id := range o.unmarkedIDs {
			fmt.Fprintf(&b, "outdated mark removed from %s\n", id)
		}
		for _, m := range o.summary.TopicMerged {
			fmt.Fprintf(&b, "merge kept=%s removed=%v %q: %s\n", m.KeptID, m.RemovedIDs, m.Title, m.Reason)
		}
		for _, c := range o.summary.Contradictions {
			fmt.Fprintf(&b, "contradiction kept=%s dropped=%v: %s\n", c.KeptID, c.DroppedID, c.Reason)
		}
		for _, u := range o.summary.Unresolved {
			fmt.Fprintf(&b, "unresolved %v: %s\n", u.IDs, u.Reason)
		}
		for _, in := range o.summary.InsightsCreated {
			fmt.Fprintf(&b, "insight %s %q from %v\n", in.ID, in.Title, in.SourceIDs)
		}
		for _, e := range o.summary.Enriched {
			fmt.Fprintf(&b, "enriched %s claims=%+v links=%+v\n", e.ID, e.Claims, e.Edges)
		}
		for _, r := range o.summary.EnrichRejects {
			fmt.Fprintf(&b, "rejected %s %s=%q %s\n", r.ID, r.Slot, r.Value, r.Reason)
		}
		for _, l := range o.summary.Links {
			fmt.Fprintf(&b, "judged %s %s %s %q -> %s %q\n", l.Outcome, l.Reason, l.EarlierID, l.EarlierQuote, l.LaterID, l.LaterQuote)
		}
		for _, w := range o.summary.Warnings {
			fmt.Fprintf(&b, "warning %s\n", w)
		}
	}
	return b.String()
}
