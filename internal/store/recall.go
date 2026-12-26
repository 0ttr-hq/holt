package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/extract"
)

const (
	statusOK       = "ok"
	statusConflict = "conflict"
	statusAbstain  = "abstain"
	statusWeak     = "weak"

	abstainSignal = "signal"
	abstainStrict = "strict"
	abstainOff    = "off"

	minSlotCoverage   = 0.5
	maxPulledWinners  = 10
	maxConflictPeers  = 5
	maxConflictValues = 10
	maxChainLength    = 4
)

// StaleClaim is a statement in a returned memory that a newer or more
// authoritative memory has replaced.
type StaleClaim struct {
	Slot         string `json:"slot"`
	Value        string `json:"value"`
	CurrentValue string `json:"current_value"`
	SupersededBy string `json:"superseded_by"`
}

// ConflictValue is one side of an unresolved conflict.
type ConflictValue struct {
	Value    string `json:"value"`
	MemoryID string `json:"memory_id"`
}

// Conflict lists the values that current memories disagree on for one slot.
type Conflict struct {
	Slot   string          `json:"slot"`
	Values []ConflictValue `json:"values"`
}

// CausalLink is one memory in a causal chain. Relation is the edge that linked
// it to the chain and is empty for the memory the walk started from.
type CausalLink struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Relation string `json:"relation,omitempty"`
}

// recall assembles search results around a ranked page. Its methods read
// through one store handle and expect the store lock to be held.
type recall struct {
	db         searchDB
	bucket     string
	scope      string
	mode       string
	expiryNow  string
	superseded map[string]supersession
	items      []scoredMemory
	query      string
	now        time.Time
	outdated   map[string]outdatedMark
	statements map[string][]OutdatedStatement
	anyLinks   *bool
	displaced  []string
}

func (a *recall) filter() (string, []any) {
	whereSQL, args := buildWhereClause(a.bucket, a.scope)
	return whereSQL + expiryFilter(), append(args, a.expiryNow)
}

func (a *recall) index(id string) int {
	return slices.IndexFunc(a.items, func(m scoredMemory) bool { return m.memory.ID == id })
}

func (a *recall) demoted(id string) bool {
	_, stale := a.superseded[id]
	return stale && a.mode == supersededDemote
}

// pull adds absent memories next to the result that needs them, so a token
// budget keeps the pair together. What a demoted memory needs goes after the
// current results, and demoted memories always stay last.
func (a *recall) pull(ctx context.Context, anchor string, ids []string) error {
	at := a.index(anchor) + 1
	if a.demoted(anchor) {
		at = slices.IndexFunc(a.items, func(m scoredMemory) bool { return a.demoted(m.memory.ID) })
		if at < 0 {
			at = len(a.items)
		}
	}
	for _, id := range ids {
		if _, stale := a.superseded[id]; a.index(id) >= 0 || (stale && a.mode == supersededExclude) {
			continue
		}
		where, args := a.filter()
		found, err := queryMemories(ctx, a.db, "SELECT "+memoryColumns+" FROM memories m WHERE m.id = ?"+where,
			append([]any{id}, args...)...)
		if err != nil {
			return err
		}
		for _, m := range found {
			if a.demoted(id) {
				a.items = append(a.items, scoredMemory{memory: m})
				continue
			}
			a.items = slices.Insert(a.items, at, scoredMemory{memory: m})
			at++
		}
	}
	return nil
}

func (a *recall) staleClaims(ctx context.Context, ids []string) (map[string][]StaleClaim, error) {
	out := make(map[string][]StaleClaim)
	if len(ids) == 0 {
		return out, nil
	}
	where, args := a.filter()
	rows, err := a.db.QueryContext(ctx, `SELECT c.memory_id, c.id, c.slot_key, c.value, w.value, w.memory_id
		FROM claims c
		CROSS JOIN claims w ON w.bucket = c.bucket AND w.scope = c.scope AND w.slot_key = c.slot_key
			AND w.superseded_by IS NULL AND w.memory_id <> c.memory_id
		CROSS JOIN memories m ON m.id = w.memory_id AND m.bucket = +c.bucket AND m.scope = +c.scope
		WHERE c.superseded_by IS NOT NULL AND c.memory_id IN (`+placeholders(len(ids))+`)`+where+`
		ORDER BY c.memory_id, c.id, w.valid_from DESC, w.authority DESC, w.id DESC`, append(anyArgs(ids), args...)...)
	if err != nil {
		return nil, fmt.Errorf("query stale claims: %w", err)
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		var (
			id      string
			claimID int64
			c       StaleClaim
		)
		if err := rows.Scan(&id, &claimID, &c.Slot, &c.Value, &c.CurrentValue, &c.SupersededBy); err != nil {
			return nil, fmt.Errorf("scan stale claim: %w", err)
		}
		if claimID == last || extract.NormalizeValue(c.Value) == extract.NormalizeValue(c.CurrentValue) {
			continue
		}
		last = claimID
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// currentWinner names the memory that now stands in for a superseded one.
func (a *recall) currentWinner(id string, stale map[string][]StaleClaim) (string, bool) {
	link, ok := a.superseded[id]
	if !ok {
		return "", false
	}
	if !link.byCaller && len(stale[id]) > 0 {
		return stale[id][0].SupersededBy, true
	}
	seen := idSet{id: {}}
	for !seen.has(link.by) {
		seen.add(link.by)
		next, more := a.superseded[link.by]
		if !more || seen.has(next.by) {
			break
		}
		link = next
	}
	return link.by, true
}

func (a *recall) ids() []string {
	out := make([]string, len(a.items))
	for i, item := range a.items {
		out[i] = item.memory.ID
	}
	return out
}

func (a *recall) pullWinners(ctx context.Context) error {
	// A replaced memory the lift pushed off the page still pulls in what it would have.
	ids := slices.Concat(a.ids(), a.displaced)
	stale, err := a.staleClaims(ctx, ids)
	if err != nil {
		return err
	}
	size := len(a.items)
	for first := true; len(ids) > 0; first = false {
		links, err := a.usableLinks(ctx, ids, LinkActive, "old_memory_id")
		if err != nil {
			return err
		}
		seen := a.ids()
		for _, id := range ids {
			var winners []string
			if first {
				if winner, ok := a.currentWinner(id, stale); ok {
					winners = append(winners, winner)
				}
				for _, c := range stale[id] {
					winners = append(winners, c.SupersededBy)
				}
			}
			for _, l := range links[id] {
				winners = append(winners, l.NewID)
			}
			for _, winner := range winners {
				if len(a.items)-size >= maxPulledWinners {
					return nil
				}
				if err := a.pull(ctx, id, []string{winner}); err != nil {
					return err
				}
			}
		}
		ids = slices.DeleteFunc(a.ids(), func(id string) bool { return slices.Contains(seen, id) })
	}
	return nil
}

// surfaceConflicts returns the unresolved conflicts held by the leading results
// and pulls in the memories on the other side. Past the first result, only
// conflicts on something the query mentions count.
func (a *recall) surfaceConflicts(ctx context.Context, query string, leading []string) ([]Conflict, error) {
	var out []Conflict
	seen := make(idSet)
	asked := extract.SlotTerms(query)
	for i, id := range leading {
		found, err := a.conflictsOf(ctx, id)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			found = slices.DeleteFunc(found, func(c Conflict) bool {
				terms := extract.SlotTerms(c.Slot)
				return tokenCoverage(terms, asked) < minSlotCoverage || tokenCoverage(terms[len(terms)-1:], asked) == 0
			})
		}
		var peers []string
		for _, c := range found {
			if seen.has(c.Slot + "\x00" + c.Values[0].MemoryID) {
				continue
			}
			seen.add(c.Slot + "\x00" + c.Values[0].MemoryID)
			out = append(out, c)
			for _, v := range c.Values {
				if a.index(v.MemoryID) < 0 && !slices.Contains(peers, v.MemoryID) && len(peers) < maxConflictPeers {
					peers = append(peers, v.MemoryID)
				}
			}
		}
		disputed, err := a.linkConflicts(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, c := range disputed {
			old, other := c.Values[0].MemoryID, c.Values[1].MemoryID
			if seen.has(old+"\x00"+other) || slices.ContainsFunc(out, func(o Conflict) bool {
				holds := func(id string) bool {
					return slices.ContainsFunc(o.Values, func(v ConflictValue) bool { return v.MemoryID == id })
				}
				return holds(old) && holds(other)
			}) {
				continue
			}
			seen.add(old + "\x00" + other)
			out = append(out, c)
			for _, peer := range []string{old, other} {
				if a.index(peer) < 0 && !slices.Contains(peers, peer) && len(peers) < maxConflictPeers {
					peers = append(peers, peer)
				}
			}
		}
		if err := a.pull(ctx, id, peers); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *recall) conflictsOf(ctx context.Context, id string) ([]Conflict, error) {
	where, args := a.filter()
	rows, err := a.db.QueryContext(ctx, `SELECT c.conflict_group, c.slot_key, c.value, c.memory_id
		FROM claims c CROSS JOIN memories m ON m.id = c.memory_id AND m.bucket = +c.bucket AND m.scope = +c.scope
		WHERE c.conflict_group IN (
			SELECT conflict_group FROM claims WHERE memory_id = ? AND conflict_group IS NOT NULL)`+where+`
		ORDER BY c.slot_key, c.conflict_group, c.id`, append([]any{id}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("query conflicts: %w", err)
	}
	defer rows.Close()

	var (
		out  []Conflict
		last string
	)
	for rows.Next() {
		var (
			group, slot string
			v           ConflictValue
		)
		if err := rows.Scan(&group, &slot, &v.Value, &v.MemoryID); err != nil {
			return nil, fmt.Errorf("scan conflict: %w", err)
		}
		if group != last {
			out = append(out, Conflict{Slot: slot})
			last = group
		}
		out[len(out)-1].Values = append(out[len(out)-1].Values, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate conflicts: %w", err)
	}
	out = slices.DeleteFunc(out, func(c Conflict) bool {
		return !slices.ContainsFunc(c.Values, func(v ConflictValue) bool {
			return extract.NormalizeValue(v.Value) != extract.NormalizeValue(c.Values[0].Value)
		})
	})
	for i := range out {
		out[i].Values = clipConflict(out[i].Values, id)
	}
	return out, nil
}

// clipConflict keeps the memory's own value and as many differing ones as fit.
func clipConflict(values []ConflictValue, id string) []ConflictValue {
	if len(values) <= maxConflictValues {
		return values
	}
	own := values[max(0, slices.IndexFunc(values, func(v ConflictValue) bool { return v.MemoryID == id }))]
	out := []ConflictValue{own}
	for _, v := range values {
		if len(out) < maxConflictValues && extract.NormalizeValue(v.Value) != extract.NormalizeValue(own.Value) {
			out = append(out, v)
		}
	}
	return out
}

type causalNeighbor struct{ id, relation string }

func (a *recall) neighbors(ctx context.Context, id string) ([]causalNeighbor, error) {
	where, args := a.filter()
	half := func(from, to string) string {
		return `SELECT m.id AS id, e.relation AS relation FROM causal_edges e
			CROSS JOIN memories m ON m.id = e.` + to + ` WHERE e.` + from + ` = ?` + where
	}
	sideArgs := append([]any{id}, args...)
	rows, err := a.db.QueryContext(ctx, half("src_memory_id", "dst_memory_id")+" UNION "+
		half("dst_memory_id", "src_memory_id")+" ORDER BY id, relation", append(sideArgs, sideArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("query causal neighbors: %w", err)
	}
	defer rows.Close()
	var out []causalNeighbor
	for rows.Next() {
		var n causalNeighbor
		if err := rows.Scan(&n.id, &n.relation); err != nil {
			return nil, fmt.Errorf("scan causal neighbor: %w", err)
		}
		if _, stale := a.superseded[n.id]; !stale || a.mode != supersededExclude {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// causalChain walks edges breadth-first from the leading results, pulls in the
// members that are absent, and returns the chain in chronological order.
func (a *recall) causalChain(ctx context.Context, seeds []string) ([]CausalLink, error) {
	type step struct{ id, seed string }
	var (
		queue   []step
		members []string
	)
	relation := make(map[string]string)
	origin := make(map[string]string)
	for _, id := range seeds {
		queue = append(queue, step{id, id})
	}
	join := func(id, seed, rel string) {
		if !slices.Contains(members, id) && len(members) < maxChainLength {
			members = append(members, id)
			relation[id], origin[id] = rel, seed
		}
	}
	for len(queue) > 0 && len(members) < maxChainLength {
		cur := queue[0]
		queue = queue[1:]
		next, err := a.neighbors(ctx, cur.id)
		if err != nil {
			return nil, err
		}
		if len(next) > 0 {
			join(cur.id, cur.seed, "")
		}
		for _, n := range next {
			if !slices.Contains(members, n.id) {
				join(n.id, cur.seed, n.relation)
				queue = append(queue, step{n.id, cur.seed})
			}
		}
	}
	if len(members) == 0 {
		return nil, nil
	}
	for _, seed := range seeds {
		var pulled []string
		for _, id := range members {
			if origin[id] == seed {
				pulled = append(pulled, id)
			}
		}
		if err := a.pull(ctx, seed, pulled); err != nil {
			return nil, err
		}
	}

	valid, err := a.provenance(ctx, members)
	if err != nil {
		return nil, err
	}
	sort.Slice(members, func(i, j int) bool {
		x, y := members[i], members[j]
		if valid[x].validAt != valid[y].validAt {
			return valid[x].validAt < valid[y].validAt
		}
		return x < y
	})
	chain := make([]CausalLink, 0, len(members))
	for _, id := range members {
		if i := a.index(id); i >= 0 {
			chain = append(chain, CausalLink{ID: id, Title: a.items[i].memory.Title, Relation: relation[id]})
		}
	}
	return chain, nil
}

type provenance struct {
	occurredAt, authority, validAt string
}

func (a *recall) provenance(ctx context.Context, ids []string) (map[string]provenance, error) {
	out := make(map[string]provenance, len(ids))
	rows, err := a.db.QueryContext(ctx, "SELECT id, occurred_at, authority, created_at FROM memories WHERE id IN ("+
		placeholders(len(ids))+")", anyArgs(ids)...)
	if err != nil {
		return nil, fmt.Errorf("query provenance: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id, createdAt string
			occurred      sql.NullString
			authority     int
		)
		if err := rows.Scan(&id, &occurred, &authority, &createdAt); err != nil {
			return nil, fmt.Errorf("scan provenance: %w", err)
		}
		out[id] = provenance{occurred.String, authorityLabel(authority), validTime(occurred.String, createdAt)}
	}
	return out, rows.Err()
}

// finish applies the token budget and converts the assembled list to results.
func (a *recall) finish(ctx context.Context, maxTokens int) ([]SearchResult, int, error) {
	cost := func(m scoredMemory) int { return extract.EstimateTokens(m.memory.Title, m.memory.Content) }
	stale, err := a.staleClaims(ctx, a.ids())
	if err != nil {
		return nil, 0, err
	}
	if err := a.markOutdated(ctx, stale); err != nil {
		return nil, 0, err
	}
	left, err := a.pack(ctx, stale, cost, maxTokens)
	if err != nil {
		return nil, 0, err
	}
	for id, mark := range a.outdated {
		if a.index(mark.by) < 0 {
			delete(a.outdated, id)
		}
	}

	prov, err := a.provenance(ctx, append(a.ids(), left...))
	if err != nil {
		return nil, 0, err
	}
	replaces := make(map[string][]LeftOut)
	for _, id := range left {
		mark := a.outdated[id]
		replaces[mark.by] = append(replaces[mark.by], LeftOut{
			ID: id, Outdated: mark.scope, OccurredAt: prov[id].occurredAt,
			Statements: leftOutStatements(mark.by, a.statements[id], stale[id]),
		})
	}
	results := make([]SearchResult, 0, len(a.items))
	total := 0
	for _, item := range a.items {
		m := item.memory
		winner, superseded := a.currentWinner(m.ID, stale)
		total += cost(item)
		results = append(results, SearchResult{
			ID:            m.ID,
			Bucket:        m.Bucket,
			Scope:         m.Scope,
			Title:         m.Title,
			Content:       m.Content,
			Tags:          m.Tags,
			SourceHarness: m.SourceHarness,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Score:         round6(item.combined),
			FTSScore:      round6(item.ftsScore),
			VectorScore:   round6(item.vectorScore),
			OccurredAt:    prov[m.ID].occurredAt,
			Authority:     prov[m.ID].authority,
			Superseded:    superseded,
			SupersededBy:  winner,
			StaleClaims:   stale[m.ID],

			Outdated:           a.outdated[m.ID].scope,
			ReplacedBy:         a.outdated[m.ID].by,
			OutdatedStatements: a.statements[m.ID],
			Replaces:           replaces[m.ID],
		})
	}
	return results, total, nil
}

func normalizeMode(raw, fallback string, allowed ...string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return fallback, nil
	}
	if !slices.Contains(allowed, mode) {
		return "", validationErr("must be one of " + strings.Join(allowed, ", "))
	}
	return mode, nil
}
