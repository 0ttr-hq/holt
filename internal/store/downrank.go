package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const domainTagPrefix = "domain:"

// DownrankInput contains the fields for recording a domain-scoped downrank
// signal against an existing memory.
type DownrankInput struct {
	MemoryID string
	Domain   string
	Weight   *float64
	Reason   string
	Caller   string
}

// DownrankRecord represents a persisted domain-scoped downrank entry.
type DownrankRecord struct {
	MemoryID  string   `json:"memory_id"`
	Domain    string   `json:"domain"`
	Count     int      `json:"count"`
	Weight    *float64 `json:"weight,omitempty"`
	Reason    string   `json:"reason"`
	Caller    string   `json:"caller"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
}

type downrankEntry struct {
	count  int
	weight *float64
}

func envDownrankWeight(key string, fallback float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
	if err != nil || validateDownrankWeight(f) != nil {
		return fallback
	}
	return f
}

func normalizeDomainTag(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, domainTagPrefix) {
		return "", validationErr("domain must start with 'domain:'")
	}
	suffix := trimmed[len(domainTagPrefix):]
	if suffix == "" {
		return "", validationErr("domain must include a non-empty tag after 'domain:'")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			return "", validationErr("domain must not contain whitespace")
		}
	}
	return trimmed, nil
}

func validateDownrankWeight(w float64) error {
	if w <= 0 || w >= 1 || math.IsNaN(w) || math.IsInf(w, 0) {
		return validationErr("downrank_weight must be a finite number strictly between 0 and 1")
	}
	return nil
}

// DownrankMemory records or increments a domain-scoped negative-signal penalty
// for an existing memory. Downranking does not modify or delete the memory and
// is allowed even when the memory is pinned or correction-locked.
func (s *Store) DownrankMemory(ctx context.Context, in DownrankInput) (DownrankRecord, error) {
	memID := strings.TrimSpace(in.MemoryID)
	if memID == "" {
		return DownrankRecord{}, validationErr("memory_id is required")
	}
	domain, err := normalizeDomainTag(in.Domain)
	if err != nil {
		return DownrankRecord{}, err
	}
	var weightArg any
	if in.Weight != nil {
		if err := validateDownrankWeight(*in.Weight); err != nil {
			return DownrankRecord{}, err
		}
		weightArg = *in.Weight
	}
	reason := strings.TrimSpace(in.Reason)
	caller := strings.TrimSpace(in.Caller)

	s.mu.Lock()
	defer s.mu.Unlock()

	var exists int
	if err := s.db.QueryRowContext(ctx, "SELECT 1 FROM memories WHERE id = ?", memID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DownrankRecord{}, ErrNotFound
		}
		return DownrankRecord{}, fmt.Errorf("check memory existence for downrank: %w", err)
	}

	now := s.now().UTC().Format(time.RFC3339)

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO memory_downranks (memory_id, domain_tag, count, weight, reason, caller, created_at, updated_at)
		VALUES (?, ?, 1, ?, ?, ?, ?, ?)
		ON CONFLICT(memory_id, domain_tag) DO UPDATE SET
			count = memory_downranks.count + 1,
			weight = CASE WHEN excluded.weight IS NOT NULL THEN excluded.weight ELSE memory_downranks.weight END,
			reason = CASE WHEN excluded.reason != '' THEN excluded.reason ELSE memory_downranks.reason END,
			caller = excluded.caller,
			updated_at = excluded.updated_at
	`, memID, domain, weightArg, reason, caller, now, now)
	if err != nil {
		return DownrankRecord{}, fmt.Errorf("upsert memory downrank: %w", err)
	}

	var (
		rec    DownrankRecord
		weight sql.NullFloat64
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT memory_id, domain_tag, count, weight, reason, caller, created_at, updated_at
		FROM memory_downranks
		WHERE memory_id = ? AND domain_tag = ?
	`, memID, domain).Scan(
		&rec.MemoryID, &rec.Domain, &rec.Count, &weight,
		&rec.Reason, &rec.Caller, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return DownrankRecord{}, fmt.Errorf("read upserted memory downrank: %w", err)
	}
	if weight.Valid {
		w := weight.Float64
		rec.Weight = &w
	}
	return rec, nil
}

// ClearDownrank deletes a domain-scoped downrank entry for memoryID and domain.
// It returns true if a row was removed.
func (s *Store) ClearDownrank(ctx context.Context, memoryID, domain string) (bool, error) {
	memID := strings.TrimSpace(memoryID)
	if memID == "" {
		return false, validationErr("memory_id is required")
	}
	normDomain, err := normalizeDomainTag(domain)
	if err != nil {
		return false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.ExecContext(
		ctx,
		"DELETE FROM memory_downranks WHERE memory_id = ? AND domain_tag = ?",
		memID, normDomain,
	)
	if err != nil {
		return false, fmt.Errorf("delete memory downrank: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("downrank rows affected: %w", err)
	}
	return affected > 0, nil
}

// ListDownranks returns persisted downrank records optionally filtered by
// memoryID and/or domain, ordered by updated_at DESC, memory_id ASC, domain_tag ASC.
func (s *Store) ListDownranks(ctx context.Context, memoryID, domain string) ([]DownrankRecord, error) {
	memID := strings.TrimSpace(memoryID)
	normDomain := ""
	if strings.TrimSpace(domain) != "" {
		var err error
		normDomain, err = normalizeDomainTag(domain)
		if err != nil {
			return nil, err
		}
	}

	var clauses []string
	var args []any
	if memID != "" {
		clauses = append(clauses, "memory_id = ?")
		args = append(args, memID)
	}
	if normDomain != "" {
		clauses = append(clauses, "domain_tag = ?")
		args = append(args, normDomain)
	}

	query := `SELECT memory_id, domain_tag, count, weight, reason, caller, created_at, updated_at
	          FROM memory_downranks`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC, memory_id ASC, domain_tag ASC"

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list memory downranks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := []DownrankRecord{}
	for rows.Next() {
		var (
			rec    DownrankRecord
			weight sql.NullFloat64
		)
		if err := rows.Scan(
			&rec.MemoryID, &rec.Domain, &rec.Count, &weight,
			&rec.Reason, &rec.Caller, &rec.CreatedAt, &rec.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan memory downrank: %w", err)
		}
		if weight.Valid {
			w := weight.Float64
			rec.Weight = &w
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory downranks: %w", err)
	}
	return records, nil
}

func (s *Store) loadDownranksForDomainLocked(ctx context.Context, domain string) (map[string]downrankEntry, error) {
	if domain == "" {
		return nil, nil
	}
	rows, err := s.readDB.QueryContext(
		ctx,
		"SELECT memory_id, count, weight FROM memory_downranks WHERE domain_tag = ?",
		domain,
	)
	if err != nil {
		return nil, fmt.Errorf("query memory downranks for domain %q: %w", domain, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]downrankEntry)
	for rows.Next() {
		var (
			memID  string
			count  int
			weight sql.NullFloat64
		)
		if err := rows.Scan(&memID, &count, &weight); err != nil {
			return nil, fmt.Errorf("scan memory downrank for domain %q: %w", domain, err)
		}
		entry := downrankEntry{count: count}
		if weight.Valid {
			w := weight.Float64
			entry.weight = &w
		}
		out[memID] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory downranks for domain %q: %w", domain, err)
	}
	return out, nil
}
