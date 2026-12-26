package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode"

	"github.com/0ttr-hq/holt/internal/extract"
)

// callerEdgeKey marks supersedes edges named explicitly by a caller. Extracted
// keys are always lowercase, so they can never collide with it.
const callerEdgeKey = "CALLER"

const (
	maxEdgesPerRef     = 3
	titleMatchCoverage = 0.6
	refCandidateLimit  = 64
	refScanLimit       = 1024
	maxRefTermGroups   = 20
)

const causalMarkerQuery = `("caused" OR "triggered" OR "due" OR "because" OR "fixed" OR "resolved" OR
	"mitigated" OR "prevented" OR "depends" OR "requires" OR "replaces" OR "supersedes" OR "replaced")`

var causalRelations = map[string]bool{"causes": true, "fixed_by": true, "depends_on": true, "supersedes": true}

var refStopwords = func() idSet {
	set := make(idSet)
	set.add(strings.Fields("a an the of to in on at for with from by and or is was are were be been it its this that new old")...)
	return set
}()

// replacedByPrefix starts the key of a supersedes edge that was stated by the
// replaced memory, which is the edge's destination rather than its source.
const replacedByPrefix = "replaced by "

type causalEdge struct{ src, dst, relation, key string }

func refEdge(from, to string, ref extract.CausalRef) causalEdge {
	if ref.Relation == "superseded_by" {
		return causalEdge{to, from, "supersedes", replacedByPrefix + ref.Key}
	}
	return causalEdge{from, to, ref.Relation, ref.Key}
}

func refTokens(text string) []string {
	seen := make(idSet)
	var out []string
	for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}) {
		if refStopwords.has(tok) || seen.has(tok) {
			continue
		}
		seen.add(tok)
		out = append(out, tok)
	}
	return out
}

func similarToken(a, b string) bool {
	if a == b {
		return true
	}
	shorter := min(len(a), len(b))
	if shorter < 5 {
		return false
	}
	n := 0
	for n < shorter && a[n] == b[n] {
		n++
	}
	return n >= 5 && n >= shorter-2
}

func tokenCoverage(want, have []string) float64 {
	if len(want) == 0 {
		return 0
	}
	hits := 0
	for _, w := range want {
		for _, h := range have {
			if similarToken(w, h) {
				hits++
				break
			}
		}
	}
	return float64(hits) / float64(len(want))
}

type refMatch int

const (
	refNone refMatch = iota
	refByContent
	refByTitle
)

func matchRef(key []string, title, content string) (refMatch, float64) {
	if cov := tokenCoverage(key, refTokens(title)); cov >= titleMatchCoverage {
		return refByTitle, cov
	}
	if len(key) >= 2 && tokenCoverage(key, refTokens(title+" "+content)) == 1 {
		return refByContent, 1
	}
	return refNone, 0
}

func deriveEdgesTx(ctx context.Context, tx *sql.Tx, in deriveInput, slots slotSet, refresh idSet) error {
	if in.moved {
		targets, err := callerTargetsTx(ctx, tx, in.id)
		if err != nil {
			return err
		}
		for _, id := range targets {
			refresh.add(id)
			if err := slots.addMemoryTx(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM causal_edges WHERE src_memory_id = ? OR dst_memory_id = ?", in.id, in.id); err != nil {
			return fmt.Errorf("clear moved edges: %w", err)
		}
	} else if in.textChanged {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM causal_edges WHERE src_memory_id = ? AND key <> ?", in.id, callerEdgeKey); err != nil {
			return fmt.Errorf("clear outgoing edges: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM causal_edges WHERE dst_memory_id = ? AND relation = 'supersedes' AND key LIKE ?",
			in.id, replacedByPrefix+"%"); err != nil {
			return fmt.Errorf("clear replaced-by edges: %w", err)
		}
	}

	refs := extract.CausalRefs(in.title + "\n" + in.content)
	if len(refs) > maxCausalRefsPerMemory {
		refs = refs[:maxCausalRefsPerMemory]
	}
	for _, ref := range refs {
		targets, err := resolveRefTx(ctx, tx, in, ref)
		if err != nil {
			return err
		}
		for _, dst := range targets {
			if err := addEdgeTx(ctx, tx, refEdge(in.id, dst, ref)); err != nil {
				return err
			}
		}
	}
	if in.outboundOnly {
		return nil
	}
	return linkInboundTx(ctx, tx, in)
}

type textMemory struct{ id, title, content string }

// queryTextsTx returns the most recently written matches in the memory's
// bucket and scope, newest first. It neither ranks nor counts every match, and
// looks at no more than refScanLimit, so its cost stays bounded as the store grows.
func queryTextsTx(ctx context.Context, tx *sql.Tx, in deriveInput, match string) ([]textMemory, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.title, m.content
		FROM (SELECT memory_id, rowid AS seq FROM memories_fts
			WHERE memories_fts MATCH ? ORDER BY rowid DESC LIMIT ?) f
		CROSS JOIN memories m ON m.id = f.memory_id
		WHERE m.bucket = ? AND m.scope = ? AND m.id <> ?`+expiryFilter()+`
		ORDER BY f.seq DESC LIMIT ?`,
		scopeMatch(in.scope)+"("+match+")", refScanLimit, in.bucket, in.scope, in.id, UTCNowISO(), refCandidateLimit)
	if err != nil {
		return nil, fmt.Errorf("query reference candidates: %w", err)
	}
	defer rows.Close()
	var out []textMemory
	for rows.Next() {
		var c textMemory
		if err := rows.Scan(&c.id, &c.title, &c.content); err != nil {
			return nil, fmt.Errorf("scan reference candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func quotedTerms(tokens []string) string {
	return `"` + strings.Join(tokens, `" OR "`) + `"`
}

func ftsString(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func scopeMatch(scope string) string {
	if !strings.ContainsFunc(scope, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
		return ""
	}
	return "scope : " + ftsString(scope) + " AND "
}

func combinations(terms []string, size int, emit func([]string) bool) {
	pick := make([]string, 0, size)
	var walk func(start int) bool
	walk = func(start int) bool {
		if len(pick) == size {
			return emit(pick)
		}
		for i := start; i <= len(terms)-(size-len(pick)); i++ {
			pick = append(pick, terms[i])
			if !walk(i + 1) {
				return false
			}
			pick = pick[:len(pick)-1]
		}
		return true
	}
	walk(0)
}

func ftsTerms(key []string) []string {
	terms := make([]string, len(key))
	for i, tok := range key {
		terms[i] = ftsString(tok)
	}
	return terms
}

// titleMatchQuery selects memories whose titles hold enough of the key's words
// exactly for matchRef to accept them.
func titleMatchQuery(key []string) string {
	terms := ftsTerms(key)
	need := 1
	for float64(need)/float64(len(key)) < titleMatchCoverage {
		need++
	}
	var groups []string
	combinations(terms, need, func(pick []string) bool {
		groups = append(groups, "("+strings.Join(pick, " AND ")+")")
		return len(groups) <= maxRefTermGroups
	})
	if len(groups) > maxRefTermGroups {
		groups = terms
	}
	return "title : (" + strings.Join(groups, " OR ") + ")"
}

// resolveRefTx finds the memories a causal phrase names. Title matches win;
// without one, the newest memory covering the whole phrase is used.
func resolveRefTx(ctx context.Context, tx *sql.Tx, in deriveInput, ref extract.CausalRef) ([]string, error) {
	key := refTokens(ref.Key)
	if len(key) == 0 {
		return nil, nil
	}
	queries := []string{titleMatchQuery(key), quotedTerms(key)}
	if len(key) >= 2 {
		allTerms := "(" + strings.Join(ftsTerms(key), " AND ") + ")"
		queries = append([]string{"title : " + allTerms}, append(queries, "{title content} : "+allTerms)...)
	}
	fallback := ""
	for _, match := range queries {
		byTitle, loose, err := resolveFromTx(ctx, tx, in, key, match)
		if err != nil || len(byTitle) > 0 {
			return byTitle, err
		}
		if fallback == "" {
			fallback = loose
		}
	}
	if fallback == "" {
		return nil, nil
	}
	return []string{fallback}, nil
}

func resolveFromTx(ctx context.Context, tx *sql.Tx, in deriveInput, key []string, match string) ([]string, string, error) {
	candidates, err := queryTextsTx(ctx, tx, in, match)
	if err != nil {
		return nil, "", err
	}
	type hit struct {
		id       string
		coverage float64
	}
	var byTitle []hit
	fallback := ""
	for _, c := range candidates {
		kind, coverage := matchRef(key, c.title, c.content)
		switch {
		case kind == refByTitle:
			byTitle = append(byTitle, hit{c.id, coverage})
		case kind == refByContent && fallback == "":
			fallback = c.id
		}
	}
	sort.SliceStable(byTitle, func(i, j int) bool { return byTitle[i].coverage > byTitle[j].coverage })
	var out []string
	for _, h := range byTitle[:min(len(byTitle), maxEdgesPerRef)] {
		out = append(out, h.id)
	}
	return out, fallback, nil
}

// linkInboundTx connects earlier memories whose causal phrases name this one,
// since a cause or fix is often written down after the incident that cites it.
func linkInboundTx(ctx context.Context, tx *sql.Tx, in deriveInput) error {
	title := refTokens(in.title)
	if len(title) == 0 {
		return nil
	}
	sources, err := queryTextsTx(ctx, tx, in,
		"{title content} : (("+quotedTerms(title)+") AND "+causalMarkerQuery+")")
	if err != nil {
		return err
	}
	for _, src := range sources {
		refs := extract.CausalRefs(src.title + "\n" + src.content)
		for _, ref := range refs[:min(len(refs), maxCausalRefsPerMemory)] {
			kind, _ := matchRef(refTokens(ref.Key), in.title, in.content)
			if kind == refNone {
				continue
			}
			edge := refEdge(src.id, in.id, ref)
			var linked int
			if err := tx.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = ? AND relation = ? AND key = ?) +
				(SELECT COUNT(*) FROM causal_edges WHERE dst_memory_id = ? AND relation = ? AND key = ?)`,
				src.id, edge.relation, edge.key, src.id, edge.relation, edge.key).Scan(&linked); err != nil {
				return fmt.Errorf("count reference edges: %w", err)
			}
			if linked >= maxEdgesPerRef || (kind == refByContent && linked > 0) {
				continue
			}
			if err := addEdgeTx(ctx, tx, edge); err != nil {
				return err
			}
		}
	}
	return nil
}

func addEdgeTx(ctx context.Context, tx *sql.Tx, e causalEdge) error {
	query := `INSERT INTO causal_edges (src_memory_id, dst_memory_id, relation, key) VALUES (?, ?, ?, ?)
		ON CONFLICT(src_memory_id, dst_memory_id, relation) DO NOTHING`
	if e.key == callerEdgeKey {
		query = `INSERT INTO causal_edges (src_memory_id, dst_memory_id, relation, key) VALUES (?, ?, ?, ?)
		ON CONFLICT(src_memory_id, dst_memory_id, relation) DO UPDATE SET key = excluded.key`
	}
	if _, err := tx.ExecContext(ctx, query, e.src, e.dst, e.relation, e.key); err != nil {
		return fmt.Errorf("insert causal edge: %w", err)
	}
	return nil
}

func callerTargetsTx(ctx context.Context, tx *sql.Tx, memoryID string) ([]string, error) {
	ids, err := queryIDs(ctx, tx, `SELECT dst_memory_id FROM causal_edges
		WHERE src_memory_id = ? AND relation = 'supersedes' AND key = ? ORDER BY dst_memory_id`, memoryID, callerEdgeKey)
	if err != nil {
		return nil, fmt.Errorf("query superseded targets: %w", err)
	}
	return ids, nil
}

func supersedeByCallerTx(ctx context.Context, tx *sql.Tx, in deriveInput, ids []string, slots slotSet, refresh idSet) error {
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" || id == in.id {
			continue
		}
		var found int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM memories WHERE id = ? AND bucket = ? AND scope = ?",
			id, in.bucket, in.scope).Scan(&found); err != nil {
			return fmt.Errorf("check superseded memory: %w", err)
		}
		if found == 0 {
			slog.Warn("supersedes target ignored: not in this bucket and scope", "memory_id", in.id, "target", id)
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM causal_edges
			WHERE src_memory_id = ? AND dst_memory_id = ? AND relation = 'supersedes' AND key = ?`,
			id, in.id, callerEdgeKey); err != nil {
			return fmt.Errorf("clear reversed supersedes edge: %w", err)
		}
		if err := addEdgeTx(ctx, tx, causalEdge{in.id, id, "supersedes", callerEdgeKey}); err != nil {
			return err
		}
		refresh.add(id)
		if err := slots.addMemoryTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

func edgesTouchingTx(ctx context.Context, tx *sql.Tx, ids []string) ([]causalEdge, error) {
	in := placeholders(len(ids))
	rows, err := tx.QueryContext(ctx, `SELECT src_memory_id, dst_memory_id, relation, key FROM causal_edges
		WHERE src_memory_id IN (`+in+`) OR dst_memory_id IN (`+in+`)
		ORDER BY src_memory_id, dst_memory_id, relation`, append(anyArgs(ids), anyArgs(ids)...)...)
	if err != nil {
		return nil, fmt.Errorf("query edges: %w", err)
	}
	defer rows.Close()
	var out []causalEdge
	for rows.Next() {
		var e causalEdge
		if err := rows.Scan(&e.src, &e.dst, &e.relation, &e.key); err != nil {
			return nil, fmt.Errorf("scan edge: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func redirectEdges(edges []causalEdge, absorbed idSet, survivor string) []causalEdge {
	var out []causalEdge
	for _, e := range edges {
		// Replacing an absorbed memory does not mean replacing the survivor.
		if e.key == callerEdgeKey && absorbed.has(e.dst) {
			continue
		}
		if absorbed.has(e.src) {
			e.src = survivor
		}
		if absorbed.has(e.dst) {
			e.dst = survivor
		}
		if e.src != e.dst {
			out = append(out, e)
		}
	}
	return out
}

func restoreEdgesTx(ctx context.Context, tx *sql.Tx, edges []causalEdge, slots slotSet, refresh idSet) error {
	for _, e := range edges {
		if err := addEdgeTx(ctx, tx, e); err != nil {
			return err
		}
		if e.key == callerEdgeKey {
			refresh.add(e.dst)
			if err := slots.addMemoryTx(ctx, tx, e.dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddCausalEdge links two memories in the same bucket and scope. Relation is
// causes, fixed_by, depends_on, or supersedes. The edge is informational: it
// does not mark either memory as superseded.
func (s *Store) AddCausalEdge(ctx context.Context, src, dst, relation, key string) error {
	src, dst = strings.TrimSpace(src), strings.TrimSpace(dst)
	if !causalRelations[relation] {
		return validationErr("relation must be one of causes, fixed_by, depends_on, supersedes")
	}
	if src == dst {
		return validationErr("a causal edge must link two different memories")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin add edge tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	a, err := loadMemoryTx(ctx, tx, src)
	if err != nil {
		return err
	}
	b, err := loadMemoryTx(ctx, tx, dst)
	if err != nil {
		return err
	}
	if a.Bucket != b.Bucket || a.Scope != b.Scope {
		return validationErr("a causal edge must stay within one bucket and scope")
	}
	if err := addEdgeTx(ctx, tx, causalEdge{src, dst, relation, foldValue(key)}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit add edge tx: %w", err)
	}
	return nil
}
