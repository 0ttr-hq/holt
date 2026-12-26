package eval

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/0ttr-hq/holt/internal/distill"
	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/store"
)

const embedTimeout = 30 * time.Second

type embedConfig struct {
	embedder embed.Embedder
	model    string
}

var (
	probeMu    sync.Mutex
	probeCache = map[string]error{}
)

func embedderFromEnv(ctx context.Context) (*embedConfig, error) {
	raw := strings.TrimSpace(os.Getenv("HOLT_EVAL_EMBED_URL"))
	if raw == "" {
		return nil, nil
	}
	model := strings.TrimSpace(os.Getenv("HOLT_EVAL_EMBED_MODEL"))
	if model == "" {
		model = embed.DefaultEmbedModel
	}
	endpoint := distill.EmbedEndpointFromURL(raw)
	emb := embed.NewOllamaEmbedder(endpoint, model, embedTimeout)
	key := endpoint + "\x00" + model
	probeMu.Lock()
	defer probeMu.Unlock()
	err, probed := probeCache[key]
	if !probed {
		vec, perr := emb.Embed(ctx, "holt eval embedding probe")
		if perr == nil && len(vec) == 0 {
			perr = fmt.Errorf("no vector returned")
		}
		err = perr
		probeCache[key] = err
	}
	if err != nil {
		return nil, fmt.Errorf("HOLT_EVAL_EMBED_URL is set but %s with model %s is not usable: %w", endpoint, model, err)
	}
	return &embedConfig{embedder: emb, model: model}, nil
}

// IngestInfo describes how a store was built and which search modes it served.
type IngestInfo struct {
	Embedded bool
	Model    string
	Total    int
	Merged   [][2]string
	Modes    map[string]int
}

// Header renders the embedding state; it is empty when embeddings are off.
// Merged ids are listed only when detail is set.
func (i IngestInfo) Header(detail bool) string {
	if !i.Embedded {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "embeddings: on model=%s\n", i.Model)
	var modes []string
	for m := range i.Modes {
		modes = append(modes, m)
	}
	slices.Sort(modes)
	b.WriteString("search mode:")
	for _, m := range modes {
		fmt.Fprintf(&b, " %s=%d", m, i.Modes[m])
	}
	if len(modes) == 0 {
		b.WriteString(" none")
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "ingest: %d corpus memories written with explicit ids, %d merged at ingest\n", i.Total, len(i.Merged))
	if detail {
		for _, m := range i.Merged {
			fmt.Fprintf(&b, "  merged %s into %s\n", m[0], m[1])
		}
	}
	return b.String()
}

// EvalNow is the fixed clock used for every evaluation query.
var EvalNow = time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

type storeEngine struct {
	st     *store.Store
	toID   map[string]string
	toRaw  map[string]string
	info   IngestInfo
	merged map[string]string
	marks  map[string][]outdatedHit
	quoted map[string]map[string][]string
	mu     sync.Mutex
}

type outdatedHit struct{ id, scope, replacedBy string }

// Info reports the ingest outcome and the search modes seen so far.
func (e *storeEngine) Info() IngestInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	info := e.info
	info.Modes = map[string]int{}
	for k, v := range e.info.Modes {
		info.Modes[k] = v
	}
	return info
}

// resolve points a query's ids at the surviving memory of any corpus memory
// that merged into another during ingest.
func (e *storeEngine) resolve(q Query) Query {
	if len(e.merged) == 0 {
		return q
	}
	follow := func(ids []string) []string {
		var out []string
		for _, id := range ids {
			if s, ok := e.merged[id]; ok {
				id = s
			}
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		return out
	}
	q.GoldIDs = follow(q.GoldIDs)
	q.NotStaleIDs = follow(q.NotStaleIDs)
	q.ForbiddenIDs = slices.DeleteFunc(follow(q.ForbiddenIDs), func(id string) bool { return slices.Contains(q.GoldIDs, id) })
	return q
}

// OpenEngine ingests the corpus into an in-memory store in file order.
func OpenEngine(ctx context.Context, corpus []Memory) (Engine, error) {
	e, err := ingest(ctx, corpus)
	if err != nil {
		return nil, err
	}
	return e, nil
}

// RunOn ingests the given corpus into a fresh engine and scores the queries.
func RunOn(ctx context.Context, set string, corpus []Memory, qs []Query, cfg Config) (Report, error) {
	rep, _, err := RunOnInfo(ctx, set, corpus, qs, cfg)
	return rep, err
}

// RunOnInfo is RunOn that also returns how the store was built and searched.
func RunOnInfo(ctx context.Context, set string, corpus []Memory, qs []Query, cfg Config) (Report, IngestInfo, error) {
	rep, _, info, err := RunOnScored(ctx, set, corpus, qs, cfg)
	return rep, info, err
}

// RunOnScored is RunOnInfo that also returns the same replies scored strictly:
// an outdated mark on a forbidden result does not excuse it.
func RunOnScored(ctx context.Context, set string, corpus []Memory, qs []Query, cfg Config) (lenient, strict Report, info IngestInfo, err error) {
	eng, err := OpenEngine(ctx, corpus)
	if err != nil {
		return Report{}, Report{}, IngestInfo{}, err
	}
	defer eng.Close()
	e := eng.(*storeEngine)
	resolved := make([]Query, len(qs))
	for i, q := range qs {
		resolved[i] = e.resolve(q)
	}
	rep, err := RunWith(ctx, eng, set, resolved, cfg)
	if err != nil {
		return Report{}, Report{}, IngestInfo{}, err
	}
	return rep, e.strict(rep), e.Info(), nil
}

func (e *storeEngine) strict(r Report) Report {
	e.mu.Lock()
	defer e.mu.Unlock()
	results := make([]QueryResult, len(r.Results))
	for i, qr := range r.Results {
		rep := qr.Reply
		rep.Hits = slices.Clone(rep.Hits)
		for j, h := range rep.Hits {
			if slices.ContainsFunc(e.marks[qr.Query.ID], func(m outdatedHit) bool { return m.id == h.ID }) {
				rep.Hits[j].Superseded = false
			}
		}
		results[i] = Score(qr.Query, rep)
	}
	return Aggregate(r.Set, r.Config, results)
}

// ScoringTables renders a run under both scorings, lenient first.
func ScoringTables(lenient, strict Report) string {
	return "scoring=lenient: a forbidden result marked outdated, for the question or as a whole note, does not leak\n" +
		lenient.Table() +
		"scoring=strict: an outdated mark excuses nothing; only whole-memory supersession or a stale claim does\n" +
		strict.Table()
}

func ingest(ctx context.Context, corpus []Memory) (*storeEngine, error) {
	emb, err := embedderFromEnv(ctx)
	if err != nil {
		return nil, err
	}
	var embedder embed.Embedder
	if emb != nil {
		embedder = emb.embedder
	}
	st, err := store.Open(":memory:", embedder)
	if err != nil {
		return nil, err
	}
	e := &storeEngine{st: st, toID: map[string]string{}, toRaw: map[string]string{}, merged: map[string]string{}}
	e.info = IngestInfo{Embedded: emb != nil, Total: len(corpus), Modes: map[string]int{}}
	if emb != nil {
		e.info.Model = emb.model
	}
	for _, m := range corpus {
		occ := m.OccurredAt
		in := store.UpsertInput{
			ID:        m.ID,
			Bucket:    m.Bucket,
			Scope:     m.Scope,
			Title:     m.Title,
			Content:   m.Content,
			Tags:      m.Tags,
			Authority: m.Authority,
		}
		if occ != "" {
			in.OccurredAt = &occ
		}
		res, _, err := st.UpsertMemory(ctx, in)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("ingest %s: %w", m.ID, err)
		}
		e.toID[m.ID] = res.ID
		if first, ok := e.toRaw[res.ID]; ok && first != m.ID {
			e.merged[m.ID] = first
			e.info.Merged = append(e.info.Merged, [2]string{m.ID, first})
			continue
		}
		e.toRaw[res.ID] = m.ID
	}
	if err := pinStamps(ctx, st); err != nil {
		st.Close()
		return nil, err
	}
	if emb != nil {
		var embedded int
		if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM memories WHERE embedding_json IS NOT NULL").Scan(&embedded); err != nil {
			st.Close()
			return nil, err
		}
		if want := len(corpus) - len(e.info.Merged); embedded != want {
			st.Close()
			return nil, fmt.Errorf("embeddings requested but only %d of %d ingested memories were embedded", embedded, want)
		}
	}
	return e, nil
}

// Write times break ranking ties, so unpinned they make scores depend on ingest speed.
func pinStamps(ctx context.Context, st *store.Store) error {
	at := EvalNow.AddDate(0, 0, -7).Format(time.RFC3339)
	if _, err := st.DB().ExecContext(ctx, "UPDATE memories SET created_at = ?, updated_at = ?", at, at); err != nil {
		return err
	}
	_, err := st.DB().ExecContext(ctx, "UPDATE access_log SET accessed_at = ?", at)
	return err
}

func (e *storeEngine) Close() error { return e.st.Close() }

func (e *storeEngine) Search(ctx context.Context, q Query, cfg Config) (Reply, error) {
	resp, err := e.st.Search(ctx, store.SearchParams{
		Query:      q.Query,
		Limit:      5,
		NoTrack:    true,
		MaxTokens:  q.MaxTokens,
		Superseded: cfg.Superseded,
		Abstain:    cfg.Abstain,
		Now:        func() time.Time { return EvalNow },
	})
	if err != nil {
		return Reply{}, err
	}
	e.mu.Lock()
	e.info.Modes[resp.Mode]++
	delete(e.marks, q.ID)
	delete(e.quoted, q.ID)
	e.mu.Unlock()
	rep := Reply{Status: resp.Status, Tokens: resp.EstimatedTokens}
	for _, r := range resp.Results {
		id := e.toRaw[r.ID]
		if id == "" {
			id = r.ID
		}
		hit := Hit{ID: id, Title: r.Title, Content: r.Content, Superseded: r.Superseded || r.Outdated != ""}
		e.mu.Lock()
		if r.Outdated != "" && !r.Superseded {
			if e.marks == nil {
				e.marks = map[string][]outdatedHit{}
			}
			by := e.toRaw[r.ReplacedBy]
			if by == "" {
				by = r.ReplacedBy
			}
			e.marks[q.ID] = append(e.marks[q.ID], outdatedHit{id: id, scope: r.Outdated, replacedBy: by})
		}
		for _, s := range r.OutdatedStatements {
			if e.quoted == nil {
				e.quoted = map[string]map[string][]string{}
			}
			if e.quoted[q.ID] == nil {
				e.quoted[q.ID] = map[string][]string{}
			}
			e.quoted[q.ID][id] = append(e.quoted[q.ID][id], s.Text)
		}
		e.mu.Unlock()
		for _, c := range r.StaleClaims {
			by := e.toRaw[c.SupersededBy]
			if by == "" {
				by = c.SupersededBy
			}
			if !slices.Contains(hit.CorrectedBy, by) {
				hit.CorrectedBy = append(hit.CorrectedBy, by)
			}
		}
		rep.Hits = append(rep.Hits, hit)
	}
	return rep, nil
}
