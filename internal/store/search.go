package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/vector"
)

const summaryMaxRunes = 160

var tokenRE = regexp.MustCompile(`[0-9A-Za-z_]+`)

// BuildFTSQuery converts arbitrary user text into a safe SQLite FTS5 OR query.
func BuildFTSQuery(raw string) string {
	tokens := tokenRE.FindAllString(raw, -1)
	if len(tokens) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(tokens))
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		parts = append(parts, `"`+tok+`"`)
	}
	return strings.Join(parts, " OR ")
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

// MakeSummary collapses whitespace and truncates content to summaryMaxRunes runes.
func MakeSummary(content string) string {
	collapsed := strings.Join(strings.Fields(content), " ")
	if utf8.RuneCountInString(collapsed) <= summaryMaxRunes {
		return collapsed
	}
	runes := []rune(collapsed)
	return string(runes[:summaryMaxRunes]) + "..."
}

// SearchParams configures a GET /memories/search query.
type SearchParams struct {
	Query            string
	Bucket           string
	Namespace        string
	Scope            string
	Limit            int
	Caller           string
	SortByImportance bool
	ImportanceBoost  float64
}

// SearchResult is a single scored memory returned by GET /memories/search.
type SearchResult struct {
	ID            string   `json:"id"`
	Bucket        string   `json:"bucket"`
	Namespace     string   `json:"namespace"`
	Scope         string   `json:"scope"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Tags          []string `json:"tags"`
	SourceHarness string   `json:"source_harness"`
	Importance    float64  `json:"importance"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	Score         float64  `json:"score"`
	FTSScore      float64  `json:"fts_score"`
	VectorScore   float64  `json:"vector_score"`
}

// SearchResponse is returned by GET /memories/search.
type SearchResponse struct {
	Query   string         `json:"query"`
	Mode    string         `json:"mode"`
	Count   int            `json:"count"`
	Results []SearchResult `json:"results"`
}

// IndexParams configures a Phase 1 GET /memories/index query.
type IndexParams struct {
	Query     string
	Bucket    string
	Namespace string
	Scope     string
	Tag       string
	Limit     int
	Offset    int
}

// IndexItem is a lightweight memory summary returned by GET /memories/index.
type IndexItem struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Namespace       string   `json:"namespace"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Summary         string   `json:"summary"`
	SourceHarness   string   `json:"source_harness"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	Importance      float64  `json:"importance"`
	UpdatedAt       string   `json:"updated_at"`
	Score           *float64 `json:"score,omitempty"`
}

// IndexResponse is returned by GET /memories/index.
type IndexResponse struct {
	Query  string      `json:"query"`
	Mode   string      `json:"mode"`
	Count  int         `json:"count"`
	Total  int         `json:"total"`
	Offset int         `json:"offset"`
	Limit  int         `json:"limit"`
	Items  []IndexItem `json:"items"`
}

type scoredMemory struct {
	memory      Memory
	combined    float64
	ftsScore    float64
	vectorScore float64
}

func buildWhereClause(bucket, namespace, scope string) (string, []any) {
	var clauses []string
	var params []any
	if bucket != "" {
		clauses = append(clauses, "m.bucket = ?")
		params = append(params, bucket)
	}
	if namespace != "" {
		clauses = append(clauses, "m.namespace = ?")
		params = append(params, namespace)
	}
	if scope != "" {
		clauses = append(clauses, "m.scope = ?")
		params = append(params, scope)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(clauses, " AND "), params
}

func hasExactTag(tags []string, target string) bool {
	if target == "" {
		return true
	}
	for _, t := range tags {
		if t == target {
			return true
		}
	}
	return false
}

// Search performs hybrid (BM25 + cosine) or FTS5-only search, or returns recent
// memories when query is empty. It logs a "search" access and increments
// access_count for each returned memory.
func (s *Store) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return SearchResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	scope := strings.TrimSpace(p.Scope)
	namespace := strings.TrimSpace(p.Namespace)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	qClean := strings.TrimSpace(p.Query)
	importanceBoost := p.ImportanceBoost

	if qClean == "" {
		whereSQL, whereParams := buildWhereClause(bucket, namespace, scope)
		orderBy := "m.updated_at DESC"
		if p.SortByImportance {
			orderBy = "m.importance DESC, m.updated_at DESC"
		}
		sqlQuery := `SELECT m.id, m.bucket, m.namespace, m.scope, m.title, m.content, m.tags_json,
		                    m.source_harness, m.occurrence_count, m.access_count,
		                    m.importance, m.last_accessed_at, m.created_at, m.updated_at
		             FROM memories m
		             WHERE 1=1` + whereSQL + `
		             ORDER BY ` + orderBy + `
		             LIMIT ?`
		args := append(append([]any{}, whereParams...), limit)

		s.mu.RLock()
		rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
		if err != nil {
			s.mu.RUnlock()
			return SearchResponse{}, fmt.Errorf("query recent memories: %w", err)
		}
		var memories []Memory
		for rows.Next() {
			mem, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return SearchResponse{}, fmt.Errorf("scan recent memory: %w", scanErr)
			}
			memories = append(memories, mem)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		s.mu.RUnlock()
		if rowsErr != nil {
			return SearchResponse{}, fmt.Errorf("iterate recent memories: %w", rowsErr)
		}

		results := make([]SearchResult, 0, len(memories))
		ids := make([]string, 0, len(memories))
		for _, m := range memories {
			ids = append(ids, m.ID)
			results = append(results, SearchResult{
				ID:            m.ID,
				Bucket:        m.Bucket,
				Namespace:     m.Namespace,
				Scope:         m.Scope,
				Title:         m.Title,
				Content:       m.Content,
				Tags:          m.Tags,
				SourceHarness: m.SourceHarness,
				Importance:    m.Importance,
				CreatedAt:     m.CreatedAt,
				UpdatedAt:     m.UpdatedAt,
				Score:         0,
				FTSScore:      0,
				VectorScore:   0,
			})
		}

		if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
			return SearchResponse{}, err
		}

		return SearchResponse{
			Query:   qClean,
			Mode:    "recent",
			Count:   len(results),
			Results: results,
		}, nil
	}

	ftsLimit := limit * 5
	if ftsLimit < 50 {
		ftsLimit = 50
	}
	mode, scored, err := s.rankMemories(ctx, qClean, bucket, namespace, scope, "", ftsLimit)
	if err != nil {
		return SearchResponse{}, err
	}

	// Apply importance boost if configured.
	if importanceBoost > 0 {
		for i := range scored {
			scored[i].combined += importanceBoost * scored[i].memory.Importance
		}
		sort.Slice(scored, func(i, j int) bool {
			if scored[i].combined != scored[j].combined {
				return scored[i].combined > scored[j].combined
			}
			if scored[i].memory.UpdatedAt != scored[j].memory.UpdatedAt {
				return scored[i].memory.UpdatedAt > scored[j].memory.UpdatedAt
			}
			return scored[i].memory.ID < scored[j].memory.ID
		})
	}

	// If sort_by_importance, re-sort by importance descending.
	if p.SortByImportance {
		sort.Slice(scored, func(i, j int) bool {
			if scored[i].memory.Importance != scored[j].memory.Importance {
				return scored[i].memory.Importance > scored[j].memory.Importance
			}
			return scored[i].combined > scored[j].combined
		})
	}

	if len(scored) > limit {
		scored = scored[:limit]
	}

	results := make([]SearchResult, 0, len(scored))
	ids := make([]string, 0, len(scored))
	for _, entry := range scored {
		m := entry.memory
		ids = append(ids, m.ID)
		results = append(results, SearchResult{
			ID:            m.ID,
			Bucket:        m.Bucket,
			Namespace:     m.Namespace,
			Scope:         m.Scope,
			Title:         m.Title,
			Content:       m.Content,
			Tags:          m.Tags,
			SourceHarness: m.SourceHarness,
			Importance:    m.Importance,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Score:         round6(entry.combined),
			FTSScore:      round6(entry.ftsScore),
			VectorScore:   round6(entry.vectorScore),
		})
	}

	if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
		return SearchResponse{}, err
	}

	return SearchResponse{
		Query:   qClean,
		Mode:    mode,
		Count:   len(results),
		Results: results,
	}, nil
}

// Index returns lightweight memory summaries for Phase 1 two-phase recall.
func (s *Store) Index(ctx context.Context, p IndexParams) (IndexResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return IndexResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	scope := strings.TrimSpace(p.Scope)
	namespace := strings.TrimSpace(p.Namespace)
	tag := strings.TrimSpace(p.Tag)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 200 {
		limit = 200
	}
	offset := p.Offset
	if offset < 0 {
		return IndexResponse{}, validationErr("offset must be a non-negative integer")
	}
	qClean := strings.TrimSpace(p.Query)

	if qClean == "" {
		whereSQL, whereParams := buildWhereClause(bucket, namespace, scope)
		sqlQuery := `SELECT m.id, m.bucket, m.namespace, m.scope, m.title, m.content, m.tags_json,
		                    m.source_harness, m.occurrence_count, m.access_count,
		                    m.importance, m.last_accessed_at, m.created_at, m.updated_at
		             FROM memories m
		             WHERE 1=1` + whereSQL + `
		             ORDER BY m.updated_at DESC`

		s.mu.RLock()
		rows, err := s.db.QueryContext(ctx, sqlQuery, whereParams...)
		if err != nil {
			s.mu.RUnlock()
			return IndexResponse{}, fmt.Errorf("query index memories: %w", err)
		}
		var matched []Memory
		for rows.Next() {
			mem, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return IndexResponse{}, fmt.Errorf("scan index memory: %w", scanErr)
			}
			if !hasExactTag(mem.Tags, tag) {
				continue
			}
			matched = append(matched, mem)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		s.mu.RUnlock()
		if rowsErr != nil {
			return IndexResponse{}, fmt.Errorf("iterate index memories: %w", rowsErr)
		}

		total := len(matched)
		page := sliceWindow(matched, offset, limit)
		items := make([]IndexItem, 0, len(page))
		for _, m := range page {
			items = append(items, IndexItem{
				ID:              m.ID,
				Bucket:          m.Bucket,
				Namespace:       m.Namespace,
				Scope:           m.Scope,
				Title:           m.Title,
				Tags:            m.Tags,
				Summary:         MakeSummary(m.Content),
				SourceHarness:   m.SourceHarness,
				OccurrenceCount: m.OccurrenceCount,
				AccessCount:     m.AccessCount,
				Importance:      m.Importance,
				UpdatedAt:       m.UpdatedAt,
			})
		}
		return IndexResponse{
			Query:  qClean,
			Mode:   "recent",
			Count:  len(items),
			Total:  total,
			Offset: offset,
			Limit:  limit,
			Items:  items,
		}, nil
	}

	ftsLimit := (offset + limit) * 5
	if ftsLimit < 200 {
		ftsLimit = 200
	}
	mode, scored, err := s.rankMemories(ctx, qClean, bucket, namespace, scope, tag, ftsLimit)
	if err != nil {
		return IndexResponse{}, err
	}

	total := len(scored)
	page := sliceWindow(scored, offset, limit)
	items := make([]IndexItem, 0, len(page))
	for _, entry := range page {
		m := entry.memory
		scoreVal := round6(entry.combined)
		items = append(items, IndexItem{
			ID:              m.ID,
			Bucket:          m.Bucket,
			Namespace:       m.Namespace,
			Scope:           m.Scope,
			Title:           m.Title,
			Tags:            m.Tags,
			Summary:         MakeSummary(m.Content),
			SourceHarness:   m.SourceHarness,
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
			Importance:      m.Importance,
			UpdatedAt:       m.UpdatedAt,
			Score:           &scoreVal,
		})
	}
	return IndexResponse{
		Query:  qClean,
		Mode:   mode,
		Count:  len(items),
		Total:  total,
		Offset: offset,
		Limit:  limit,
		Items:  items,
	}, nil
}

func sliceWindow[T any](items []T, offset, limit int) []T {
	if offset >= len(items) {
		return nil
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return items[offset:end]
}

func (s *Store) rankMemories(
	ctx context.Context,
	query, bucket, namespace, scope, tag string,
	ftsLimit int,
) (string, []scoredMemory, error) {
	var queryVec []float64
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, query)
		if err == nil && len(vec) > 0 {
			queryVec = vec
		}
	}

	ftsQuery := BuildFTSQuery(query)
	whereSQL, whereParams := buildWhereClause(bucket, namespace, scope)

	ftsScores := make(map[string]float64)
	vectorScores := make(map[string]float64)
	byID := make(map[string]Memory)

	s.mu.RLock()
	if ftsQuery != "" {
		ftsSQL := `SELECT m.id, m.bucket, m.namespace, m.scope, m.title, m.content, m.tags_json,
		                  m.source_harness, m.occurrence_count, m.access_count,
		                  m.importance, m.last_accessed_at, m.created_at, m.updated_at,
		                  bm25(memories_fts) AS bm25_rank
		           FROM memories_fts
		           JOIN memories m ON m.id = memories_fts.memory_id
		           WHERE memories_fts MATCH ?` + whereSQL + `
		           ORDER BY bm25_rank ASC
		           LIMIT ?`
		args := make([]any, 0, len(whereParams)+2)
		args = append(args, ftsQuery)
		args = append(args, whereParams...)
		args = append(args, ftsLimit)

		rows, err := s.db.QueryContext(ctx, ftsSQL, args...)
		if err != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("query fts5: %w", err)
		}
		for rows.Next() {
			var (
				m              Memory
				tagsJSON       string
				lastAccessedAt sql.NullString
				bm25Rank       float64
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Namespace, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
				&m.Importance, &lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &bm25Rank,
			); err != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return "", nil, fmt.Errorf("scan fts5 row: %w", err)
			}
			m.Tags = decodeTags(tagsJSON)
			if lastAccessedAt.Valid && lastAccessedAt.String != "" {
				val := lastAccessedAt.String
				m.LastAccessedAt = &val
			}
			if !hasExactTag(m.Tags, tag) {
				continue
			}
			rawBM25 := -bm25Rank
			if rawBM25 < 0 {
				rawBM25 = 0
			}
			ftsScores[m.ID] = rawBM25 / (1.0 + rawBM25)
			byID[m.ID] = m
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("iterate fts5 rows: %w", rowsErr)
		}
	}

	if len(queryVec) > 0 {
		vecSQL := `SELECT m.id, m.bucket, m.namespace, m.scope, m.title, m.content, m.tags_json,
		                  m.source_harness, m.occurrence_count, m.access_count,
		                  m.importance, m.last_accessed_at, m.created_at, m.updated_at,
		                  m.embedding_json
		           FROM memories m
		           WHERE m.embedding_json IS NOT NULL` + whereSQL

		rows, err := s.db.QueryContext(ctx, vecSQL, whereParams...)
		if err != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("query vector candidates: %w", err)
		}
		for rows.Next() {
			var (
				m              Memory
				tagsJSON       string
				lastAccessedAt sql.NullString
				embJSON        sql.NullString
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Namespace, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
				&m.Importance, &lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &embJSON,
			); err != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return "", nil, fmt.Errorf("scan vector row: %w", err)
			}
			m.Tags = decodeTags(tagsJSON)
			if lastAccessedAt.Valid && lastAccessedAt.String != "" {
				val := lastAccessedAt.String
				m.LastAccessedAt = &val
			}
			if !hasExactTag(m.Tags, tag) || !embJSON.Valid || embJSON.String == "" {
				continue
			}
			var memVec []float64
			if err := json.Unmarshal([]byte(embJSON.String), &memVec); err != nil {
				continue
			}
			sim := vector.CosineSimilarity(queryVec, memVec)
			if sim > 0 {
				vectorScores[m.ID] = sim
				if _, exists := byID[m.ID]; !exists {
					byID[m.ID] = m
				}
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("iterate vector rows: %w", rowsErr)
		}
	}
	s.mu.RUnlock()

	mode := "fts5_only"
	if len(queryVec) > 0 {
		mode = "hybrid"
	}

	scored := make([]scoredMemory, 0, len(byID))
	for id, m := range byID {
		fScore := ftsScores[id]
		vScore := vectorScores[id]
		var combined float64
		if mode == "hybrid" {
			combined = 0.5*fScore + 0.5*vScore
		} else {
			combined = fScore
		}
		if combined <= 0 {
			continue
		}
		scored = append(scored, scoredMemory{
			memory:      m,
			combined:    combined,
			ftsScore:    fScore,
			vectorScore: vScore,
		})
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].combined != scored[j].combined {
			return scored[i].combined > scored[j].combined
		}
		if scored[i].memory.UpdatedAt != scored[j].memory.UpdatedAt {
			return scored[i].memory.UpdatedAt > scored[j].memory.UpdatedAt
		}
		return scored[i].memory.ID < scored[j].memory.ID
	})

	return mode, scored, nil
}

func (s *Store) recordSearchAccesses(ctx context.Context, ids []string, query, caller string) error {
	if len(ids) == 0 {
		return nil
	}

	now := UTCNowISO()
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin search access tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, id := range ids {
		if err := touchMemoryAccessTx(ctx, tx, id, now); err != nil {
			return err
		}
		if err := logAccessTx(ctx, tx, id, "search", query, caller, now); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit search access tx: %w", err)
	}
	return nil
}
