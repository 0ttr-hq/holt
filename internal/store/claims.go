package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/extract"
)

const maxClaimValueRunes = 80

var claimSourceRank = map[string]int{"llm": 1, "rule": 2, "caller": 3}

// ClaimInput is a slot-value statement supplied for an existing memory.
// ValidFrom defaults to the memory's own valid time.
type ClaimInput struct {
	Slot       string
	Value      string
	PrevValue  string
	Transition bool
	ValidFrom  string
}

func foldValue(v string) string {
	return strings.ToLower(strings.Join(strings.Fields(v), " "))
}

func claimsDiffer(a, b []extract.Claim) bool {
	values := make(map[string]string, len(a))
	for _, c := range a {
		values[c.Slot] = extract.NormalizeValue(c.Value)
	}
	for _, c := range b {
		if v, ok := values[c.Slot]; ok && v != extract.NormalizeValue(c.Value) {
			return true
		}
	}
	return false
}

func loadPriorValidityTx(ctx context.Context, tx *sql.Tx, memoryID string, prior map[claimValue]string) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT slot_key, value, valid_from FROM claims WHERE memory_id = ? AND valid_from IS NOT NULL", memoryID)
	if err != nil {
		return fmt.Errorf("query prior claims: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var slot, value, validFrom string
		if err := rows.Scan(&slot, &value, &validFrom); err != nil {
			return fmt.Errorf("scan prior claim: %w", err)
		}
		k := claimValue{extract.CanonicalSlot(slot), extract.NormalizeValue(value)}
		if validFrom > prior[k] {
			prior[k] = validFrom
		}
	}
	return rows.Err()
}

// ValueInText reports whether the words and numbers of a claim value occur in
// the text together and in order. An LLM claim that passes speaks for its
// memory with the memory's authority; one that fails is the LLM's own reading
// and counts as inferred.
func ValueInText(value, text string) bool {
	words := tokenRE.FindAllString(strings.ToLower(value), -1)
	if len(words) == 0 {
		return false
	}
	have := tokenRE.FindAllString(strings.ToLower(text), -1)
	for i := 0; i+len(words) <= len(have); i++ {
		if slices.Equal(have[i:i+len(words)], words) {
			return true
		}
	}
	return false
}

// raiseGroundedClaimsTx restores the memory's authority on LLM claims whose
// value its text holds, after a realignment capped them all at inferred.
func raiseGroundedClaimsTx(ctx context.Context, tx *sql.Tx, in deriveInput) error {
	if in.authority <= authorityInferred {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, value FROM claims WHERE memory_id = ? AND source = 'llm'", in.id)
	if err != nil {
		return fmt.Errorf("query llm claims: %w", err)
	}
	defer rows.Close()
	var grounded []any
	for rows.Next() {
		var (
			id    int64
			value string
		)
		if err := rows.Scan(&id, &value); err != nil {
			return fmt.Errorf("scan llm claim: %w", err)
		}
		if ValueInText(value, in.title+"\n"+in.content) {
			grounded = append(grounded, id)
		}
	}
	if err := rows.Err(); err != nil || len(grounded) == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE claims SET authority = ? WHERE id IN ("+placeholders(len(grounded))+")",
		append([]any{in.authority}, grounded...)...); err != nil {
		return fmt.Errorf("raise grounded claims: %w", err)
	}
	return nil
}

// putClaimTx keeps at most one claim per memory and slot. A claim from a more
// trusted source (caller, then rule, then llm) is never replaced by a lesser one.
func putClaimTx(ctx context.Context, tx *sql.Tx, in deriveInput, c extract.Claim, validFrom, source string) error {
	authority := in.authority
	if source == "llm" && !ValueInText(c.Value, in.title+"\n"+in.content) {
		authority = min(authority, authorityInferred)
	}
	var existing string
	err := tx.QueryRowContext(ctx,
		"SELECT source FROM claims WHERE memory_id = ? AND slot_key = ? LIMIT 1", in.id, c.Slot).Scan(&existing)
	switch {
	case err == nil:
		if claimSourceRank[existing] > claimSourceRank[source] {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM claims WHERE memory_id = ? AND slot_key = ?", in.id, c.Slot); err != nil {
			return fmt.Errorf("replace claim: %w", err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("query existing claim: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO claims (
			memory_id, bucket, scope, slot_key, value, prev_value,
			valid_from, authority, transition, source, recorded_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.id, in.bucket, in.scope, c.Slot, c.Value, c.PrevValue,
		nullable(validFrom), authority, c.Transition, source, UTCNowISO()); err != nil {
		return fmt.Errorf("insert claim: %w", err)
	}
	return nil
}

// AddClaims attaches claims to an existing memory and reconciles their slots.
// Source is rule, llm, or caller, and defaults to llm. A claim from an LLM
// counts as inferred unless its value appears in the memory's text. Claims on
// a slot that names no subject are ignored.
func (s *Store) AddClaims(ctx context.Context, memoryID string, claims []ClaimInput, source string) error {
	id := strings.TrimSpace(memoryID)
	if source == "" {
		source = "llm"
	}
	if claimSourceRank[source] == 0 {
		return validationErr("claim source must be one of rule, llm, caller")
	}

	type prepared struct {
		claim     extract.Claim
		validFrom string
	}
	items := make([]prepared, 0, len(claims))
	for _, c := range claims {
		slot, value := extract.CanonicalSlot(c.Slot), clipRunes(strings.TrimSpace(c.Value), maxClaimValueRunes)
		if slot == "" || value == "" {
			return validationErr("claim slot and value must be non-empty strings")
		}
		validFrom, err := normalizeOccurredAt(&c.ValidFrom)
		if err != nil {
			return validationErr("claim valid_from must be an RFC3339 timestamp or a YYYY-MM-DD date")
		}
		if !extract.HasSubject(slot) {
			continue
		}
		items = append(items, prepared{extract.Claim{
			Slot: slot, Value: value,
			PrevValue:  clipRunes(strings.TrimSpace(c.PrevValue), maxClaimValueRunes),
			Transition: c.Transition,
		}, validFrom})
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin add claims tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	in, err := loadDeriveInputTx(ctx, tx, id)
	if err != nil {
		return err
	}
	slots := make(slotSet)
	for _, item := range items {
		if item.validFrom == "" {
			item.validFrom = in.validFrom
		}
		if err := putClaimTx(ctx, tx, in, item.claim, item.validFrom, source); err != nil {
			return err
		}
		slots.add(slotKey{in.bucket, in.scope, item.claim.Slot})
	}
	if err := settleTx(ctx, tx, slots, idSet{id: {}}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit add claims tx: %w", err)
	}
	return nil
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}

func loadDeriveInputTx(ctx context.Context, tx *sql.Tx, id string) (deriveInput, error) {
	m, err := loadMemoryTx(ctx, tx, id)
	if err != nil {
		return deriveInput{}, err
	}
	in := deriveInput{
		id: m.ID, bucket: m.Bucket, scope: m.Scope, title: m.Title, content: m.Content,
		tags: m.Tags, keepPrior: true,
	}
	var occurred sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT occurred_at, authority FROM memories WHERE id = ?", id).
		Scan(&occurred, &in.authority); err != nil {
		return deriveInput{}, fmt.Errorf("query memory provenance: %w", err)
	}
	in.validFrom = validTime(occurred.String, m.CreatedAt)
	return in, nil
}

type slotClaim struct {
	id                         int64
	memoryID, value, prevValue string
	validFrom                  string
	authority                  int
	transition                 bool
	source                     string
	retired                    bool
	supersededBy               sql.NullInt64
	validTo, conflictGroup     sql.NullString
}

func (a slotClaim) replaces(b slotClaim) bool {
	return a.transition && a.source != "llm" && a.prevValue != "" && a.prevValue == b.value && a.mayOverride(b)
}

// restates reports an LLM reading that the memory's text does not present as
// a change. It is no evidence of which of two statements made the same day
// came last.
func (a slotClaim) restates() bool {
	return a.source == "llm" && !a.transition
}

func sameDay(a, b string) bool {
	return len(a) >= 10 && len(b) >= 10 && a[:10] == b[:10]
}

// mayOverride keeps a claim from retiring one of strictly higher authority;
// the two stay current and are reported as a conflict instead.
func (a slotClaim) mayOverride(b slotClaim) bool {
	return a.authority >= b.authority
}

func (a slotClaim) beats(b slotClaim) bool {
	if a.value == b.value || !a.mayOverride(b) {
		return false
	}
	if at, bt := a.replaces(b), b.replaces(a); at != bt {
		return at
	}
	if a.validFrom != "" && b.validFrom != "" && a.validFrom != b.validFrom {
		later := a
		if b.validFrom > a.validFrom {
			later = b
		}
		if !later.restates() || !sameDay(a.validFrom, b.validFrom) {
			return a.validFrom > b.validFrom && a.mayOverride(b)
		}
	}
	return a.authority > b.authority
}

// resolveSlot decides which claims on one slot are current. winner[i] is the
// index of the current claim that supersedes claim i, or -1. contested[i]
// reports that claim i is current but other current claims disagree with it.
// Statement order can form cycles (an old transition away from a value that is
// later restated), so each unreached cycle is broken at its strongest claim.
func resolveSlot(claims []slotClaim) (winner []int, contested []bool) {
	winner = make([]int, len(claims))
	contested = make([]bool, len(claims))
	order := make([]int, 0, len(claims))
	for i, c := range claims {
		winner[i] = -1
		if !c.retired {
			order = append(order, i)
		}
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := claims[order[i]], claims[order[j]]
		if a.validFrom != b.validFrom {
			return a.validFrom > b.validFrom
		}
		if a.authority != b.authority {
			return a.authority > b.authority
		}
		return a.id > b.id
	})

	transitions := make(map[string][]int)
	var undated []int
	for _, i := range order {
		if c := claims[i]; c.transition && c.prevValue != "" {
			transitions[c.prevValue] = append(transitions[c.prevValue], i)
		}
		if claims[i].validFrom == "" {
			undated = append(undated, i)
		}
	}
	beatsAny := func(candidates []int, b int) bool {
		return slices.ContainsFunc(candidates, func(a int) bool { return claims[a].beats(claims[b]) })
	}
	isBeaten := func(b int) bool {
		for _, a := range order {
			if a != b && claims[a].validFrom < claims[b].validFrom && !sameDay(claims[a].validFrom, claims[b].validFrom) {
				break
			}
			if a != b && claims[a].beats(claims[b]) {
				return true
			}
		}
		return beatsAny(transitions[claims[b].value], b) || beatsAny(undated, b)
	}

	var live []int
	settled := make([]bool, len(claims))
	remaining := len(order)
	for _, b := range order {
		if !isBeaten(b) {
			live = append(live, b)
			settled[b] = true
			remaining--
		}
	}
	spread := func(root int) {
		queue := []int{root}
		for len(queue) > 0 && remaining > 0 {
			n := queue[0]
			queue = queue[1:]
			for _, b := range order {
				if !settled[b] && claims[n].beats(claims[b]) {
					settled[b] = true
					remaining--
					winner[b] = root
					queue = append(queue, b)
				}
			}
		}
	}
	for _, root := range live {
		spread(root)
	}
	for _, c := range order {
		if !settled[c] {
			settled[c] = true
			remaining--
			live = append(live, c)
			spread(c)
		}
	}

	liveValues := make(map[string]struct{})
	for _, i := range live {
		liveValues[claims[i].value] = struct{}{}
	}
	for i, c := range claims {
		if _, current := liveValues[c.value]; current {
			winner[i] = -1
			contested[i] = len(liveValues) > 1 && !c.retired
		} else if c.retired && len(live) > 0 {
			winner[i] = live[0]
		}
	}
	return winner, contested
}

// settleTx reconciles the given slots, then recomputes memories.superseded_by
// for the given memories and every memory whose claims changed state.
func settleTx(ctx context.Context, tx *sql.Tx, slots slotSet, refresh idSet) error {
	for _, k := range slots.sorted() {
		if err := reconcileSlotTx(ctx, tx, k, refresh); err != nil {
			return err
		}
	}
	for _, id := range refresh.sorted() {
		if err := refreshSupersededTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

func reconcileSlotTx(ctx context.Context, tx *sql.Tx, k slotKey, refresh idSet) error {
	claims, err := loadSlotTx(ctx, tx, k)
	if err != nil {
		return err
	}
	winner, contested := resolveSlot(claims)
	index := make(map[int64]int, len(claims))
	for i, c := range claims {
		index[c.id] = i
	}

	group := ""
	for i, c := range claims {
		if contested[i] {
			group = fmt.Sprintf("c%d", c.id)
			break
		}
	}
	for i, c := range claims {
		var (
			by        sql.NullInt64
			validTo   sql.NullString
			conflicts sql.NullString
		)
		if w := winner[i]; w >= 0 {
			// Keeping a still-valid pointer avoids rewriting every stale claim on each
			// write to a busy slot; readers look up the slot's current claim instead.
			if p, ok := index[c.supersededBy.Int64]; ok && claims[p].value != c.value &&
				(c.retired || (!claims[p].retired && claims[p].beats(c))) {
				w = p
			}
			by = sql.NullInt64{Int64: claims[w].id, Valid: true}
			validTo = nullable(claims[w].validFrom)
		}
		if contested[i] {
			conflicts = nullable(group)
		}
		if by == c.supersededBy && validTo == c.validTo && conflicts == c.conflictGroup {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE claims SET superseded_by = ?, valid_to = ?, conflict_group = ? WHERE id = ?",
			by, validTo, conflicts, c.id); err != nil {
			return fmt.Errorf("update claim state: %w", err)
		}
		refresh.add(c.memoryID)
	}
	return nil
}

func loadSlotTx(ctx context.Context, tx *sql.Tx, k slotKey) ([]slotClaim, error) {
	now := UTCNowISO()
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.memory_id, c.value, c.prev_value, c.valid_from,
			c.authority, c.transition, c.source, c.superseded_by, c.valid_to, c.conflict_group,
			EXISTS (SELECT 1 FROM causal_edges e JOIN memories w ON w.id = e.src_memory_id
				WHERE e.dst_memory_id = c.memory_id AND e.relation = 'supersedes' AND e.key = ?
				AND (w.expires_at IS NULL OR w.expires_at > ?))
		FROM claims c
		JOIN memories m ON m.id = c.memory_id AND m.bucket = c.bucket AND m.scope = c.scope
		WHERE c.bucket = ? AND c.scope = ? AND c.slot_key = ?`+expiryFilter()+`
		ORDER BY c.id ASC`, callerEdgeKey, now, k.bucket, k.scope, k.slot, now)
	if err != nil {
		return nil, fmt.Errorf("query slot claims: %w", err)
	}
	defer rows.Close()

	var out []slotClaim
	for rows.Next() {
		var (
			c         slotClaim
			validFrom sql.NullString
		)
		if err := rows.Scan(&c.id, &c.memoryID, &c.value, &c.prevValue, &validFrom, &c.authority,
			&c.transition, &c.source, &c.supersededBy, &c.validTo, &c.conflictGroup, &c.retired); err != nil {
			return nil, fmt.Errorf("scan slot claim: %w", err)
		}
		c.value, c.prevValue, c.validFrom = extract.NormalizeValue(c.value), extract.NormalizeValue(c.prevValue), validFrom.String
		out = append(out, c)
	}
	return out, rows.Err()
}

// saysMoreTx reports whether a memory holds statements beyond its claims. Each
// claim from an LLM or a caller accounts for one sentence the rules missed.
func saysMoreTx(ctx context.Context, tx *sql.Tx, memoryID string) (bool, error) {
	var (
		title, content string
		added          int
	)
	if err := tx.QueryRowContext(ctx, `SELECT title, content,
			(SELECT COUNT(*) FROM claims WHERE memory_id = memories.id AND source <> 'rule')
		FROM memories WHERE id = ?`, memoryID).Scan(&title, &content, &added); err != nil {
		return false, fmt.Errorf("query superseded memory text: %w", err)
	}
	return extract.Uncovered(title, content) > added, nil
}

// ListReplacedIDs returns the memories that a live memory in the same bucket
// and scope has replaced, on a caller's word or on claims that no LLM read:
// an LLM reading can mark a note outdated, but is not enough to remove it.
func (s *Store) ListReplacedIDs(ctx context.Context, now time.Time) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return queryIDs(ctx, s.db, `SELECT m.id FROM memories m
		JOIN memories w ON w.id = m.superseded_by AND w.bucket = m.bucket AND w.scope = m.scope
			AND (w.expires_at IS NULL OR w.expires_at > ?)
		WHERE EXISTS (SELECT 1 FROM causal_edges e WHERE e.src_memory_id = w.id AND e.dst_memory_id = m.id
				AND e.relation = 'supersedes' AND e.key = ?)
			OR NOT EXISTS (SELECT 1 FROM claims c LEFT JOIN claims r ON r.id = c.superseded_by
				WHERE c.memory_id = m.id AND (c.source = 'llm' OR r.source = 'llm'))
		ORDER BY m.id`, now.UTC().Format(time.RFC3339), callerEdgeKey)
}

func refreshSupersededTx(ctx context.Context, tx *sql.Tx, memoryID string) error {
	now := UTCNowISO()
	var winner string
	err := tx.QueryRowContext(ctx, `SELECT m.id FROM causal_edges e JOIN memories m ON m.id = e.src_memory_id
		WHERE e.dst_memory_id = ? AND e.relation = 'supersedes' AND e.key = ?`+expiryFilter()+`
		ORDER BY m.updated_at DESC, m.id ASC LIMIT 1`, memoryID, callerEdgeKey, now).Scan(&winner)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT m.id FROM claims c
			JOIN claims w ON w.id = c.superseded_by
			JOIN memories m ON m.id = w.memory_id
			WHERE c.memory_id = ?`+expiryFilter()+`
			AND NOT EXISTS (SELECT 1 FROM claims o WHERE o.memory_id = c.memory_id AND o.superseded_by IS NULL)
			ORDER BY w.valid_from DESC, m.id ASC LIMIT 1`, memoryID, now).Scan(&winner)
		if err == nil {
			var says bool
			if says, err = saysMoreTx(ctx, tx, memoryID); says {
				winner = ""
			}
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("find superseding memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE memories SET superseded_by = ? WHERE id = ? AND superseded_by IS NOT ?",
		nullable(winner), memoryID, nullable(winner)); err != nil {
		return fmt.Errorf("update memory superseded_by: %w", err)
	}
	return nil
}
