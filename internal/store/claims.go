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

	"github.com/0ttr-hq/holt/internal/extract"
)

const (
	maxClaimsPerMemory    = 200
	defaultClaimAuthority = 3
	maxConflictValues     = 10
)

var claimSourceRank = map[string]int{"llm": 1, "rule": 2, "caller": 3}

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

type slotKey struct {
	bucket string
	scope  string
	slot   string
}

type slotSet map[slotKey]struct{}

func (s slotSet) add(k slotKey) { s[k] = struct{}{} }

func (s slotSet) sorted() []slotKey {
	out := make([]slotKey, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.bucket != b.bucket {
			return a.bucket < b.bucket
		}
		if a.scope != b.scope {
			return a.scope < b.scope
		}
		return a.slot < b.slot
	})
	return out
}

func (s slotSet) addMemoryTx(ctx context.Context, tx *sql.Tx, memoryID string) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT bucket, scope, slot_key FROM claims WHERE memory_id = ?", memoryID)
	if err != nil {
		return fmt.Errorf("query memory slots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k slotKey
		if err := rows.Scan(&k.bucket, &k.scope, &k.slot); err != nil {
			return fmt.Errorf("scan claim slot: %w", err)
		}
		s.add(k)
	}
	return rows.Err()
}

type claimValue struct {
	slot  string
	value string
}

func nullableString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.Repeat("?,", n-1) + "?"
}

func anyArgs[T any](items []T) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func parseStamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		time.DateOnly,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func validTime(validAt, createdAt string) string {
	for _, raw := range []string{validAt, createdAt} {
		if t, ok := parseStamp(raw); ok {
			return t.Format(time.RFC3339)
		}
	}
	return ""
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
		"SELECT slot_key, value, valid_from FROM claims WHERE memory_id = ? AND valid_from IS NOT NULL",
		memoryID,
	)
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

// putClaimTx keeps at most one claim per memory and slot. A claim from a more
// trusted source (caller, then rule, then llm) is never replaced by a lesser one.
func putClaimTx(
	ctx context.Context,
	tx *sql.Tx,
	memoryID, bucket, scope string,
	authority int,
	c extract.Claim,
	validFrom, source, recordedAt string,
) error {
	var existing string
	err := tx.QueryRowContext(ctx,
		"SELECT source FROM claims WHERE memory_id = ? AND slot_key = ? LIMIT 1",
		memoryID, c.Slot,
	).Scan(&existing)
	switch {
	case err == nil:
		if claimSourceRank[existing] > claimSourceRank[source] {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM claims WHERE memory_id = ? AND slot_key = ?", memoryID, c.Slot); err != nil {
			return fmt.Errorf("replace claim: %w", err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("query existing claim: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO claims (
			memory_id, bucket, scope, slot_key, value, prev_value,
			valid_from, authority, transition, source, recorded_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		memoryID, bucket, scope, c.Slot, c.Value, c.PrevValue,
		nullableString(validFrom), authority, boolToInt(c.Transition), source, recordedAt,
	); err != nil {
		return fmt.Errorf("insert claim: %w", err)
	}
	return nil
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

func (a slotClaim) restates() bool {
	return a.source == "llm" && !a.transition
}

func sameDay(a, b string) bool {
	return len(a) >= 10 && len(b) >= 10 && a[:10] == b[:10]
}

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

func loadSlotTx(ctx context.Context, tx *sql.Tx, k slotKey, now string) ([]slotClaim, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.memory_id, c.value, c.prev_value, c.valid_from,
			c.authority, c.transition, c.source, c.superseded_by, c.valid_to, c.conflict_group
		FROM claims c
		JOIN memories m ON m.id = c.memory_id AND m.bucket = c.bucket AND m.scope = c.scope
		WHERE c.bucket = ? AND c.scope = ? AND c.slot_key = ?
		  AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)
		  AND (m.invalid_at IS NULL OR m.invalid_at = '' OR m.invalid_at > ?)
		  AND (m.archived_at IS NULL OR m.archived_at = '')
		ORDER BY c.id ASC`,
		k.bucket, k.scope, k.slot, now, now,
	)
	if err != nil {
		return nil, fmt.Errorf("query slot claims: %w", err)
	}
	defer rows.Close()

	var out []slotClaim
	for rows.Next() {
		var (
			c             slotClaim
			validFrom     sql.NullString
			transitionInt int
		)
		if err := rows.Scan(
			&c.id, &c.memoryID, &c.value, &c.prevValue, &validFrom, &c.authority,
			&transitionInt, &c.source, &c.supersededBy, &c.validTo, &c.conflictGroup,
		); err != nil {
			return nil, fmt.Errorf("scan slot claim: %w", err)
		}
		c.transition = transitionInt != 0
		c.value = extract.NormalizeValue(c.value)
		c.prevValue = extract.NormalizeValue(c.prevValue)
		c.validFrom = validFrom.String
		out = append(out, c)
	}
	return out, rows.Err()
}

func reconcileSlotTx(ctx context.Context, tx *sql.Tx, k slotKey, now string) error {
	claims, err := loadSlotTx(ctx, tx, k, now)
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
			if p, ok := index[c.supersededBy.Int64]; ok && claims[p].value != c.value &&
				(c.retired || (!claims[p].retired && claims[p].beats(c))) {
				w = p
			}
			by = sql.NullInt64{Int64: claims[w].id, Valid: true}
			validTo = nullableString(claims[w].validFrom)
		}
		if contested[i] {
			conflicts = nullableString(group)
		}
		if by == c.supersededBy && validTo == c.validTo && conflicts == c.conflictGroup {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE claims SET superseded_by = ?, valid_to = ?, conflict_group = ? WHERE id = ?",
			by, validTo, conflicts, c.id,
		); err != nil {
			return fmt.Errorf("update claim state: %w", err)
		}
	}
	return nil
}

func reconcileSlotsTx(ctx context.Context, tx *sql.Tx, slots slotSet, now string) error {
	for _, k := range slots.sorted() {
		if err := reconcileSlotTx(ctx, tx, k, now); err != nil {
			return err
		}
	}
	return nil
}

func syncMemoryClaimsTx(
	ctx context.Context,
	tx *sql.Tx,
	memoryID, bucket, scope, title, content, validFrom, now string,
	keepPrior bool,
) error {
	slots := make(slotSet)
	if err := slots.addMemoryTx(ctx, tx, memoryID); err != nil {
		return err
	}

	prior := make(map[claimValue]string)
	if keepPrior {
		if err := loadPriorValidityTx(ctx, tx, memoryID, prior); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM claims WHERE memory_id = ? AND source = 'rule'", memoryID); err != nil {
		return fmt.Errorf("clear rule claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE claims SET bucket = ?, scope = ? WHERE memory_id = ?", bucket, scope, memoryID); err != nil {
		return fmt.Errorf("realign claims: %w", err)
	}

	claims := slices.DeleteFunc(extract.ExtractClaims(title, content), func(c extract.Claim) bool { return c.Weak })
	if len(claims) > maxClaimsPerMemory {
		claims = claims[:maxClaimsPerMemory]
	}
	for _, c := range claims {
		vf := validFrom
		if prev, ok := prior[claimValue{c.Slot, extract.NormalizeValue(c.Value)}]; ok {
			vf = prev
		}
		if err := putClaimTx(ctx, tx, memoryID, bucket, scope, defaultClaimAuthority, c, vf, "rule", now); err != nil {
			return err
		}
	}

	if err := slots.addMemoryTx(ctx, tx, memoryID); err != nil {
		return err
	}
	return reconcileSlotsTx(ctx, tx, slots, now)
}

func removeMemoryClaimsTx(ctx context.Context, tx *sql.Tx, memoryID string, slots slotSet) error {
	if err := slots.addMemoryTx(ctx, tx, memoryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM claims WHERE memory_id = ?", memoryID); err != nil {
		return fmt.Errorf("delete claims: %w", err)
	}
	return nil
}

// querySearchAnnotationsLocked loads stale_claims, fully-superseded markers,
// and unresolved conflicts for the returned search result IDs. Caller must hold s.mu.
func (s *Store) querySearchAnnotationsLocked(
	ctx context.Context,
	ids []string,
	now string,
) (map[string][]StaleClaim, map[string]bool, []Conflict, error) {
	staleByID := make(map[string][]StaleClaim)
	hasLiveClaim := make(map[string]bool)
	if len(ids) == 0 {
		return staleByID, hasLiveClaim, nil, nil
	}

	idPlaceholders := placeholders(len(ids))
	idArgs := anyArgs(ids)

	// 1. Stale claims: superseded claims on returned memories paired with the current live winner.
	staleArgs := make([]any, 0, len(ids)+2)
	staleArgs = append(staleArgs, idArgs...)
	staleArgs = append(staleArgs, now, now)
	rows, err := s.readDB.QueryContext(ctx, `SELECT c.memory_id, c.id, c.slot_key, c.value, w.value, w.memory_id
		FROM claims c
		CROSS JOIN claims w ON w.bucket = c.bucket AND w.scope = c.scope AND w.slot_key = c.slot_key
			AND w.superseded_by IS NULL AND w.memory_id <> c.memory_id
		CROSS JOIN memories m ON m.id = w.memory_id AND m.bucket = +c.bucket AND m.scope = +c.scope
		WHERE c.superseded_by IS NOT NULL
		  AND c.memory_id IN (`+idPlaceholders+`)
		  AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)
		  AND (m.invalid_at IS NULL OR m.invalid_at = '' OR m.invalid_at > ?)
		  AND (m.archived_at IS NULL OR m.archived_at = '')
		ORDER BY c.memory_id, c.id, w.valid_from DESC, w.authority DESC, w.id DESC`,
		staleArgs...,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query stale claims: %w", err)
	}
	var lastClaimID int64
	for rows.Next() {
		var (
			memID   string
			claimID int64
			sc      StaleClaim
		)
		if err := rows.Scan(&memID, &claimID, &sc.Slot, &sc.Value, &sc.CurrentValue, &sc.SupersededBy); err != nil {
			_ = rows.Close()
			return nil, nil, nil, fmt.Errorf("scan stale claim: %w", err)
		}
		if claimID == lastClaimID || extract.NormalizeValue(sc.Value) == extract.NormalizeValue(sc.CurrentValue) {
			continue
		}
		lastClaimID = claimID
		staleByID[memID] = append(staleByID[memID], sc)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, nil, fmt.Errorf("iterate stale claims: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("close stale claims: %w", err)
	}

	// 2. Check which returned memories still hold at least one live (non-superseded) claim.
	if len(staleByID) > 0 {
		liveRows, err := s.readDB.QueryContext(ctx,
			"SELECT DISTINCT memory_id FROM claims WHERE memory_id IN ("+idPlaceholders+") AND superseded_by IS NULL",
			idArgs...,
		)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("query live claims: %w", err)
		}
		for liveRows.Next() {
			var memID string
			if err := liveRows.Scan(&memID); err != nil {
				_ = liveRows.Close()
				return nil, nil, nil, fmt.Errorf("scan live claim memory_id: %w", err)
			}
			hasLiveClaim[memID] = true
		}
		if err := liveRows.Err(); err != nil {
			_ = liveRows.Close()
			return nil, nil, nil, fmt.Errorf("iterate live claims: %w", err)
		}
		if err := liveRows.Close(); err != nil {
			return nil, nil, nil, fmt.Errorf("close live claims: %w", err)
		}
	}

	// 3. Unresolved conflicts for returned result IDs, deduplicated by slot_key.
	conflictArgs := make([]any, 0, len(ids)+2)
	conflictArgs = append(conflictArgs, idArgs...)
	conflictArgs = append(conflictArgs, now, now)
	cRows, err := s.readDB.QueryContext(ctx, `SELECT c.conflict_group, c.slot_key, c.value, c.memory_id
		FROM claims c
		JOIN memories m ON m.id = c.memory_id AND m.bucket = c.bucket AND m.scope = c.scope
		WHERE c.superseded_by IS NULL
		  AND c.conflict_group IN (
			SELECT DISTINCT conflict_group FROM claims
			WHERE memory_id IN (`+idPlaceholders+`)
			  AND conflict_group IS NOT NULL
			  AND superseded_by IS NULL
		  )
		  AND (m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)
		  AND (m.invalid_at IS NULL OR m.invalid_at = '' OR m.invalid_at > ?)
		  AND (m.archived_at IS NULL OR m.archived_at = '')
		ORDER BY c.slot_key, c.conflict_group, c.id`,
		conflictArgs...,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query conflicts: %w", err)
	}
	var (
		rawConflicts []Conflict
		lastGroup    string
	)
	for cRows.Next() {
		var (
			group, slot string
			val         ConflictValue
		)
		if err := cRows.Scan(&group, &slot, &val.Value, &val.MemoryID); err != nil {
			_ = cRows.Close()
			return nil, nil, nil, fmt.Errorf("scan conflict: %w", err)
		}
		if group != lastGroup {
			rawConflicts = append(rawConflicts, Conflict{Slot: slot})
			lastGroup = group
		}
		rawConflicts[len(rawConflicts)-1].Values = append(rawConflicts[len(rawConflicts)-1].Values, val)
	}
	if err := cRows.Err(); err != nil {
		_ = cRows.Close()
		return nil, nil, nil, fmt.Errorf("iterate conflicts: %w", err)
	}
	if err := cRows.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("close conflicts: %w", err)
	}

	var conflicts []Conflict
	seenSlots := make(map[string]struct{}, len(rawConflicts))
	for _, c := range rawConflicts {
		if len(c.Values) < 2 {
			continue
		}
		firstNorm := extract.NormalizeValue(c.Values[0].Value)
		differs := slices.ContainsFunc(c.Values[1:], func(v ConflictValue) bool {
			return extract.NormalizeValue(v.Value) != firstNorm
		})
		if !differs {
			continue
		}
		if _, dup := seenSlots[c.Slot]; dup {
			continue
		}
		seenSlots[c.Slot] = struct{}{}
		if len(c.Values) > maxConflictValues {
			c.Values = c.Values[:maxConflictValues]
		}
		conflicts = append(conflicts, c)
	}

	return staleByID, hasLiveClaim, conflicts, nil
}
