package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/extract"
	"github.com/0ttr-hq/holt/internal/fusion"
	"github.com/0ttr-hq/holt/internal/vector"
)

const (
	rrfK                = 60
	salienceFloor       = 0.25
	graphSeedCount      = 3
	graphSeedWeight     = 0.35
	graphHopWeight      = 0.3
	minSharedDegree     = 2
	maxSharedDegree     = 6
	activationLogRows   = 50
	minActivationDays   = 1.0 / 1440
	maxQueryEntityNames = 200
	idChunkSize         = 500
)

const (
	supersededDemote  = "demote"
	supersededExclude = "exclude"
	supersededInclude = "include"
)

type rankRequest struct {
	query, bucket, scope, tag string
	ftsLimit, offset, limit   int
	superseded                string
	inPlace                   bool
	detectWeak                bool
	dropWeak                  bool
	now                       time.Time
	queryVec                  []float64
}

type rankOutcome struct {
	mode        string
	total       int
	page        []scoredMemory
	arms        []string
	missingTerm string
	superseded  map[string]supersession
	displaced   []string
}

// supersession is the stored link from a superseded memory. When the link comes
// from claims rather than the caller, a newer memory may since have taken over.
type supersession struct {
	by       string
	byCaller bool
}

type candidate struct {
	id, updatedAt string
	demoted       bool
	score, tie    float64
}

type searchDB interface {
	queryer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// searchQueries lets tests see the statements a ranked search runs.
var searchQueries = func(db *sql.DB) searchDB { return db }

type ranker struct {
	db         searchDB
	req        rankRequest
	whereSQL   string
	whereArgs  []any
	expiryNow  string
	fts        map[string]float64
	vec        map[string]float64
	updatedAt  map[string]string
	memories   map[string]Memory
	superseded map[string]supersession
	displaced  []string
}

// embedQuery returns the query vector, or nil when no embedder is available.
// It must be called before taking the store lock.
func (s *Store) embedQuery(ctx context.Context, query string) ([]float64, error) {
	if s.embedder == nil {
		return nil, nil
	}
	vec, err := s.embedder.Embed(ctx, query)
	if err != nil || len(vec) == 0 {
		return nil, nil
	}
	if vector.Norm(vec) > 0 {
		if err := s.ensureVectorCache(ctx); err != nil {
			return nil, err
		}
	}
	return vec, nil
}

func (s *Store) rankLocked(ctx context.Context, req rankRequest) (rankOutcome, error) {
	whereSQL, whereArgs := buildWhereClause(req.bucket, req.scope)
	r := &ranker{
		db: searchQueries(s.db), req: req, whereSQL: whereSQL, whereArgs: whereArgs, expiryNow: UTCNowISO(),
		fts: make(map[string]float64), vec: make(map[string]float64),
		updatedAt: make(map[string]string), memories: make(map[string]Memory),
	}
	out := rankOutcome{mode: "fts5_only"}
	if len(req.queryVec) > 0 {
		out.mode = "hybrid"
	}

	if req.detectWeak {
		term, err := r.missingTerm(ctx)
		if err != nil {
			return rankOutcome{}, err
		}
		if term != "" {
			out.missingTerm = term
			if req.dropWeak {
				return out, nil
			}
		}
	}

	superseded, err := r.loadSuperseded(ctx)
	if err != nil {
		return rankOutcome{}, err
	}
	r.superseded = superseded
	out.superseded = superseded

	ftsArm, err := r.ftsArm(ctx)
	if err != nil {
		return rankOutcome{}, err
	}
	vectorArm := r.vectorArm(s.vecCache)
	graphArm, err := r.graphArm(ctx, ftsArm, vectorArm)
	if err != nil {
		return rankOutcome{}, err
	}
	temporalArm, err := r.temporalArm(ctx)
	if err != nil {
		return rankOutcome{}, err
	}
	salienceArm, err := r.salienceArm(ctx)
	if err != nil {
		return rankOutcome{}, err
	}

	var lists [][]string
	for _, arm := range []struct {
		name string
		ids  []string
	}{
		{"fts", ftsArm}, {"vector", vectorArm}, {"graph", graphArm},
		{"temporal", temporalArm}, {"salience", salienceArm},
	} {
		if len(arm.ids) > 0 {
			out.arms = append(out.arms, arm.name)
			lists = append(lists, arm.ids)
		}
	}

	candidates, err := r.fuse(ctx, lists)
	if err != nil {
		return rankOutcome{}, err
	}
	out.total = len(candidates)
	out.displaced = r.displaced
	window := sliceWindow(candidates, req.offset, req.limit)
	if len(window) == 0 {
		return out, nil
	}
	ids := make([]string, len(window))
	for i, c := range window {
		ids[i] = c.id
	}
	if err := r.loadMemories(ctx, ids); err != nil {
		return rankOutcome{}, err
	}
	scale := float64(rrfK+1) / float64(len(lists))
	for _, c := range window {
		m, ok := r.memories[c.id]
		if !ok {
			continue
		}
		out.page = append(out.page, scoredMemory{
			memory: m, combined: c.score * scale, ftsScore: r.fts[c.id], vectorScore: r.vec[c.id],
		})
	}
	return out, nil
}

func (r *ranker) filter() string { return r.whereSQL + expiryFilter() }

func (r *ranker) args(before ...any) []any {
	return append(append(append([]any{}, before...), r.whereArgs...), r.expiryNow)
}

func quotePhrase(term string) string {
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
}

// missingTerm returns the first distinctive query term that no memory in scope
// contains. Dates that only express a time range are not looked up.
func (r *ranker) missingTerm(ctx context.Context) (string, error) {
	_, hasWindow := extract.TemporalWindow(r.req.query, r.req.now)
	for _, term := range extract.DistinctiveTerms(r.req.query) {
		if hasWindow {
			if _, isDate := extract.TemporalWindow(term, r.req.now); isDate || strings.Trim(term, "0123456789") == "" {
				continue
			}
		}
		ids, err := queryIDs(ctx, r.db, `SELECT m.id FROM memories_fts
			JOIN memories m ON m.id = memories_fts.memory_id
			WHERE memories_fts MATCH ?`+r.filter()+` LIMIT 1`, r.args(quotePhrase(term))...)
		if err != nil {
			return "", fmt.Errorf("probe query term: %w", err)
		}
		if len(ids) == 0 {
			return term, nil
		}
	}
	return "", nil
}

func (r *ranker) loadSuperseded(ctx context.Context) (map[string]supersession, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT m.id, m.superseded_by, EXISTS (SELECT 1 FROM causal_edges e
			WHERE e.src_memory_id = m.superseded_by AND e.dst_memory_id = m.id
			AND e.relation = 'supersedes' AND e.key = ?)
		FROM memories m
		JOIN memories w ON w.id = m.superseded_by AND w.bucket = m.bucket AND w.scope = m.scope AND (w.expires_at IS NULL OR w.expires_at > ?)
		WHERE m.superseded_by IS NOT NULL`+r.filter(), r.args(callerEdgeKey, r.expiryNow)...)
	if err != nil {
		return nil, fmt.Errorf("query superseded memories: %w", err)
	}
	defer rows.Close()
	out := make(map[string]supersession)
	for rows.Next() {
		var (
			id string
			s  supersession
		)
		if err := rows.Scan(&id, &s.by, &s.byCaller); err != nil {
			return nil, fmt.Errorf("scan superseded memory: %w", err)
		}
		out[id] = s
	}
	return out, rows.Err()
}

func (r *ranker) ftsArm(ctx context.Context) ([]string, error) {
	match := BuildFTSQuery(r.req.query)
	if match == "" {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, `SELECT `+memoryColumns+`, bm25(memories_fts) AS bm25_rank
		FROM memories_fts
		JOIN memories m ON m.id = memories_fts.memory_id
		WHERE memories_fts MATCH ?`+r.filter()+`
		ORDER BY bm25_rank ASC, m.updated_at DESC, m.id ASC
		LIMIT ?`, append(r.args(match), r.req.ftsLimit)...)
	if err != nil {
		return nil, fmt.Errorf("query fts5: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var rank float64
		m, err := scanMemoryRow(trailingScanner{rows, []any{&rank}})
		if err != nil {
			return nil, fmt.Errorf("scan fts5 row: %w", err)
		}
		if !hasExactTag(m.Tags, r.req.tag) || rank >= 0 {
			continue
		}
		r.fts[m.ID] = -rank / (1 - rank)
		r.updatedAt[m.ID] = m.UpdatedAt
		r.memories[m.ID] = m
		ids = append(ids, m.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate fts5 rows: %w", err)
	}
	r.sortByScore(ids, r.fts)
	return ids, nil
}

type trailingScanner struct {
	rows  *sql.Rows
	extra []any
}

func (t trailingScanner) Scan(dest ...any) error {
	return t.rows.Scan(append(dest, t.extra...)...)
}

func (r *ranker) sortByScore(ids []string, score map[string]float64) {
	sort.Slice(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if score[a] != score[b] {
			return score[a] > score[b]
		}
		return r.newerFirst(a, b)
	})
}

func (r *ranker) newerFirst(a, b string) bool {
	if r.updatedAt[a] != r.updatedAt[b] {
		return r.updatedAt[a] > r.updatedAt[b]
	}
	return a < b
}

func (r *ranker) vectorArm(cache map[bucketScope]map[string]cachedEmbedding) []string {
	norm := vector.Norm(r.req.queryVec)
	if norm <= 0 {
		return nil
	}
	var ids []string
	for bs, entries := range cache {
		if (r.req.bucket != "" && bs.bucket != r.req.bucket) || (r.req.scope != "" && bs.scope != r.req.scope) {
			continue
		}
		for _, entry := range entries {
			if (entry.expiresAt != "" && entry.expiresAt <= r.expiryNow) || !hasExactTag(entry.tags, r.req.tag) {
				continue
			}
			sim := vector.CosineSimilarityWithNorms(r.req.queryVec, norm, entry.vec, entry.norm)
			if sim <= 0 {
				continue
			}
			r.vec[entry.id] = sim
			if _, known := r.updatedAt[entry.id]; !known {
				r.updatedAt[entry.id] = entry.updatedAt
			}
			ids = append(ids, entry.id)
		}
	}
	r.sortByScore(ids, r.vec)
	return ids
}

// visit runs a query whose first three columns are m.id, m.updated_at, and
// m.tags_json, and calls fn for each row that passes the tag filter. Any extra
// columns are scanned into extra before the call.
func (r *ranker) visit(ctx context.Context, query string, args []any, extra []any, fn func(id string)) error {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query ranking arm: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, updatedAt, tagsJSON string
		if err := rows.Scan(append([]any{&id, &updatedAt, &tagsJSON}, extra...)...); err != nil {
			return fmt.Errorf("scan ranking arm: %w", err)
		}
		if r.req.tag != "" && !hasExactTag(decodeTags(tagsJSON), r.req.tag) {
			continue
		}
		r.updatedAt[id] = updatedAt
		fn(id)
	}
	return rows.Err()
}

func (r *ranker) graphArm(ctx context.Context, ftsArm, vectorArm []string) ([]string, error) {
	scores := make(map[string]float64)
	var ids []string
	add := func(id string, w float64) {
		if _, seen := scores[id]; !seen {
			ids = append(ids, id)
		}
		scores[id] += w
	}

	if err := r.addEntityMatches(ctx, add); err != nil {
		return nil, err
	}

	seedRank := make(map[string]int)
	var seeds []string
	for _, arm := range [][]string{ftsArm, vectorArm} {
		for i, id := range arm[:min(len(arm), graphSeedCount)] {
			if rank, seen := seedRank[id]; !seen {
				seeds = append(seeds, id)
				seedRank[id] = i + 1
			} else {
				seedRank[id] = min(rank, i+1)
			}
		}
	}
	if len(seeds) > 0 {
		hop := func(seed, id string, w float64) {
			if _, isSeed := seedRank[id]; !isSeed {
				add(id, w*graphHopWeight/float64(seedRank[seed]))
			}
		}
		if err := r.addEdgeHops(ctx, seeds, hop); err != nil {
			return nil, err
		}
		if err := r.addEntityHops(ctx, seeds, hop); err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			for _, id := range seeds {
				add(id, graphSeedWeight/float64(seedRank[id]))
			}
		}
	}

	for id, score := range scores {
		scores[id] = math.Round(score*1e9) / 1e9
	}
	r.sortByScore(ids, scores)
	return ids[:min(len(ids), r.req.ftsLimit)], nil
}

func queryEntityNames(query string) (named, words []string) {
	seen := make(idSet)
	for _, e := range extract.Entities(query, nil) {
		seen.add(e.Name)
		named = append(named, e.Name)
	}
	for _, term := range extract.DistinctiveTerms(query) {
		if !seen.has(term) {
			seen.add(term)
			named = append(named, term)
		}
	}
	var tokens []string
	for _, raw := range strings.Fields(strings.ToLower(query)) {
		tok := strings.Trim(raw, "\"'()[]{},;:!?`.")
		tok = strings.TrimSuffix(strings.TrimSuffix(tok, "'s"), "’s")
		tokens = append(tokens, tok)
	}
	for i, tok := range tokens {
		grams := []string{tok}
		if i+1 < len(tokens) {
			grams = append(grams, tok+" "+tokens[i+1])
		}
		for _, g := range grams {
			if len(g) >= 3 && !seen.has(g) && len(seen) < maxQueryEntityNames {
				seen.add(g)
				words = append(words, g)
			}
		}
	}
	return named, words
}

func (r *ranker) addEntityMatches(ctx context.Context, add func(string, float64)) error {
	named, words := queryEntityNames(r.req.query)
	if len(named)+len(words) == 0 {
		return nil
	}
	from := ` FROM entities e
		CROSS JOIN memory_entities me ON me.entity_id = e.id
		CROSS JOIN memories m ON m.id = me.memory_id AND m.bucket = e.bucket
		WHERE (e.name IN (` + placeholders(len(named)) + `)
			OR (e.name IN (` + placeholders(len(words)) + `) AND e.kind <> 'tag'))` + r.filter()
	args := r.args(append(anyArgs(named), anyArgs(words)...)...)

	degree, err := r.degrees(ctx, "SELECT e.id, COUNT(*)"+from+" GROUP BY e.id", args)
	if err != nil {
		return err
	}
	var entityID int64
	return r.visit(ctx, "SELECT m.id, m.updated_at, m.tags_json, e.id"+from+" ORDER BY e.id, m.id",
		args, []any{&entityID}, func(id string) { add(id, 1/math.Log2(2+float64(degree[entityID]))) })
}

func (r *ranker) degrees(ctx context.Context, query string, args []any) (map[int64]int, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query entity degrees: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]int)
	for rows.Next() {
		var (
			id int64
			n  int
		)
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan entity degree: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (r *ranker) addEdgeHops(ctx context.Context, seeds []string, hop func(seed, id string, w float64)) error {
	for _, dir := range [][2]string{{"src_memory_id", "dst_memory_id"}, {"dst_memory_id", "src_memory_id"}} {
		var seed string
		if err := r.visit(ctx, `SELECT m.id, m.updated_at, m.tags_json, e.`+dir[0]+`
			FROM causal_edges e CROSS JOIN memories m ON m.id = e.`+dir[1]+`
			WHERE e.`+dir[0]+` IN (`+placeholders(len(seeds))+`)`+r.filter()+`
			ORDER BY e.`+dir[0]+`, m.id, e.relation`,
			r.args(anyArgs(seeds)...), []any{&seed}, func(id string) { hop(seed, id, 1) }); err != nil {
			return err
		}
	}
	return nil
}

func (r *ranker) addEntityHops(ctx context.Context, seeds []string, hop func(seed, id string, w float64)) error {
	// Counting stops past maxSharedDegree, since such entities are dropped either way.
	degree, err := r.degrees(ctx, `SELECT s.entity_id, (SELECT COUNT(*) FROM (SELECT 1 FROM memory_entities me
			CROSS JOIN memories m ON m.id = me.memory_id
			WHERE me.entity_id = s.entity_id`+r.filter()+` LIMIT ?)) AS n
		FROM (SELECT DISTINCT entity_id FROM memory_entities WHERE memory_id IN (`+placeholders(len(seeds))+`)) s
		WHERE n BETWEEN ? AND ?`,
		append(append(r.args(), maxSharedDegree+1), append(anyArgs(seeds), minSharedDegree, maxSharedDegree)...))
	if err != nil || len(degree) == 0 {
		return err
	}
	shared := make([]int64, 0, len(degree))
	for id := range degree {
		shared = append(shared, id)
	}
	sort.Slice(shared, func(i, j int) bool { return shared[i] < shared[j] })

	var (
		seed     string
		entityID int64
	)
	return r.visit(ctx, `SELECT m.id, m.updated_at, m.tags_json, se.memory_id, me.entity_id
		FROM memory_entities se
		CROSS JOIN memory_entities me ON me.entity_id = se.entity_id
		CROSS JOIN memories m ON m.id = me.memory_id
		WHERE se.memory_id IN (`+placeholders(len(seeds))+`)
			AND se.entity_id IN (`+placeholders(len(shared))+`)`+r.filter()+`
		ORDER BY se.memory_id, me.entity_id, m.id`,
		r.args(append(anyArgs(seeds), anyArgs(shared)...)...), []any{&seed, &entityID},
		func(id string) { hop(seed, id, 1/math.Log2(2+float64(degree[entityID]))) })
}

func (r *ranker) temporalArm(ctx context.Context) ([]string, error) {
	window, ok := extract.TemporalWindow(r.req.query, r.req.now)
	if !ok {
		return nil, nil
	}
	var (
		ids     []string
		validAt string
	)
	valid := make(map[string]string)
	const validExpr = "COALESCE(m.occurred_at, m.created_at)"
	if err := r.visit(ctx, `SELECT m.id, m.updated_at, m.tags_json, `+validExpr+` FROM memories m
		WHERE `+validExpr+` >= ? AND `+validExpr+` <= ?`+r.filter(),
		r.args(window.Start.Format(time.RFC3339), window.End.Format(time.RFC3339)), []any{&validAt},
		func(id string) {
			ids = append(ids, id)
			valid[id] = validAt
		}); err != nil {
		return nil, err
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if r.vec[a] != r.vec[b] {
			return r.vec[a] > r.vec[b]
		}
		if r.fts[a] != r.fts[b] {
			return r.fts[a] > r.fts[b]
		}
		if valid[a] != valid[b] {
			return valid[a] > valid[b]
		}
		return r.newerFirst(a, b)
	})
	return ids[:min(len(ids), r.req.ftsLimit)], nil
}

func (r *ranker) salienceArm(ctx context.Context) ([]string, error) {
	if !extract.HasFrictionIntent(r.req.query) {
		return nil, nil
	}
	var (
		ids      []string
		salience float64
	)
	scores := make(map[string]float64)
	if err := r.visit(ctx, `SELECT m.id, m.updated_at, m.tags_json, m.salience FROM memories m
		WHERE m.salience > ?`+r.filter(), r.args(salienceFloor), []any{&salience}, func(id string) {
		similarity := r.fts[id]
		if len(r.req.queryVec) > 0 {
			similarity = r.vec[id]
		}
		ids = append(ids, id)
		scores[id] = salience * (0.4 + similarity)
	}); err != nil {
		return nil, err
	}
	r.sortByScore(ids, scores)
	return ids[:min(len(ids), r.req.ftsLimit)], nil
}

func (r *ranker) fuse(ctx context.Context, lists [][]string) ([]candidate, error) {
	fused := fusion.RRF(lists, rrfK)
	out := make([]candidate, 0, len(fused))
	for _, f := range fused {
		_, stale := r.superseded[f.ID]
		out = append(out, candidate{
			id: f.ID, updatedAt: r.updatedAt[f.ID],
			demoted: stale && r.req.superseded != supersededInclude,
			score:   math.Round(f.Score*1e12) / 1e12,
		})
	}
	sortCandidates(out)

	// Authority and recent use only decide between memories the arms rank equally.
	end := r.req.offset + r.req.limit
	for i := 0; i < len(out) && i < end; {
		j := i + 1
		for j < len(out) && out[j].score == out[i].score && out[j].demoted == out[i].demoted {
			j++
		}
		if j-i > 1 {
			if err := r.breakTies(ctx, out[i:j]); err != nil {
				return nil, err
			}
		}
		i = j
	}
	sortCandidates(out)
	if r.req.inPlace {
		var err error
		if out, err = r.replaceInPlace(ctx, out); err != nil {
			return nil, err
		}
	}
	if r.req.superseded == supersededExclude {
		out = slices.DeleteFunc(out, func(c candidate) bool { return c.demoted })
	}
	return out, nil
}

// replaceInPlace returns the first page of sorted candidates, where each
// memory replaced in full that would have made the page gives its place to the
// memory that now stands in for it. One the page holds anyway stays put.
func (r *ranker) replaceInPlace(ctx context.Context, sorted []candidate) ([]candidate, error) {
	first := slices.IndexFunc(sorted, func(c candidate) bool { return c.demoted })
	if first < 0 {
		return sorted, nil
	}
	limit := r.req.limit
	page, demoted := sorted[:min(first, limit)], sorted[first:]
	var (
		old   []string
		ahead []int
	)
	for i, c := range demoted {
		n := sort.Search(len(page), func(j int) bool { return page[j].score < c.score })
		if i+n >= limit {
			break
		}
		old, ahead = append(old, c.id), append(ahead, n)
	}
	standIn, err := r.standIns(ctx, old)
	if err != nil {
		return nil, err
	}
	stay := make(idSet)
	for _, c := range page {
		stay.add(c.id)
	}
	for {
		var out []candidate
		placed := make(idSet)
		place := func(c candidate) {
			if !placed.has(c.id) {
				placed.add(c.id)
				out = append(out, c)
			}
		}
		next := 0
		for i, id := range old {
			for ; next < ahead[i]; next++ {
				place(page[next])
			}
			if by, ok := standIn[id]; ok && !stay.has(by) {
				place(candidate{id: by, score: demoted[i].score})
			}
		}
		for _, c := range page[next:] {
			place(c)
		}
		pushedOut := false
		for _, c := range out[min(len(out), limit):] {
			for _, by := range standIn {
				if by == c.id && stay.has(by) {
					delete(stay, by)
					pushedOut = true
				}
			}
		}
		if !pushedOut {
			// The replaced memories that made the page before any lift and no longer do.
			for i := max(0, limit-len(out)); i < min(len(demoted), limit-first); i++ {
				r.displaced = append(r.displaced, demoted[i].id)
			}
			return append(out, demoted...), nil
		}
	}
}

// standIns maps memories replaced in full to the current memory that stands in
// for each. One from after the time range the query names stands in for none.
func (r *ranker) standIns(ctx context.Context, old []string) (map[string]string, error) {
	out := make(map[string]string)
	if len(old) == 0 {
		return out, nil
	}
	a := &recall{db: r.db, bucket: r.req.bucket, scope: r.req.scope, expiryNow: r.expiryNow, superseded: r.superseded}
	stale, err := a.staleClaims(ctx, old)
	if err != nil {
		return nil, err
	}
	var winners []string
	for _, id := range old {
		by, _ := a.currentWinner(id, stale)
		if _, gone := r.superseded[by]; gone {
			by, _ = a.currentWinner(by, nil)
		}
		if _, gone := r.superseded[by]; !gone {
			out[id] = by
			winners = append(winners, by)
		}
	}
	window, ranged := extract.TemporalWindow(r.req.query, r.req.now)
	if !ranged || len(winners) == 0 {
		return out, nil
	}
	prov, err := a.provenance(ctx, winners)
	if err != nil {
		return nil, err
	}
	for id, by := range out {
		if at, ok := parseStamp(prov[by].validAt); !ok || at.After(window.End) {
			delete(out, id)
		}
	}
	return out, nil
}

func sortCandidates(c []candidate) {
	sort.Slice(c, func(i, j int) bool {
		a, b := c[i], c[j]
		if a.demoted != b.demoted {
			return b.demoted
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if a.tie != b.tie {
			return a.tie > b.tie
		}
		if a.updatedAt != b.updatedAt {
			return a.updatedAt > b.updatedAt
		}
		return a.id < b.id
	})
}

func (r *ranker) breakTies(ctx context.Context, tied []candidate) error {
	for i := range tied {
		var authority int
		if err := r.db.QueryRowContext(ctx, "SELECT authority FROM memories WHERE id = ?", tied[i].id).
			Scan(&authority); err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("query authority: %w", err)
		}
		stamps, err := queryIDs(ctx, r.db,
			"SELECT accessed_at FROM access_log WHERE memory_id = ? ORDER BY id DESC LIMIT ?",
			tied[i].id, activationLogRows)
		if err != nil {
			return fmt.Errorf("query activation: %w", err)
		}
		tied[i].tie = (float64(authority)/authoritySystem + activation(stamps, r.req.now)) / 2
	}
	return nil
}

// activation is ACT-R base-level activation ln(sum of age_days^-0.5) passed
// through a logistic, which simplifies to sum/(1+sum).
func activation(stamps []string, now time.Time) float64 {
	var sum float64
	for _, raw := range stamps {
		if t, ok := parseStamp(raw); ok {
			sum += math.Pow(max(now.Sub(t).Hours()/24, minActivationDays), -0.5)
		}
	}
	return sum / (1 + sum)
}

func (r *ranker) loadMemories(ctx context.Context, ids []string) error {
	var missing []string
	for _, id := range ids {
		if _, ok := r.memories[id]; !ok {
			missing = append(missing, id)
		}
	}
	for start := 0; start < len(missing); start += idChunkSize {
		chunk := missing[start:min(len(missing), start+idChunkSize)]
		// Unary plus keeps the id lookup from losing to a bucket and scope scan.
		found, err := queryMemories(ctx, r.db, "SELECT "+memoryColumns+" FROM memories m WHERE m.id IN ("+
			placeholders(len(chunk))+")"+strings.ReplaceAll(r.filter(), "m.", "+m."), r.args(anyArgs(chunk)...)...)
		if err != nil {
			return err
		}
		for _, m := range found {
			r.memories[m.ID] = m
		}
	}
	return nil
}
