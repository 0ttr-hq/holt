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
	maxEntitiesPerMemory   = 200
	maxClaimsPerMemory     = 200
	maxCausalRefsPerMemory = 20
)

const (
	authoritySystem   = 4
	authorityUser     = 3
	authorityInferred = 1
)

func parseAuthority(raw string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "system":
		return authoritySystem, nil
	case "", "user", "verified":
		return authorityUser, nil
	case "inferred":
		return authorityInferred, nil
	}
	return 0, validationErr("authority must be one of system, verified, user, inferred")
}

func authorityLabel(level int) string {
	switch {
	case level >= authoritySystem:
		return "system"
	case level <= authorityInferred:
		return "inferred"
	}
	return ""
}

func parseStamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", time.DateOnly,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func normalizeOccurredAt(raw *string) (string, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return "", nil
	}
	trimmed := strings.TrimSpace(*raw)
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC().Format(time.RFC3339), nil
		}
	}
	return "", validationErr("occurred_at must be an RFC3339 timestamp or a YYYY-MM-DD date")
}

func validTime(occurredAt, createdAt string) string {
	for _, raw := range []string{occurredAt, createdAt} {
		if t, ok := parseStamp(raw); ok {
			return t.Format(time.RFC3339)
		}
	}
	return ""
}

func nullable(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

type slotKey struct{ bucket, scope, slot string }

type slotSet map[slotKey]struct{}

func (s slotSet) add(k slotKey) { s[k] = struct{}{} }

func (s slotSet) merge(other slotSet) {
	for k := range other {
		s.add(k)
	}
}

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

func (s slotSet) scan(rows *sql.Rows) error {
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

func (s slotSet) addMemoryTx(ctx context.Context, tx *sql.Tx, memoryID string) error {
	rows, err := tx.QueryContext(ctx,
		"SELECT bucket, scope, slot_key FROM claims WHERE memory_id = ?", memoryID)
	if err != nil {
		return fmt.Errorf("query memory slots: %w", err)
	}
	return s.scan(rows)
}

type idSet map[string]struct{}

func (s idSet) add(ids ...string) {
	for _, id := range ids {
		s[id] = struct{}{}
	}
}

func (s idSet) merge(other idSet) {
	for id := range other {
		s.add(id)
	}
}

func (s idSet) has(id string) bool {
	_, ok := s[id]
	return ok
}

func (s idSet) sorted() []string {
	out := make([]string, 0, len(s))
	for id := range s {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryIDs(ctx context.Context, q queryer, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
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

type claimValue struct{ slot, value string }

type deriveInput struct {
	id, bucket, scope, title, content string
	tags                              []string
	authority                         int
	validFrom                         string
	keepPrior                         bool
	prior                             map[claimValue]string
	textChanged, moved                bool
	outboundOnly                      bool
}

// deriveTx replaces the rows extracted from one memory. Claims added by other
// sources survive unless the text they described has changed.
func deriveTx(ctx context.Context, tx *sql.Tx, in deriveInput, slots slotSet, refresh idSet) error {
	if err := slots.addMemoryTx(ctx, tx, in.id); err != nil {
		return err
	}
	refresh.add(in.id)

	prior := make(map[claimValue]string)
	if in.keepPrior {
		for k, v := range in.prior {
			prior[k] = v
		}
		if err := loadPriorValidityTx(ctx, tx, in.id, prior); err != nil {
			return err
		}
	}

	deleteClaims := "DELETE FROM claims WHERE memory_id = ? AND source = 'rule'"
	if in.textChanged {
		deleteClaims = "DELETE FROM claims WHERE memory_id = ?"
	}
	if _, err := tx.ExecContext(ctx, deleteClaims, in.id); err != nil {
		return fmt.Errorf("clear claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE claims SET bucket = ?, scope = ?, authority = CASE source WHEN 'llm' THEN ? ELSE ? END WHERE memory_id = ?",
		in.bucket, in.scope, min(in.authority, authorityInferred), in.authority, in.id); err != nil {
		return fmt.Errorf("realign claims: %w", err)
	}
	if err := raiseGroundedClaimsTx(ctx, tx, in); err != nil {
		return err
	}

	claims := slices.DeleteFunc(extract.Claims(in.title, in.content), func(c extract.Claim) bool { return c.Weak })
	if len(claims) > maxClaimsPerMemory {
		claims = claims[:maxClaimsPerMemory]
	}
	for _, c := range claims {
		validFrom := in.validFrom
		if prev, ok := prior[claimValue{c.Slot, extract.NormalizeValue(c.Value)}]; ok {
			validFrom = prev
		}
		if err := putClaimTx(ctx, tx, in, c, validFrom, "rule"); err != nil {
			return err
		}
	}
	if err := slots.addMemoryTx(ctx, tx, in.id); err != nil {
		return err
	}

	if err := replaceEntitiesTx(ctx, tx, in); err != nil {
		return err
	}
	if err := deriveEdgesTx(ctx, tx, in, slots, refresh); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE memories SET salience = ? WHERE id = ?",
		extract.Salience(in.title+"\n"+in.content, in.tags), in.id); err != nil {
		return fmt.Errorf("store salience: %w", err)
	}
	return nil
}

func (s *Store) deriveWriteTx(ctx context.Context, tx *sql.Tx, in deriveInput, supersedes []string, edges []causalEdge) error {
	var hash sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT derived_hash FROM memories WHERE id = ?", in.id).Scan(&hash); err != nil {
		return fmt.Errorf("query derived text: %w", err)
	}
	if hash.Valid && hash.String != textHash(in.title, in.content) {
		in.textChanged = true
	}
	ok := guarded(ctx, tx, "derive", in.id, func() error {
		slots := make(slotSet)
		refresh := make(idSet)
		if err := deriveTx(ctx, tx, in, slots, refresh); err != nil {
			return err
		}
		if err := restoreEdgesTx(ctx, tx, edges, slots, refresh); err != nil {
			return err
		}
		if err := supersedeByCallerTx(ctx, tx, in, supersedes, slots, refresh); err != nil {
			return err
		}
		if err := settleTx(ctx, tx, slots, refresh); err != nil {
			return err
		}
		return markDerivedTx(ctx, tx, in)
	})
	if !ok {
		guarded(ctx, tx, "supersede", in.id, func() error {
			refresh := make(idSet)
			if err := supersedeByCallerTx(ctx, tx, in, supersedes, make(slotSet), refresh); err != nil {
				return err
			}
			return settleTx(ctx, tx, nil, refresh)
		})
		return markUnderivedTx(ctx, tx, in.id)
	}
	return nil
}

func replaceEntitiesTx(ctx context.Context, tx *sql.Tx, in deriveInput) error {
	if err := removeEntityLinksTx(ctx, tx, in.id); err != nil {
		return err
	}
	entities := extract.Entities(in.title+"\n"+in.content, in.tags)
	if len(entities) > maxEntitiesPerMemory {
		entities = entities[:maxEntitiesPerMemory]
	}
	for _, e := range entities {
		if _, err := tx.ExecContext(ctx, `INSERT INTO entities (bucket, name, kind) VALUES (?, ?, ?)
			ON CONFLICT(bucket, name) DO UPDATE SET kind = excluded.kind
			WHERE entities.kind = 'tag' AND excluded.kind <> 'tag'`, in.bucket, e.Name, e.Kind); err != nil {
			return fmt.Errorf("upsert entity: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO memory_entities (memory_id, entity_id)
			SELECT ?, id FROM entities WHERE bucket = ? AND name = ?`, in.id, in.bucket, e.Name); err != nil {
			return fmt.Errorf("link entity: %w", err)
		}
	}
	return nil
}

func removeEntityLinksTx(ctx context.Context, tx *sql.Tx, memoryID string) error {
	linked, err := queryIDs(ctx, tx, "SELECT entity_id FROM memory_entities WHERE memory_id = ?", memoryID)
	if err != nil {
		return fmt.Errorf("query entity links: %w", err)
	}
	if len(linked) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memory_entities WHERE memory_id = ?", memoryID); err != nil {
		return fmt.Errorf("delete entity links: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entities WHERE id IN (`+placeholders(len(linked))+`)
		AND NOT EXISTS (SELECT 1 FROM memory_entities me WHERE me.entity_id = entities.id)`,
		anyArgs(linked)...); err != nil {
		return fmt.Errorf("delete unused entities: %w", err)
	}
	return nil
}

// removeDerivedTx deletes every derived row of a memory and records which slots
// and memories need to be settled once the memory row itself is gone.
func removeDerivedTx(ctx context.Context, tx *sql.Tx, memoryID string, slots slotSet, refresh idSet) error {
	if err := slots.addMemoryTx(ctx, tx, memoryID); err != nil {
		return err
	}
	targets, err := callerTargetsTx(ctx, tx, memoryID)
	if err != nil {
		return err
	}
	for _, id := range targets {
		refresh.add(id)
		if err := slots.addMemoryTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if err := removeEntityLinksTx(ctx, tx, memoryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM claims WHERE memory_id = ?", memoryID); err != nil {
		return fmt.Errorf("delete claims: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM statement_links WHERE old_memory_id = ? OR new_memory_id = ?", memoryID, memoryID); err != nil {
		return fmt.Errorf("delete statement links: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM causal_edges WHERE src_memory_id = ? OR dst_memory_id = ?", memoryID, memoryID); err != nil {
		return fmt.Errorf("delete causal edges: %w", err)
	}
	return nil
}

func removeMemoryRowTx(ctx context.Context, tx *sql.Tx, memoryID string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories WHERE id = ?", memoryID); err != nil {
		return fmt.Errorf("delete memory: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM memories_fts WHERE memory_id = ?", memoryID); err != nil {
		return fmt.Errorf("delete fts row: %w", err)
	}
	return nil
}

// ListUnenriched returns unexpired memories whose current text has not been
// marked by MarkEnriched, oldest update first. An empty bucket means all.
func (s *Store) ListUnenriched(ctx context.Context, bucket string, limit int) ([]Memory, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}
	if limit < 1 {
		limit = 1
	}
	whereSQL, args := buildWhereClause(bucket, "")
	args = append(args, UTCNowISO(), limit)

	s.mu.RLock()
	defer s.mu.RUnlock()

	return queryMemories(ctx, s.db, `SELECT `+memoryColumns+` FROM memories m
		WHERE m.enriched_at IS NULL`+whereSQL+expiryFilter()+`
		ORDER BY m.updated_at ASC, m.id ASC LIMIT ?`, args...)
}

// MarkEnriched records that a memory's text as of updatedAt has been enriched.
// It returns false when the memory is gone or has been updated since.
func (s *Store) MarkEnriched(ctx context.Context, id, updatedAt string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(ctx, "UPDATE memories SET enriched_at = ? WHERE id = ? AND updated_at = ?",
		UTCNowISO(), strings.TrimSpace(id), updatedAt)
	if err != nil {
		return false, fmt.Errorf("mark enriched: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check enriched rows affected: %w", err)
	}
	return n > 0, nil
}

const memoryColumns = `m.id, m.bucket, m.scope, m.title, m.content, m.tags_json,
	m.source_harness, m.occurrence_count, m.access_count,
	m.last_accessed_at, m.created_at, m.updated_at, m.expires_at`

func queryMemories(ctx context.Context, q queryer, query string, args ...any) ([]Memory, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query memories: %w", err)
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		m, err := scanMemoryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func loadMemoryTx(ctx context.Context, tx *sql.Tx, id string) (Memory, error) {
	m, err := scanMemoryRow(tx.QueryRowContext(ctx, "SELECT "+memoryColumns+" FROM memories m WHERE m.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Memory{}, ErrNotFound
	}
	if err != nil {
		return Memory{}, fmt.Errorf("query memory %q: %w", id, err)
	}
	return m, nil
}
