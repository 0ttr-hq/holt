package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	defaultAuditLimit = 50
	maxAuditLimit     = 500
)

// AuditEntry represents a single row in the audit_log table.
type AuditEntry struct {
	ID            int64          `json:"id"`
	EventType     string         `json:"event_type"`
	MemoryID      string         `json:"memory_id"`
	Caller        string         `json:"caller"`
	Query         string         `json:"query"`
	ResultIDs     []string       `json:"result_ids"`
	ResultCount   int            `json:"result_count"`
	Bucket        string         `json:"bucket"`
	Scope         string         `json:"scope"`
	BeforeTitle   string         `json:"before_title"`
	BeforeContent string         `json:"before_content"`
	AfterTitle    string         `json:"after_title"`
	AfterContent  string         `json:"after_content"`
	Metadata      map[string]any `json:"metadata"`
	CreatedAt     string         `json:"created_at"`
}

// AuditQueryParams configures filtering and pagination for QueryAuditLog.
type AuditQueryParams struct {
	Caller     string
	EventTypes []string
	MemoryID   string
	Bucket     string
	Since      string
	Until      string
	Limit      int
	Offset     int
}

// AuditQueryResponse is returned by QueryAuditLog and GET /audit.
type AuditQueryResponse struct {
	Count   int          `json:"count"`
	Total   int          `json:"total"`
	Offset  int          `json:"offset"`
	Limit   int          `json:"limit"`
	Entries []AuditEntry `json:"entries"`
}

// AccessFrequencyEntry summarizes audit_log activity for a single memory.
type AccessFrequencyEntry struct {
	MemoryID    string `json:"memory_id"`
	AccessCount int    `json:"access_count"`
	LastAccess  string `json:"last_access,omitempty"`
}

const insertAuditSQL = `INSERT INTO audit_log (
	event_type, memory_id, caller, query, result_ids, result_count,
	bucket, scope, before_title, before_content, after_title, after_content,
	metadata, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func encodeAuditEntryArgs(entry AuditEntry) []any {
	createdAt := strings.TrimSpace(entry.CreatedAt)
	if createdAt == "" {
		createdAt = UTCNowISO()
	}

	resultIDsJSON := ""
	if len(entry.ResultIDs) > 0 {
		if raw, err := json.Marshal(entry.ResultIDs); err == nil {
			resultIDsJSON = string(raw)
		}
	}

	metadataJSON := "{}"
	if len(entry.Metadata) > 0 {
		if raw, err := json.Marshal(entry.Metadata); err == nil {
			metadataJSON = string(raw)
		}
	}

	return []any{
		entry.EventType,
		entry.MemoryID,
		entry.Caller,
		entry.Query,
		resultIDsJSON,
		entry.ResultCount,
		entry.Bucket,
		entry.Scope,
		entry.BeforeTitle,
		entry.BeforeContent,
		entry.AfterTitle,
		entry.AfterContent,
		metadataJSON,
		createdAt,
	}
}

// logAuditTx inserts an audit_log entry within an existing transaction.
// Failures are logged as warnings and never fail the primary operation.
func logAuditTx(ctx context.Context, tx *sql.Tx, entry AuditEntry) {
	if tx == nil {
		return
	}
	if _, err := tx.ExecContext(ctx, insertAuditSQL, encodeAuditEntryArgs(entry)...); err != nil {
		slog.Warn("audit log insert failed",
			"event_type", entry.EventType,
			"memory_id", entry.MemoryID,
			"caller", entry.Caller,
			"err", err,
		)
	}
}

// logAudit inserts an audit_log entry outside an existing transaction.
// Failures are logged as warnings and never fail the primary operation.
func (s *Store) logAudit(ctx context.Context, entry AuditEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.db.ExecContext(ctx, insertAuditSQL, encodeAuditEntryArgs(entry)...); err != nil {
		slog.Warn("audit log insert failed",
			"event_type", entry.EventType,
			"memory_id", entry.MemoryID,
			"caller", entry.Caller,
			"err", err,
		)
	}
}

func normalizeAuditTimestamp(raw, field string) (string, error) {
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
	return "", validationErr(field + " must be an RFC3339 timestamp")
}

func decodeResultIDs(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	var ids []string
	if err := json.Unmarshal([]byte(trimmed), &ids); err != nil || ids == nil {
		return []string{}
	}
	return ids
}

func decodeMetadata(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil || meta == nil {
		return map[string]any{}
	}
	return meta
}

// QueryAuditLog retrieves paginated, filtered audit trail entries newest-first.
func (s *Store) QueryAuditLog(ctx context.Context, p AuditQueryParams) (AuditQueryResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return AuditQueryResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}

	since, err := normalizeAuditTimestamp(p.Since, "since")
	if err != nil {
		return AuditQueryResponse{}, err
	}
	until, err := normalizeAuditTimestamp(p.Until, "until")
	if err != nil {
		return AuditQueryResponse{}, err
	}

	limit := p.Limit
	if limit <= 0 {
		limit = defaultAuditLimit
	} else if limit > maxAuditLimit {
		limit = maxAuditLimit
	}

	offset := p.Offset
	if offset < 0 {
		return AuditQueryResponse{}, validationErr("offset must be a non-negative integer")
	}

	var (
		clauses []string
		params  []any
	)
	if caller := strings.TrimSpace(p.Caller); caller != "" {
		clauses = append(clauses, "caller = ?")
		params = append(params, caller)
	}
	if memID := strings.TrimSpace(p.MemoryID); memID != "" {
		clauses = append(clauses, "(memory_id = ? OR (result_ids != '' AND EXISTS (SELECT 1 FROM json_each(result_ids) WHERE value = ?)))")
		params = append(params, memID, memID)
	}
	if bucket != "" {
		clauses = append(clauses, "bucket = ?")
		params = append(params, bucket)
	}
	if since != "" {
		clauses = append(clauses, "created_at >= ?")
		params = append(params, since)
	}
	if until != "" {
		clauses = append(clauses, "created_at <= ?")
		params = append(params, until)
	}

	cleanTypes := make([]string, 0, len(p.EventTypes))
	for _, et := range p.EventTypes {
		if trimmed := strings.TrimSpace(et); trimmed != "" {
			cleanTypes = append(cleanTypes, trimmed)
		}
	}
	if len(cleanTypes) > 0 {
		placeholders := strings.Repeat("?,", len(cleanTypes))
		placeholders = placeholders[:len(placeholders)-1]
		clauses = append(clauses, "event_type IN ("+placeholders+")")
		for _, et := range cleanTypes {
			params = append(params, et)
		}
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var total int
	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM audit_log"+whereSQL,
		params...,
	).Scan(&total); err != nil {
		return AuditQueryResponse{}, fmt.Errorf("count audit_log entries: %w", err)
	}

	selectSQL := `SELECT id, event_type, memory_id, caller, query, result_ids, result_count,
	                     bucket, scope, before_title, before_content, after_title, after_content,
	                     metadata, created_at
	              FROM audit_log` + whereSQL + `
	              ORDER BY created_at DESC, id DESC
	              LIMIT ? OFFSET ?`
	selectParams := append(append([]any{}, params...), limit, offset)

	rows, err := s.db.QueryContext(ctx, selectSQL, selectParams...)
	if err != nil {
		return AuditQueryResponse{}, fmt.Errorf("query audit_log entries: %w", err)
	}
	defer rows.Close()

	entries := make([]AuditEntry, 0)
	for rows.Next() {
		var (
			e             AuditEntry
			resultIDsJSON string
			metadataJSON  string
		)
		if err := rows.Scan(
			&e.ID,
			&e.EventType,
			&e.MemoryID,
			&e.Caller,
			&e.Query,
			&resultIDsJSON,
			&e.ResultCount,
			&e.Bucket,
			&e.Scope,
			&e.BeforeTitle,
			&e.BeforeContent,
			&e.AfterTitle,
			&e.AfterContent,
			&metadataJSON,
			&e.CreatedAt,
		); err != nil {
			return AuditQueryResponse{}, fmt.Errorf("scan audit_log row: %w", err)
		}
		e.ResultIDs = decodeResultIDs(resultIDsJSON)
		e.Metadata = decodeMetadata(metadataJSON)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return AuditQueryResponse{}, fmt.Errorf("iterate audit_log rows: %w", err)
	}

	return AuditQueryResponse{
		Count:   len(entries),
		Total:   total,
		Offset:  offset,
		Limit:   limit,
		Entries: entries,
	}, nil
}

// accessEventTypes are the event types that represent read operations (accesses).
var accessEventTypes = []string{"get", "search", "batch_get"}

// accessEventFilter returns a SQL WHERE clause fragment that restricts to read events.
func accessEventFilter() string {
	return "event_type IN ('get', 'search', 'batch_get')"
}

// AccessFrequency returns the number of read (access) audit_log entries recorded for memoryID.
// It counts get, search, and batch_get events, matching both memory_id and result_ids.
func (s *Store) AccessFrequency(ctx context.Context, memoryID string) (int, error) {
	memID := strings.TrimSpace(memoryID)
	if memID == "" {
		return 0, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var count int
	if err := s.db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM audit_log WHERE "+accessEventFilter()+" AND (memory_id = ? OR (result_ids != '' AND EXISTS (SELECT 1 FROM json_each(result_ids) WHERE value = ?)))",
		memID, memID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count audit_log frequency for %q: %w", memID, err)
	}
	return count, nil
}

// TopAccessedMemories returns memory IDs sorted by their read-access audit_log entry count.
// Only get, search, and batch_get events are counted; writes and deletes are excluded.
func (s *Store) TopAccessedMemories(ctx context.Context, bucket string, limit int, since string) ([]AccessFrequencyEntry, error) {
	bucketClean := strings.TrimSpace(bucket)
	if bucketClean != "" && !IsValidBucket(bucketClean) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}

	sinceNorm, err := normalizeAuditTimestamp(since, "since")
	if err != nil {
		return nil, err
	}

	if limit <= 0 {
		limit = 20
	} else if limit > maxAuditLimit {
		limit = maxAuditLimit
	}

	// Build a WHERE clause for the base audit_log filter (event type, bucket, since).
	baseClauses := []string{accessEventFilter()}
	var params []any
	if bucketClean != "" {
		baseClauses = append(baseClauses, "bucket = ?")
		params = append(params, bucketClean)
	}
	if sinceNorm != "" {
		baseClauses = append(baseClauses, "created_at >= ?")
		params = append(params, sinceNorm)
	}
	baseWhere := strings.Join(baseClauses, " AND ")

	// Use a UNION ALL of two sources:
	// 1) Direct memory_id from get events (memory_id != '')
	// 2) Unpacked result_ids from search/batch_get events via json_each
	// This ensures all access types are counted consistently.
	query := `SELECT mid, COUNT(*) AS access_count, MAX(ts) AS last_access FROM (
	            SELECT memory_id AS mid, created_at AS ts
	            FROM audit_log
	            WHERE ` + baseWhere + ` AND memory_id != ''
	          UNION ALL
	            SELECT je.value AS mid, a.created_at AS ts
	            FROM audit_log a, json_each(a.result_ids) je
	            WHERE ` + baseWhere + ` AND a.memory_id = '' AND a.result_ids != '' AND a.result_ids != '[]'
	          )
	          GROUP BY mid
	          ORDER BY access_count DESC, last_access DESC, mid ASC
	          LIMIT ?`
	// Params are used twice (once per UNION branch), so duplicate them.
	branchParams := make([]any, len(params))
	copy(branchParams, params)
	params = append(params, branchParams...)
	params = append(params, limit)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, fmt.Errorf("query top accessed memories: %w", err)
	}
	defer rows.Close()

	entries := make([]AccessFrequencyEntry, 0)
	for rows.Next() {
		var e AccessFrequencyEntry
		if err := rows.Scan(&e.MemoryID, &e.AccessCount, &e.LastAccess); err != nil {
			return nil, fmt.Errorf("scan top accessed memory: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate top accessed memories: %w", err)
	}
	return entries, nil
}
