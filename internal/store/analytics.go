package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// AnalyticsParams configures a GET /analytics request.
type AnalyticsParams struct {
	Bucket string
	Scope  string
	Since  string
	Limit  int
}

// MemoryMetric summarizes a memory in analytics rankings.
type MemoryMetric struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// EntityMetric summarizes an entity's linkage count across active memories.
type EntityMetric struct {
	CanonicalName string `json:"canonical_name"`
	EntityType    string `json:"entity_type"`
	MemoryCount   int    `json:"memory_count"`
}

// AccessLogEntry represents a recorded access event.
type AccessLogEntry struct {
	ID         int64  `json:"id"`
	MemoryID   string `json:"memory_id"`
	Action     string `json:"action"`
	Query      string `json:"query"`
	Caller     string `json:"caller"`
	AccessedAt string `json:"accessed_at"`
}

// LoRACandidate includes full memory content and frequency/evidence signals for
// nightly LoRA consolidation pipelines.
type LoRACandidate struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Kind            string   `json:"kind"`
	Title           string   `json:"title"`
	Content         string   `json:"content"`
	Tags            []string `json:"tags"`
	SourceHarness   string   `json:"source_harness"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	ProofCount      int      `json:"proof_count"`
	PriorityScore   int      `json:"priority_score"`
	LastAccessedAt  *string  `json:"last_accessed_at"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

// AnalyticsResponse is returned by GET /analytics.
type AnalyticsResponse struct {
	TotalMemories   int              `json:"total_memories"`
	SupersededCount int              `json:"superseded_count"`
	TotalAccesses   int              `json:"total_accesses"`
	EntityCount     int              `json:"entity_count"`
	ByBucket        map[string]int   `json:"by_bucket"`
	ByScope         map[string]int   `json:"by_scope"`
	ByKind          map[string]int   `json:"by_kind"`
	TopEntities     []EntityMetric   `json:"top_entities"`
	TopAccessed     []MemoryMetric   `json:"top_accessed"`
	TopOccurrences  []MemoryMetric   `json:"top_occurrences"`
	RecentAccesses  []AccessLogEntry `json:"recent_accesses"`
	LoRACandidates  []LoRACandidate  `json:"lora_candidates"`
}

func normalizeSince(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	return "", validationErr("since must be an ISO-8601 UTC timestamp")
}

// Analytics aggregates memory counts, entity linkage stats, access telemetry,
// and LoRA training candidates over active memories.
func (s *Store) Analytics(ctx context.Context, p AnalyticsParams) (AnalyticsResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return AnalyticsResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	scope := strings.TrimSpace(p.Scope)
	since, err := normalizeSince(p.Since)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}

	nowISO := UTCNowISO()
	activeWhereSQL, activeWhereParams := buildFilterWhereClause(bucket, scope, false)
	activeWhereSQL += expiryFilter()
	activeWhereParams = append(activeWhereParams, nowISO)
	allWhereSQL, allWhereParams := buildWhereClause(bucket, scope)
	allWhereSQL += expiryFilter()
	allWhereParams = append(allWhereParams, nowISO)

	resp := AnalyticsResponse{
		ByBucket:       make(map[string]int),
		ByScope:        make(map[string]int),
		ByKind:         make(map[string]int),
		TopEntities:    make([]EntityMetric, 0),
		TopAccessed:    make([]MemoryMetric, 0),
		TopOccurrences: make([]MemoryMetric, 0),
		RecentAccesses: make([]AccessLogEntry, 0),
		LoRACandidates: make([]LoRACandidate, 0),
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories m WHERE 1=1"+activeWhereSQL,
		activeWhereParams...,
	).Scan(&resp.TotalMemories); err != nil {
		return AnalyticsResponse{}, fmt.Errorf("count analytics memories: %w", err)
	}

	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM memories m WHERE m.superseded_by IS NOT NULL"+allWhereSQL,
		allWhereParams...,
	).Scan(&resp.SupersededCount); err != nil {
		return AnalyticsResponse{}, fmt.Errorf("count superseded memories: %w", err)
	}

	accessJoin, accessWhere, accessParams := buildAccessFilter(bucket, scope, since)
	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM access_log a "+accessJoin+" WHERE 1=1"+accessWhere,
		accessParams...,
	).Scan(&resp.TotalAccesses); err != nil {
		return AnalyticsResponse{}, fmt.Errorf("count analytics accesses: %w", err)
	}

	if err := s.queryGroupCountsLocked(
		ctx,
		"SELECT m.bucket, COUNT(*) FROM memories m WHERE 1=1"+activeWhereSQL+" GROUP BY m.bucket",
		activeWhereParams,
		resp.ByBucket,
	); err != nil {
		return AnalyticsResponse{}, err
	}

	if err := s.queryGroupCountsLocked(
		ctx,
		"SELECT m.scope, COUNT(*) FROM memories m WHERE 1=1"+activeWhereSQL+" GROUP BY m.scope",
		activeWhereParams,
		resp.ByScope,
	); err != nil {
		return AnalyticsResponse{}, err
	}

	if err := s.queryGroupCountsLocked(
		ctx,
		"SELECT m.kind, COUNT(*) FROM memories m WHERE 1=1"+activeWhereSQL+" GROUP BY m.kind",
		activeWhereParams,
		resp.ByKind,
	); err != nil {
		return AnalyticsResponse{}, err
	}

	entityCount, err := s.queryEntityCountLocked(ctx, bucket)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.EntityCount = entityCount

	topEntities, err := s.queryTopEntitiesLocked(ctx, activeWhereSQL, activeWhereParams, limit)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.TopEntities = topEntities

	topAccessed, err := s.queryMemoryMetricsLocked(
		ctx,
		activeWhereSQL,
		activeWhereParams,
		"ORDER BY m.access_count DESC, m.updated_at DESC",
		limit,
	)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.TopAccessed = topAccessed

	topOcc, err := s.queryMemoryMetricsLocked(
		ctx,
		activeWhereSQL,
		activeWhereParams,
		"ORDER BY m.occurrence_count DESC, m.updated_at DESC",
		limit,
	)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.TopOccurrences = topOcc

	recent, err := s.queryRecentAccessesLocked(ctx, accessJoin, accessWhere, accessParams, limit)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.RecentAccesses = recent

	candidates, err := s.queryLoRACandidatesLocked(ctx, activeWhereSQL, activeWhereParams, limit)
	if err != nil {
		return AnalyticsResponse{}, err
	}
	resp.LoRACandidates = candidates

	return resp, nil
}

func (s *Store) queryEntityCountLocked(ctx context.Context, bucket string) (int, error) {
	var (
		sqlQuery string
		args     []any
	)
	if bucket != "" {
		sqlQuery = "SELECT COUNT(*) FROM entities WHERE bucket = ?"
		args = append(args, bucket)
	} else {
		sqlQuery = "SELECT COUNT(*) FROM entities"
	}
	var cnt int
	if err := s.db.QueryRowContext(ctx, sqlQuery, args...).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count analytics entities: %w", err)
	}
	return cnt, nil
}

func (s *Store) queryTopEntitiesLocked(
	ctx context.Context,
	activeWhereSQL string,
	activeWhereParams []any,
	limit int,
) ([]EntityMetric, error) {
	sqlQuery := `SELECT e.canonical_name, e.entity_type, COUNT(DISTINCT me.memory_id) AS mem_cnt
	             FROM entities e
	             JOIN memory_entities me ON me.entity_id = e.id
	             JOIN memories m ON m.id = me.memory_id
	             WHERE 1=1` + activeWhereSQL + `
	             GROUP BY e.id, e.canonical_name, e.entity_type
	             ORDER BY mem_cnt DESC, e.canonical_name ASC
	             LIMIT ?`
	args := append(append([]any{}, activeWhereParams...), limit)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query top entities: %w", err)
	}
	defer rows.Close()

	items := make([]EntityMetric, 0)
	for rows.Next() {
		var em EntityMetric
		if err := rows.Scan(&em.CanonicalName, &em.EntityType, &em.MemoryCount); err != nil {
			return nil, fmt.Errorf("scan top entity: %w", err)
		}
		items = append(items, em)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate top entities: %w", err)
	}
	return items, nil
}

func buildAccessFilter(bucket, scope, since string) (string, string, []any) {
	var (
		join    string
		clauses []string
		params  []any
	)
	if bucket != "" || scope != "" {
		join = "JOIN memories m ON m.id = a.memory_id"
		if bucket != "" {
			clauses = append(clauses, "m.bucket = ?")
			params = append(params, bucket)
		}
		if scope != "" {
			clauses = append(clauses, "m.scope = ?")
			params = append(params, scope)
		}
	}
	if since != "" {
		clauses = append(clauses, "a.accessed_at >= ?")
		params = append(params, since)
	}
	if len(clauses) == 0 {
		return join, "", params
	}
	return join, " AND " + strings.Join(clauses, " AND "), params
}

func (s *Store) queryGroupCountsLocked(ctx context.Context, sqlQuery string, params []any, dst map[string]int) error {
	rows, err := s.db.QueryContext(ctx, sqlQuery, params...)
	if err != nil {
		return fmt.Errorf("query group counts: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			key   string
			count int
		)
		if err := rows.Scan(&key, &count); err != nil {
			return fmt.Errorf("scan group count: %w", err)
		}
		dst[key] = count
	}
	return rows.Err()
}

func (s *Store) queryMemoryMetricsLocked(
	ctx context.Context,
	whereSQL string,
	whereParams []any,
	orderSQL string,
	limit int,
) ([]MemoryMetric, error) {
	sqlQuery := `SELECT ` + memorySelectColsAliased + `
	             FROM memories m
	             WHERE 1=1` + whereSQL + " " + orderSQL + " LIMIT ?"
	args := append(append([]any{}, whereParams...), limit)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query memory metrics: %w", err)
	}
	defer rows.Close()

	items := make([]MemoryMetric, 0)
	for rows.Next() {
		m, err := scanMemoryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory metric: %w", err)
		}
		items = append(items, MemoryMetric{
			ID:              m.ID,
			Bucket:          m.Bucket,
			Scope:           m.Scope,
			Title:           m.Title,
			Tags:            m.Tags,
			SourceHarness:   m.SourceHarness,
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
			LastAccessedAt:  m.LastAccessedAt,
			UpdatedAt:       m.UpdatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory metrics: %w", err)
	}
	return items, nil
}

func (s *Store) queryRecentAccessesLocked(
	ctx context.Context,
	accessJoin, accessWhere string,
	accessParams []any,
	limit int,
) ([]AccessLogEntry, error) {
	sqlQuery := `SELECT a.id, a.memory_id, a.action, a.query, a.caller, a.accessed_at
	             FROM access_log a ` + accessJoin + `
	             WHERE 1=1` + accessWhere + `
	             ORDER BY a.accessed_at DESC, a.id DESC
	             LIMIT ?`
	args := append(append([]any{}, accessParams...), limit)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query recent accesses: %w", err)
	}
	defer rows.Close()

	entries := make([]AccessLogEntry, 0)
	for rows.Next() {
		var e AccessLogEntry
		if err := rows.Scan(&e.ID, &e.MemoryID, &e.Action, &e.Query, &e.Caller, &e.AccessedAt); err != nil {
			return nil, fmt.Errorf("scan access_log row: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate access_log rows: %w", err)
	}
	return entries, nil
}

func (s *Store) queryLoRACandidatesLocked(
	ctx context.Context,
	whereSQL string,
	whereParams []any,
	limit int,
) ([]LoRACandidate, error) {
	sqlQuery := `SELECT ` + memorySelectColsAliased + `,
	                    (SELECT COUNT(*)
	                     FROM memory_evidence ev
	                     WHERE ev.target_id = m.id
	                       AND ev.relation IN ('supports', 'derived_from', 'merged_from')
	                    ) AS proof_count
	             FROM memories m
	             WHERE 1=1` + whereSQL + `
	             ORDER BY (m.access_count + m.occurrence_count + proof_count) DESC, m.updated_at DESC
	             LIMIT ?`
	args := append(append([]any{}, whereParams...), limit)

	rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query lora candidates: %w", err)
	}
	defer rows.Close()

	candidates := make([]LoRACandidate, 0)
	for rows.Next() {
		var (
			m              Memory
			tagsJSON       string
			occurredStart  sql.NullString
			occurredEnd    sql.NullString
			supersededBy   sql.NullString
			lastAccessedAt sql.NullString
			expiresAt      sql.NullString
			proofCount     int
		)
		if err := rows.Scan(
			&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
			&m.SourceHarness, &m.Kind, &occurredStart, &occurredEnd, &supersededBy,
			&m.OccurrenceCount, &m.AccessCount, &lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt,
			&proofCount,
		); err != nil {
			return nil, fmt.Errorf("scan lora candidate: %w", err)
		}
		m.Tags = decodeTags(tagsJSON)
		applyNullStrings(&m, occurredStart, occurredEnd, supersededBy, lastAccessedAt, expiresAt)
		candidates = append(candidates, LoRACandidate{
			ID:              m.ID,
			Bucket:          m.Bucket,
			Scope:           m.Scope,
			Kind:            m.Kind,
			Title:           m.Title,
			Content:         m.Content,
			Tags:            m.Tags,
			SourceHarness:   m.SourceHarness,
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
			ProofCount:      proofCount,
			PriorityScore:   m.AccessCount + m.OccurrenceCount + proofCount,
			LastAccessedAt:  m.LastAccessedAt,
			CreatedAt:       m.CreatedAt,
			UpdatedAt:       m.UpdatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lora candidates: %w", err)
	}
	return candidates, nil
}
