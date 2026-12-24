package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/vector"
)

const (
	summaryMaxRunes = 160
	rrfK            = 60.0
)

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

func estimateMemoryTokens(title, content string) int {
	n := utf8.RuneCountInString(title+" "+content) / 4
	if n < 1 {
		return 1
	}
	return n
}

// SearchParams configures a GET /memories/search query.
type SearchParams struct {
	Query             string
	Bucket            string
	Scope             string
	Limit             int
	Caller            string
	After             string
	Before            string
	MaxTokens         int
	IncludeSuperseded bool
}

// SearchResult is a single scored memory returned by GET /memories/search.
type SearchResult struct {
	ID            string   `json:"id"`
	Bucket        string   `json:"bucket"`
	Scope         string   `json:"scope"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Tags          []string `json:"tags"`
	SourceHarness string   `json:"source_harness"`
	Kind          string   `json:"kind,omitempty"`
	OccurredStart *string  `json:"occurred_start,omitempty"`
	OccurredEnd   *string  `json:"occurred_end,omitempty"`
	SupersededBy  *string  `json:"superseded_by,omitempty"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	Score         float64  `json:"score"`
	FTSScore      float64  `json:"fts_score"`
	VectorScore   float64  `json:"vector_score"`
	TemporalScore float64  `json:"temporal_score,omitempty"`
	GraphScore    float64  `json:"graph_score,omitempty"`
}

// SearchResponse is returned by GET /memories/search.
type SearchResponse struct {
	Query           string         `json:"query"`
	Mode            string         `json:"mode"`
	Count           int            `json:"count"`
	EstimatedTokens int            `json:"estimated_tokens,omitempty"`
	Results         []SearchResult `json:"results"`
}

// IndexParams configures a Phase 1 GET /memories/index query.
type IndexParams struct {
	Query             string
	Bucket            string
	Scope             string
	Tag               string
	Limit             int
	Offset            int
	IncludeSuperseded bool
}

// IndexItem is a lightweight memory summary returned by GET /memories/index.
type IndexItem struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Summary         string   `json:"summary"`
	SourceHarness   string   `json:"source_harness"`
	Kind            string   `json:"kind,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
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
	memory        Memory
	combined      float64
	ftsScore      float64
	vectorScore   float64
	temporalScore float64
	graphScore    float64
}

func buildWhereClause(bucket, scope string) (string, []any) {
	return buildFilterWhereClause(bucket, scope, true)
}

func buildFilterWhereClause(bucket, scope string, includeSuperseded bool) (string, []any) {
	var clauses []string
	var params []any
	if bucket != "" {
		clauses = append(clauses, "m.bucket = ?")
		params = append(params, bucket)
	}
	if scope != "" {
		clauses = append(clauses, "m.scope = ?")
		params = append(params, scope)
	}
	if !includeSuperseded {
		clauses = append(clauses, "m.superseded_by IS NULL")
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

// Search performs multi-arm retrieval (BM25 + in-memory vector cache + temporal
// window + 1-2 hop entity graph) fused via Reciprocal Rank Fusion (RRF), or
// returns recent memories when query is empty. It supports optional token
// budgeting via MaxTokens and logs a "search" access for each returned memory.
func (s *Store) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return SearchResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	if p.MaxTokens < 0 {
		return SearchResponse{}, validationErr("max_tokens must be a non-negative integer")
	}
	scope := strings.TrimSpace(p.Scope)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	qClean := strings.TrimSpace(p.Query)

	s.mu.RLock()
	now := s.nowUTC()
	s.mu.RUnlock()

	tw, err := resolveTemporalWindow(qClean, p.After, p.Before, now)
	if err != nil {
		return SearchResponse{}, err
	}
	hasExplicitBounds := strings.TrimSpace(p.After) != "" || strings.TrimSpace(p.Before) != ""

	if qClean == "" {
		nowISO := now.UTC().Format(time.RFC3339)
		whereSQL, whereParams := buildFilterWhereClause(bucket, scope, p.IncludeSuperseded)
		if tw.hasStart {
			whereSQL += " AND COALESCE(NULLIF(m.occurred_end, ''), NULLIF(m.occurred_start, ''), m.created_at) >= ?"
			whereParams = append(whereParams, tw.start.UTC().Format(time.RFC3339))
		}
		if tw.hasEnd {
			whereSQL += " AND COALESCE(NULLIF(m.occurred_start, ''), m.created_at) <= ?"
			whereParams = append(whereParams, tw.end.UTC().Format(time.RFC3339))
		}

		fetchLimit := limit
		if p.MaxTokens > 0 && fetchLimit < 50 {
			fetchLimit = 50
		}
		sqlQuery := `SELECT ` + memorySelectColsAliased + `
		             FROM memories m
		             WHERE 1=1` + whereSQL + expiryFilter() + `
		             ORDER BY m.updated_at DESC
		             LIMIT ?`
		args := append(append([]any{}, whereParams...), nowISO, fetchLimit)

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

		var estimatedTokens int
		if p.MaxTokens > 0 && len(memories) > 0 {
			selected := make([]Memory, 0, min(len(memories), limit))
			remaining := p.MaxTokens
			for _, m := range memories {
				if len(selected) >= limit {
					break
				}
				tok := estimateMemoryTokens(m.Title, m.Content)
				if tok <= remaining {
					selected = append(selected, m)
					remaining -= tok
					estimatedTokens += tok
				}
			}
			if len(selected) == 0 {
				selected = append(selected, memories[0])
				estimatedTokens = estimateMemoryTokens(memories[0].Title, memories[0].Content)
			}
			memories = selected
		} else {
			if len(memories) > limit {
				memories = memories[:limit]
			}
			for _, m := range memories {
				estimatedTokens += estimateMemoryTokens(m.Title, m.Content)
			}
		}

		results := make([]SearchResult, 0, len(memories))
		ids := make([]string, 0, len(memories))
		for _, m := range memories {
			ids = append(ids, m.ID)
			results = append(results, SearchResult{
				ID:            m.ID,
				Bucket:        m.Bucket,
				Scope:         m.Scope,
				Title:         m.Title,
				Content:       m.Content,
				Tags:          m.Tags,
				SourceHarness: m.SourceHarness,
				Kind:          m.Kind,
				OccurredStart: m.OccurredStart,
				OccurredEnd:   m.OccurredEnd,
				SupersededBy:  m.SupersededBy,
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
			Query:           qClean,
			Mode:            "recent",
			Count:           len(results),
			EstimatedTokens: estimatedTokens,
			Results:         results,
		}, nil
	}

	ftsLimit := limit * 5
	if ftsLimit < 50 {
		ftsLimit = 50
	}
	mode, scored, err := s.rankMemories(ctx, rankRequest{
		query:             qClean,
		bucket:            bucket,
		scope:             scope,
		ftsLimit:          ftsLimit,
		temporal:          tw,
		strictTemporal:    hasExplicitBounds,
		includeSuperseded: p.IncludeSuperseded,
	})
	if err != nil {
		return SearchResponse{}, err
	}

	var estimatedTokens int
	if p.MaxTokens > 0 && len(scored) > 0 {
		packed := make([]scoredMemory, 0, min(len(scored), limit))
		remaining := p.MaxTokens
		for _, entry := range scored {
			if len(packed) >= limit {
				break
			}
			tok := estimateMemoryTokens(entry.memory.Title, entry.memory.Content)
			if tok <= remaining {
				packed = append(packed, entry)
				remaining -= tok
				estimatedTokens += tok
			}
		}
		if len(packed) == 0 {
			packed = append(packed, scored[0])
			estimatedTokens = estimateMemoryTokens(scored[0].memory.Title, scored[0].memory.Content)
		}
		scored = packed
	} else {
		if len(scored) > limit {
			scored = scored[:limit]
		}
		for _, entry := range scored {
			estimatedTokens += estimateMemoryTokens(entry.memory.Title, entry.memory.Content)
		}
	}

	results := make([]SearchResult, 0, len(scored))
	ids := make([]string, 0, len(scored))
	for _, entry := range scored {
		m := entry.memory
		ids = append(ids, m.ID)
		results = append(results, SearchResult{
			ID:            m.ID,
			Bucket:        m.Bucket,
			Scope:         m.Scope,
			Title:         m.Title,
			Content:       m.Content,
			Tags:          m.Tags,
			SourceHarness: m.SourceHarness,
			Kind:          m.Kind,
			OccurredStart: m.OccurredStart,
			OccurredEnd:   m.OccurredEnd,
			SupersededBy:  m.SupersededBy,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Score:         round6(entry.combined),
			FTSScore:      round6(entry.ftsScore),
			VectorScore:   round6(entry.vectorScore),
			TemporalScore: round6(entry.temporalScore),
			GraphScore:    round6(entry.graphScore),
		})
	}

	if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
		return SearchResponse{}, err
	}

	return SearchResponse{
		Query:           qClean,
		Mode:            mode,
		Count:           len(results),
		EstimatedTokens: estimatedTokens,
		Results:         results,
	}, nil
}

// Index returns lightweight memory summaries for Phase 1 two-phase recall.
func (s *Store) Index(ctx context.Context, p IndexParams) (IndexResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return IndexResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	scope := strings.TrimSpace(p.Scope)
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
		now := UTCNowISO()
		whereSQL, whereParams := buildFilterWhereClause(bucket, scope, p.IncludeSuperseded)
		sqlQuery := `SELECT ` + memorySelectColsAliased + `
		             FROM memories m
		             WHERE 1=1` + whereSQL + expiryFilter() + `
		             ORDER BY m.updated_at DESC`
		args := append(append([]any{}, whereParams...), now)

		s.mu.RLock()
		rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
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
				Scope:           m.Scope,
				Title:           m.Title,
				Tags:            m.Tags,
				Summary:         MakeSummary(m.Content),
				SourceHarness:   m.SourceHarness,
				Kind:            m.Kind,
				OccurrenceCount: m.OccurrenceCount,
				AccessCount:     m.AccessCount,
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

	s.mu.RLock()
	now := s.nowUTC()
	s.mu.RUnlock()
	tw, err := resolveTemporalWindow(qClean, "", "", now)
	if err != nil {
		return IndexResponse{}, err
	}

	ftsLimit := (offset + limit) * 5
	if ftsLimit < 200 {
		ftsLimit = 200
	}
	mode, scored, err := s.rankMemories(ctx, rankRequest{
		query:             qClean,
		bucket:            bucket,
		scope:             scope,
		tag:               tag,
		ftsLimit:          ftsLimit,
		temporal:          tw,
		includeSuperseded: p.IncludeSuperseded,
	})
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
			Scope:           m.Scope,
			Title:           m.Title,
			Tags:            m.Tags,
			Summary:         MakeSummary(m.Content),
			SourceHarness:   m.SourceHarness,
			Kind:            m.Kind,
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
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

type rankRequest struct {
	query             string
	bucket            string
	scope             string
	tag               string
	ftsLimit          int
	temporal          temporalWindow
	strictTemporal    bool
	includeSuperseded bool
}

type idScore struct {
	id    string
	score float64
}

func (s *Store) ensureVectorCache(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureVectorCacheLocked(ctx)
}

func (s *Store) rankMemories(ctx context.Context, req rankRequest) (string, []scoredMemory, error) {
	var (
		queryVec  []float64
		queryNorm float64
	)
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, req.query)
		if err == nil && len(vec) > 0 {
			if n := vector.Norm(vec); n > 0 {
				queryVec = vec
				queryNorm = n
			}
		}
	}

	if len(queryVec) > 0 {
		if err := s.ensureVectorCache(ctx); err != nil {
			return "", nil, err
		}
	}

	nowISO := UTCNowISO()
	ftsQuery := BuildFTSQuery(req.query)
	whereSQL, whereParams := buildFilterWhereClause(req.bucket, req.scope, req.includeSuperseded)
	whereSQL += expiryFilter()
	whereParams = append(whereParams, nowISO)

	ftsScores := make(map[string]float64)
	vectorScores := make(map[string]float64)
	temporalScores := make(map[string]float64)
	graphScores := make(map[string]float64)
	byID := make(map[string]Memory)

	var ftsOrder []string

	s.mu.RLock()

	// Arm 1: FTS5 BM25
	if ftsQuery != "" {
		ftsSQL := `SELECT ` + memorySelectColsAliased + `,
		                  bm25(memories_fts) AS bm25_rank
		           FROM memories_fts
		           JOIN memories m ON m.id = memories_fts.memory_id
		           WHERE memories_fts MATCH ?` + whereSQL + `
		           ORDER BY bm25_rank ASC
		           LIMIT ?`
		args := make([]any, 0, len(whereParams)+2)
		args = append(args, ftsQuery)
		args = append(args, whereParams...)
		args = append(args, req.ftsLimit)

		rows, err := s.db.QueryContext(ctx, ftsSQL, args...)
		if err != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("query fts5: %w", err)
		}
		for rows.Next() {
			var (
				m              Memory
				tagsJSON       string
				occurredStart  sql.NullString
				occurredEnd    sql.NullString
				supersededBy   sql.NullString
				lastAccessedAt sql.NullString
				expiresAt      sql.NullString
				bm25Rank       float64
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.Kind, &occurredStart, &occurredEnd, &supersededBy,
				&m.OccurrenceCount, &m.AccessCount, &lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &bm25Rank,
			); err != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return "", nil, fmt.Errorf("scan fts5 row: %w", err)
			}
			m.Tags = decodeTags(tagsJSON)
			applyNullStrings(&m, occurredStart, occurredEnd, supersededBy, lastAccessedAt, expiresAt)
			if !hasExactTag(m.Tags, req.tag) {
				continue
			}
			rawBM25 := -bm25Rank
			if rawBM25 < 0 {
				rawBM25 = 0
			}
			ftsScores[m.ID] = rawBM25 / (1.0 + rawBM25)
			byID[m.ID] = m
			ftsOrder = append(ftsOrder, m.ID)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("iterate fts5 rows: %w", rowsErr)
		}
	}

	// Arm 2: Semantic cosine similarity via in-memory vecCache
	var vecAllSim map[string]float64
	var vecRanked []idScore
	if len(queryVec) > 0 {
		vecAllSim = make(map[string]float64)
		for bs, entries := range s.vecCache {
			if req.bucket != "" && bs.bucket != req.bucket {
				continue
			}
			if req.scope != "" && bs.scope != req.scope {
				continue
			}
			for _, entry := range entries {
				if !req.includeSuperseded && entry.superseded {
					continue
				}
				if entry.expiresAt != "" && entry.expiresAt <= nowISO {
					continue
				}
				sim := vector.CosineSimilarityWithNorms(queryVec, queryNorm, entry.vec, entry.norm)
				if sim > 0 {
					vecAllSim[entry.id] = sim
					vecRanked = append(vecRanked, idScore{id: entry.id, score: sim})
				}
			}
		}
		sort.Slice(vecRanked, func(i, j int) bool {
			if vecRanked[i].score != vecRanked[j].score {
				return vecRanked[i].score > vecRanked[j].score
			}
			return vecRanked[i].id < vecRanked[j].id
		})

		vecLimit := req.ftsLimit
		if vecLimit < 100 {
			vecLimit = 100
		}
		if req.tag == "" && len(vecRanked) > vecLimit {
			vecRanked = vecRanked[:vecLimit]
		}
		for _, item := range vecRanked {
			vectorScores[item.id] = item.score
		}
	}

	// Arm 3: Temporal window overlap arm
	inWindowSet := make(map[string]bool)
	if req.temporal.active() {
		tempWhere := whereSQL
		tempParams := append([]any{}, whereParams...)
		if req.temporal.hasStart {
			tempWhere += " AND COALESCE(NULLIF(m.occurred_end, ''), NULLIF(m.occurred_start, ''), m.created_at) >= ?"
			tempParams = append(tempParams, req.temporal.start.UTC().Format(time.RFC3339))
		}
		if req.temporal.hasEnd {
			tempWhere += " AND COALESCE(NULLIF(m.occurred_start, ''), m.created_at) <= ?"
			tempParams = append(tempParams, req.temporal.end.UTC().Format(time.RFC3339))
		}
		tempSQL := `SELECT ` + memorySelectColsAliased + `
		            FROM memories m
		            WHERE 1=1` + tempWhere

		rows, err := s.db.QueryContext(ctx, tempSQL, tempParams...)
		if err != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("query temporal candidates: %w", err)
		}
		for rows.Next() {
			m, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				s.mu.RUnlock()
				return "", nil, fmt.Errorf("scan temporal row: %w", scanErr)
			}
			if !hasExactTag(m.Tags, req.tag) {
				continue
			}
			inWindowSet[m.ID] = true
			if _, exists := byID[m.ID]; !exists {
				byID[m.ID] = m
			}
			var tScore float64
			if len(queryVec) > 0 && vecAllSim[m.ID] > 0 {
				tScore = vecAllSim[m.ID]
			} else if ftsScores[m.ID] > 0 {
				tScore = ftsScores[m.ID]
			} else {
				tScore = temporalCloseness(m, req.temporal)
			}
			temporalScores[m.ID] = tScore
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			s.mu.RUnlock()
			return "", nil, fmt.Errorf("iterate temporal rows: %w", rowsErr)
		}
	}

	// Arm 4: 1-2 hop entity graph arm seeded from query entities + top 5 FTS5 & vector seeds
	seedSet := make(map[string]struct{})
	var seedIDs []string
	addSeed := func(id string) {
		if _, ok := seedSet[id]; ok {
			return
		}
		seedSet[id] = struct{}{}
		seedIDs = append(seedIDs, id)
	}
	for i := 0; i < len(ftsOrder) && i < 5; i++ {
		addSeed(ftsOrder[i])
	}
	vecSeedFloor := 0.35
	if len(vecRanked) > 0 && vecRanked[0].score*0.5 > vecSeedFloor {
		vecSeedFloor = vecRanked[0].score * 0.5
	}
	for i := 0; i < len(vecRanked) && i < 5; i++ {
		if vecRanked[i].score >= vecSeedFloor {
			addSeed(vecRanked[i].id)
		}
	}

	gScores, err := s.queryEntityGraphLocked(
		ctx, req.query, req.bucket, req.scope, req.includeSuperseded, seedIDs, req.ftsLimit,
	)
	if err != nil {
		s.mu.RUnlock()
		return "", nil, err
	}
	for id, sc := range gScores {
		if sc > 0 {
			graphScores[id] = sc
		}
	}

	// Fetch full Memory rows from SQLite only for candidate IDs not already in byID.
	missingSet := make(map[string]struct{})
	for id := range vectorScores {
		if _, ok := byID[id]; !ok {
			missingSet[id] = struct{}{}
		}
	}
	for id := range graphScores {
		if _, ok := byID[id]; !ok {
			missingSet[id] = struct{}{}
		}
	}
	if len(missingSet) > 0 {
		missingIDs := make([]string, 0, len(missingSet))
		for id := range missingSet {
			missingIDs = append(missingIDs, id)
		}
		sort.Strings(missingIDs)
		if err := s.fetchMemoriesByIDsLocked(ctx, missingIDs, req.tag, byID); err != nil {
			s.mu.RUnlock()
			return "", nil, err
		}
	}

	s.mu.RUnlock()

	// If caller supplied explicit after/before bounds, enforce strict temporal filtering.
	if req.strictTemporal {
		for id := range byID {
			if !inWindowSet[id] {
				delete(byID, id)
			}
		}
	}

	// Reciprocal Rank Fusion (k = 60.0) across all active arms.
	rrfScores := make(map[string]float64, len(byID))
	addArmRRF(rrfScores, ftsScores, byID)
	addArmRRF(rrfScores, vectorScores, byID)
	addArmRRF(rrfScores, temporalScores, byID)
	addArmRRF(rrfScores, graphScores, byID)

	mode := "fts5_only"
	if len(queryVec) > 0 {
		mode = "hybrid"
	}

	scored := make([]scoredMemory, 0, len(rrfScores))
	for id, combined := range rrfScores {
		if combined <= 0 {
			continue
		}
		m, ok := byID[id]
		if !ok {
			continue
		}
		scored = append(scored, scoredMemory{
			memory:        m,
			combined:      combined,
			ftsScore:      ftsScores[id],
			vectorScore:   vectorScores[id],
			temporalScore: temporalScores[id],
			graphScore:    graphScores[id],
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

func addArmRRF(rrfScores, armScores map[string]float64, valid map[string]Memory) {
	if len(armScores) == 0 {
		return
	}
	ranked := make([]idScore, 0, len(armScores))
	for id, sc := range armScores {
		if sc <= 0 {
			continue
		}
		if _, ok := valid[id]; !ok {
			continue
		}
		ranked = append(ranked, idScore{id: id, score: sc})
	}
	if len(ranked) == 0 {
		return
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].id < ranked[j].id
	})
	rank := 1
	for idx, item := range ranked {
		if idx > 0 && item.score < ranked[idx-1].score {
			rank = idx + 1
		}
		rrfScores[item.id] += 1.0 / (rrfK + float64(rank))
	}
}

func (s *Store) fetchMemoriesByIDsLocked(
	ctx context.Context,
	ids []string,
	tag string,
	dst map[string]Memory,
) error {
	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		sqlQ := `SELECT ` + memorySelectColsAliased + `
		         FROM memories m
		         WHERE m.id IN (` + makePlaceholders(len(chunk)) + `)` + expiryFilter()
		args := make([]any, len(chunk)+1)
		for i, id := range chunk {
			args[i] = id
		}
		args[len(chunk)] = UTCNowISO()
		rows, err := s.db.QueryContext(ctx, sqlQ, args...)
		if err != nil {
			return fmt.Errorf("fetch candidate memories: %w", err)
		}
		for rows.Next() {
			m, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan candidate memory: %w", scanErr)
			}
			if !hasExactTag(m.Tags, tag) {
				continue
			}
			dst[m.ID] = m
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return fmt.Errorf("iterate candidate memories: %w", rowsErr)
		}
	}
	return nil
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
