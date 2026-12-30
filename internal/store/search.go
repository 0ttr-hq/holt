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
	summaryMaxRunes    = 400
	recencyBlendWeight = 0.5
)

// RecencyDecay returns the exponential time-decay factor exp(-ln(2) * ageDays / halfLifeDays).
// When halfLifeDays <= 0 or ageDays <= 0 (or non-finite), it returns 1.0.
func RecencyDecay(ageDays, halfLifeDays float64) float64 {
	if halfLifeDays <= 0 || ageDays <= 0 ||
		math.IsNaN(ageDays) || math.IsInf(ageDays, 0) ||
		math.IsNaN(halfLifeDays) || math.IsInf(halfLifeDays, 0) {
		return 1.0
	}
	return math.Exp(-math.Ln2 * ageDays / halfLifeDays)
}

func applyRecencyWeight(rrfScore, ageDays, halfLifeDays float64) float64 {
	if halfLifeDays <= 0 || math.IsNaN(halfLifeDays) || math.IsInf(halfLifeDays, 0) {
		return rrfScore
	}
	return rrfScore * ((1.0 - recencyBlendWeight) + recencyBlendWeight*RecencyDecay(ageDays, halfLifeDays))
}

func parseRFC3339(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func validateRankParams(rrfK int, halfLife *float64) error {
	if rrfK < 0 {
		return validationErr("rrf_k must be a positive integer")
	}
	if halfLife != nil && (*halfLife < 0 || math.IsNaN(*halfLife) || math.IsInf(*halfLife, 0)) {
		return validationErr("recency_half_life_days must be a non-negative number")
	}
	return nil
}

var tokenRE = regexp.MustCompile(`[\p{L}\p{N}_][\p{L}\p{M}\p{N}_]*`)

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
	Query               string
	Bucket              string
	Scope               string
	Limit               int
	Caller              string
	NoTrack             bool
	RRFK                int
	RecencyHalfLifeDays *float64
}

// SearchResult is a single scored memory returned by GET /memories/search.
type SearchResult struct {
	ID            string   `json:"id"`
	Bucket        string   `json:"bucket"`
	Scope         string   `json:"scope"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Tags          []string `json:"tags"`
	Mentions      []string `json:"mentions,omitempty"`
	SourceHarness string   `json:"source_harness"`
	SourceRef     string   `json:"source_ref,omitempty"`
	AuthorProfile string   `json:"author_profile,omitempty"`
	VerifiedAt    *string  `json:"verified_at,omitempty"`
	RelatedID     *string  `json:"related_id,omitempty"`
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
	Query               string
	Bucket              string
	Scope               string
	Tag                 string
	Limit               int
	Offset              int
	RRFK                int
	RecencyHalfLifeDays *float64
}

// IndexItem is a lightweight memory summary returned by GET /memories/index.
type IndexItem struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Mentions        []string `json:"mentions,omitempty"`
	Summary         string   `json:"summary"`
	SourceHarness   string   `json:"source_harness"`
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
	memory      Memory
	combined    float64
	ftsScore    float64
	vectorScore float64
}

func buildWhereClause(bucket, scope string) (string, []any) {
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
// memories when query is empty. Non-empty searches log a "search" access and
// increment access_count for each returned memory unless NoTrack is true.
// Empty-query recent listings never record accesses.
func (s *Store) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return SearchResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	if err := validateRankParams(p.RRFK, p.RecencyHalfLifeDays); err != nil {
		return SearchResponse{}, err
	}
	scope := strings.TrimSpace(p.Scope)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	qClean := strings.TrimSpace(p.Query)

	if qClean == "" {
		whereSQL, whereParams := buildWhereClause(bucket, scope)
		now := UTCNowISO()
		sqlQuery := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE 1=1` + whereSQL + expiryFilter() + `
		             ORDER BY m.updated_at DESC
		             LIMIT ?`
		args := append(append([]any{}, whereParams...), now, limit)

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
		for _, m := range memories {
			results = append(results, SearchResult{
				ID:            m.ID,
				Bucket:        m.Bucket,
				Scope:         m.Scope,
				Title:         m.Title,
				Content:       m.Content,
				Tags:          m.Tags,
				Mentions:      m.Mentions,
				SourceHarness: m.SourceHarness,
				SourceRef:     m.SourceRef,
				AuthorProfile: m.AuthorProfile,
				VerifiedAt:    m.VerifiedAt,
				RelatedID:     m.RelatedID,
				CreatedAt:     m.CreatedAt,
				UpdatedAt:     m.UpdatedAt,
				Score:         0,
				FTSScore:      0,
				VectorScore:   0,
			})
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
	mode, _, scored, err := s.rankMemories(ctx, qClean, bucket, scope, "", ftsLimit, 0, limit, p.RRFK, p.RecencyHalfLifeDays)
	if err != nil {
		return SearchResponse{}, err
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
			Mentions:      m.Mentions,
			SourceHarness: m.SourceHarness,
			SourceRef:     m.SourceRef,
			AuthorProfile: m.AuthorProfile,
			VerifiedAt:    m.VerifiedAt,
			RelatedID:     m.RelatedID,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Score:         round6(entry.combined),
			FTSScore:      round6(entry.ftsScore),
			VectorScore:   round6(entry.vectorScore),
		})
	}

	if !p.NoTrack {
		if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
			return SearchResponse{}, err
		}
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
	if err := validateRankParams(p.RRFK, p.RecencyHalfLifeDays); err != nil {
		return IndexResponse{}, err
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
		whereSQL, whereParams := buildWhereClause(bucket, scope)
		now := UTCNowISO()
		sqlQuery := `SELECT ` + memoryColsAliased + `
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
				Mentions:        m.Mentions,
				Summary:         MakeSummary(m.Content),
				SourceHarness:   m.SourceHarness,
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

	ftsLimit := (offset + limit) * 5
	if ftsLimit < 200 {
		ftsLimit = 200
	}
	mode, total, page, err := s.rankMemories(ctx, qClean, bucket, scope, tag, ftsLimit, offset, limit, p.RRFK, p.RecencyHalfLifeDays)
	if err != nil {
		return IndexResponse{}, err
	}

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
			Mentions:        m.Mentions,
			Summary:         MakeSummary(m.Content),
			SourceHarness:   m.SourceHarness,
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

type rankedItem struct {
	id        string
	score     float64
	updatedAt string
}

func assignRanks(entries []rankedItem) map[string]int {
	if len(entries) == 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].score != entries[j].score {
			return entries[i].score > entries[j].score
		}
		if entries[i].updatedAt != entries[j].updatedAt {
			return entries[i].updatedAt > entries[j].updatedAt
		}
		return entries[i].id < entries[j].id
	})
	ranks := make(map[string]int, len(entries))
	prevRank := 1
	for i, e := range entries {
		if i > 0 && math.Abs(entries[i-1].score-e.score) <= 1e-12 {
			ranks[e.id] = prevRank
			continue
		}
		rank := i + 1
		ranks[e.id] = rank
		prevRank = rank
	}
	return ranks
}

type scoredCandidate struct {
	id          string
	updatedAt   string
	combined    float64
	ftsScore    float64
	vectorScore float64
}

func (s *Store) rankMemories(
	ctx context.Context,
	query, bucket, scope, tag string,
	ftsLimit, offset, limit, rrfKOverride int,
	recencyOverride *float64,
) (string, int, []scoredMemory, error) {
	var queryVec []float64
	if s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, query)
		if err == nil && len(vec) > 0 {
			queryVec = vec
		}
	}

	queryNorm := vector.Norm(queryVec)
	if queryNorm > 0 {
		if err := s.ensureVectorCache(ctx); err != nil {
			return "", 0, nil, err
		}
	}

	ftsQuery := BuildFTSQuery(query)
	whereSQL, whereParams := buildWhereClause(bucket, scope)

	ftsScores := make(map[string]float64)
	vectorScores := make(map[string]float64)
	var ftsRanked []rankedItem
	var vecRanked []rankedItem
	byID := make(map[string]Memory)
	updatedAtByID := make(map[string]string)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rrfK := s.rrfK
	if rrfKOverride > 0 {
		rrfK = rrfKOverride
	}
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	halfLifeDays := s.recencyHalfLifeDays
	if recencyOverride != nil {
		halfLifeDays = *recencyOverride
	}
	nowTime := s.now().UTC()
	now := nowTime.Format(time.RFC3339)

	if ftsQuery != "" {
		ftsSQL := `SELECT ` + memoryColsAliased + `,
		                  bm25(memories_fts) AS bm25_rank
		           FROM memories_fts
		           JOIN memories m ON m.id = memories_fts.memory_id
		           WHERE memories_fts MATCH ?` + whereSQL + expiryFilter() + `
		           ORDER BY bm25_rank ASC
		           LIMIT ?`
		args := make([]any, 0, len(whereParams)+3)
		args = append(args, ftsQuery)
		args = append(args, whereParams...)
		args = append(args, now, ftsLimit)

		rows, err := s.db.QueryContext(ctx, ftsSQL, args...)
		if err != nil {
			return "", 0, nil, fmt.Errorf("query fts5: %w", err)
		}
		for rows.Next() {
			var (
				m              Memory
				tagsJSON       string
				lastAccessedAt sql.NullString
				expiresAt      sql.NullString
				mentionsJSON   sql.NullString
				verifiedAt     sql.NullString
				relatedID      sql.NullString
				bm25Rank       float64
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
				&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &mentionsJSON,
				&m.SourceRef, &m.AuthorProfile, &verifiedAt, &relatedID, &bm25Rank,
			); err != nil {
				_ = rows.Close()
				return "", 0, nil, fmt.Errorf("scan fts5 row: %w", err)
			}
			m.Tags = decodeTags(tagsJSON)
			m.Mentions = decodeMentions(mentionsJSON.String)
			if lastAccessedAt.Valid && lastAccessedAt.String != "" {
				val := lastAccessedAt.String
				m.LastAccessedAt = &val
			}
			if expiresAt.Valid && expiresAt.String != "" {
				val := expiresAt.String
				m.ExpiresAt = &val
			}
			if verifiedAt.Valid && verifiedAt.String != "" {
				val := verifiedAt.String
				m.VerifiedAt = &val
			}
			if relatedID.Valid && relatedID.String != "" {
				val := relatedID.String
				m.RelatedID = &val
			}
			if !hasExactTag(m.Tags, tag) {
				continue
			}
			rawBM25 := -bm25Rank
			if rawBM25 < 0 {
				rawBM25 = 0
			}
			ftsScores[m.ID] = rawBM25 / (1.0 + rawBM25)
			ftsRanked = append(ftsRanked, rankedItem{
				id:        m.ID,
				score:     rawBM25,
				updatedAt: m.UpdatedAt,
			})
			byID[m.ID] = m
			updatedAtByID[m.ID] = m.UpdatedAt
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return "", 0, nil, fmt.Errorf("iterate fts5 rows: %w", rowsErr)
		}
	}

	if queryNorm > 0 {
		scanEntries := func(entries map[string]cachedEmbedding) {
			for _, entry := range entries {
				if entry.expiresAt != "" && entry.expiresAt <= now {
					continue
				}
				if !hasExactTag(entry.tags, tag) {
					continue
				}
				sim := vector.CosineSimilarityWithNorms(queryVec, queryNorm, entry.vec, entry.norm)
				if sim > 0 {
					vectorScores[entry.id] = sim
					vecRanked = append(vecRanked, rankedItem{
						id:        entry.id,
						score:     sim,
						updatedAt: entry.updatedAt,
					})
					if _, exists := updatedAtByID[entry.id]; !exists {
						updatedAtByID[entry.id] = entry.updatedAt
					}
				}
			}
		}

		if bucket != "" && scope != "" {
			scanEntries(s.vecCache[bucketScope{bucket: bucket, scope: scope}])
		} else {
			for bs, entries := range s.vecCache {
				if bucket != "" && bs.bucket != bucket {
					continue
				}
				if scope != "" && bs.scope != scope {
					continue
				}
				scanEntries(entries)
			}
		}
	}

	mode := "fts5_only"
	if len(queryVec) > 0 {
		mode = "hybrid"
	}

	bm25Ranks := assignRanks(ftsRanked)
	var vectorRanks map[string]int
	if mode == "hybrid" {
		vectorRanks = assignRanks(vecRanked)
	}

	candidates := make([]scoredCandidate, 0, len(updatedAtByID))
	for id, updatedAt := range updatedAtByID {
		var rrfScore float64
		if rank, ok := bm25Ranks[id]; ok {
			rrfScore += 1.0 / float64(rrfK+rank)
		}
		if mode == "hybrid" {
			if rank, ok := vectorRanks[id]; ok {
				rrfScore += 1.0 / float64(rrfK+rank)
			}
		}
		if rrfScore <= 0 {
			continue
		}
		combined := rrfScore
		if halfLifeDays > 0 {
			if updatedTime, err := parseRFC3339(updatedAt); err == nil {
				ageDays := nowTime.Sub(updatedTime).Hours() / 24.0
				combined = applyRecencyWeight(rrfScore, ageDays, halfLifeDays)
			}
		}
		candidates = append(candidates, scoredCandidate{
			id:          id,
			updatedAt:   updatedAt,
			combined:    combined,
			ftsScore:    ftsScores[id],
			vectorScore: vectorScores[id],
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].combined != candidates[j].combined {
			return candidates[i].combined > candidates[j].combined
		}
		if candidates[i].updatedAt != candidates[j].updatedAt {
			return candidates[i].updatedAt > candidates[j].updatedAt
		}
		return candidates[i].id < candidates[j].id
	})

	total := len(candidates)
	window := sliceWindow(candidates, offset, limit)
	if len(window) == 0 {
		return mode, total, nil, nil
	}

	missingIDs := make([]string, 0, len(window))
	for _, c := range window {
		if _, ok := byID[c.id]; !ok {
			missingIDs = append(missingIDs, c.id)
		}
	}

	if len(missingIDs) > 0 {
		placeholders := strings.Repeat("?,", len(missingIDs))
		placeholders = placeholders[:len(placeholders)-1]
		fetchSQL := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE m.id IN (` + placeholders + `)` + expiryFilter()
		fetchArgs := make([]any, 0, len(missingIDs)+1)
		for _, id := range missingIDs {
			fetchArgs = append(fetchArgs, id)
		}
		fetchArgs = append(fetchArgs, now)

		rows, err := s.db.QueryContext(ctx, fetchSQL, fetchArgs...)
		if err != nil {
			return "", 0, nil, fmt.Errorf("fetch top-k vector memories: %w", err)
		}
		for rows.Next() {
			mem, scanErr := scanMemoryRow(rows)
			if scanErr != nil {
				_ = rows.Close()
				return "", 0, nil, fmt.Errorf("scan top-k vector memory: %w", scanErr)
			}
			byID[mem.ID] = mem
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return "", 0, nil, fmt.Errorf("iterate top-k vector memories: %w", rowsErr)
		}
	}

	scored := make([]scoredMemory, 0, len(window))
	for _, c := range window {
		m, ok := byID[c.id]
		if !ok {
			continue
		}
		scored = append(scored, scoredMemory{
			memory:      m,
			combined:    c.combined,
			ftsScore:    c.ftsScore,
			vectorScore: c.vectorScore,
		})
	}

	return mode, total, scored, nil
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
