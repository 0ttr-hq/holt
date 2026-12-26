package store

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/extract"
)

const summaryMaxRunes = 160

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
	Query   string
	Bucket  string
	Scope   string
	Limit   int
	Caller  string
	NoTrack bool

	// MaxTokens caps the estimated tokens returned; zero means no cap. The
	// first result is always kept.
	MaxTokens int
	// Superseded is demote (default), exclude, or include. Unless it is include,
	// a search with a query gives the place of a memory replaced in full to its
	// current replacement.
	Superseded string
	// Abstain is signal (default), strict, or off. Signal returns the ranked
	// results and flags weak evidence with status weak; strict drops the
	// results and reports status abstain; off skips the check.
	Abstain string
	// Now overrides the clock used for relative dates in the query.
	Now func() time.Time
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
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
	Score         float64  `json:"score"`
	FTSScore      float64  `json:"fts_score"`
	VectorScore   float64  `json:"vector_score"`

	OccurredAt   string       `json:"occurred_at,omitempty"`
	Authority    string       `json:"authority,omitempty"`
	Superseded   bool         `json:"superseded,omitempty"`
	SupersededBy string       `json:"superseded_by,omitempty"`
	StaleClaims  []StaleClaim `json:"stale_claims,omitempty"`

	// Outdated is "question" when the query asks about a part of this memory
	// that ReplacedBy, a later memory, replaces while the rest still holds, and
	// "note" when later memories replace every part of it.
	Outdated           string              `json:"outdated,omitempty"`
	ReplacedBy         string              `json:"replaced_by,omitempty"`
	OutdatedStatements []OutdatedStatement `json:"outdated_statements,omitempty"`
	// Replaces lists the outdated results that exclude mode left out in favor
	// of this one.
	Replaces []LeftOut `json:"replaces,omitempty"`
}

// SearchResponse is returned by GET /memories/search.
type SearchResponse struct {
	Query   string         `json:"query"`
	Mode    string         `json:"mode"`
	Count   int            `json:"count"`
	Results []SearchResult `json:"results"`

	Status          string       `json:"status"`
	Reason          string       `json:"reason,omitempty"`
	Conflicts       []Conflict   `json:"conflicts,omitempty"`
	CausalChain     []CausalLink `json:"causal_chain,omitempty"`
	EstimatedTokens int          `json:"estimated_tokens"`
	Arms            []string     `json:"arms,omitempty"`
}

// IndexParams configures a Phase 1 GET /memories/index query.
type IndexParams struct {
	Query  string
	Bucket string
	Scope  string
	Tag    string
	Limit  int
	Offset int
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

// Search fuses full-text, vector, graph, temporal, and salience rankings, or
// returns recent memories when query is empty. Results may exceed Limit by the
// memories pulled in to correct a stale claim, show the other side of a
// conflict, or complete a causal chain. Non-empty searches log a "search" access
// and increment access_count for each returned memory unless NoTrack is true.
// Empty-query recent listings never record accesses.
func (s *Store) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return SearchResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	scope := strings.TrimSpace(p.Scope)
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	superseded, err := normalizeMode(p.Superseded, supersededDemote, supersededDemote, supersededExclude, supersededInclude)
	if err != nil {
		return SearchResponse{}, validationErr("superseded " + err.Error())
	}
	abstain, err := normalizeMode(p.Abstain, abstainSignal, abstainSignal, abstainStrict, abstainOff)
	if err != nil {
		return SearchResponse{}, validationErr("abstain " + err.Error())
	}
	qClean := strings.TrimSpace(p.Query)
	if qClean == "" {
		return s.recent(ctx, bucket, scope, superseded, limit, p.MaxTokens)
	}

	queryVec, err := s.embedQuery(ctx, qClean)
	if err != nil {
		return SearchResponse{}, err
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	resp, err := s.searchRanked(ctx, rankRequest{
		query: qClean, bucket: bucket, scope: scope,
		ftsLimit: max(limit*5, 50), limit: limit,
		superseded: superseded, inPlace: true, detectWeak: abstain != abstainOff, dropWeak: abstain == abstainStrict, now: now(), queryVec: queryVec,
	}, p.MaxTokens)
	if err != nil {
		return SearchResponse{}, err
	}

	if !p.NoTrack {
		ids := make([]string, len(resp.Results))
		for i, r := range resp.Results {
			ids[i] = r.ID
		}
		if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
			return SearchResponse{}, err
		}
	}
	return resp, nil
}

func (s *Store) searchRanked(ctx context.Context, req rankRequest, maxTokens int) (SearchResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ranked, err := s.rankLocked(ctx, req)
	if err != nil {
		return SearchResponse{}, err
	}
	resp := SearchResponse{
		Query: req.query, Mode: ranked.mode, Results: []SearchResult{}, Status: statusOK, Arms: ranked.arms,
	}
	if len(ranked.page) == 0 {
		if ranked.missingTerm != "" {
			resp.Status = statusAbstain
			resp.Reason = fmt.Sprintf("no stored memory mentions %q", ranked.missingTerm)
		} else if req.detectWeak {
			resp.Status = statusAbstain
			resp.Reason = "no stored memory matches the query"
		}
		return resp, nil
	}

	a := &recall{
		db: searchQueries(s.db), bucket: req.bucket, scope: req.scope, mode: req.superseded,
		expiryNow: UTCNowISO(), superseded: ranked.superseded, items: ranked.page,
		query: req.query, now: req.now,
	}
	leading := a.ids()[:min(len(ranked.page), 2)]
	// Exclude leaves out what a replaced memory would have pulled in.
	if req.superseded == supersededDemote {
		a.displaced = ranked.displaced
	}
	if resp.Conflicts, err = a.surfaceConflicts(ctx, req.query, leading); err != nil {
		return SearchResponse{}, err
	}
	if len(resp.Conflicts) > 0 {
		resp.Status = statusConflict
	} else if ranked.missingTerm != "" {
		resp.Status = statusWeak
		resp.Reason = fmt.Sprintf("no stored memory mentions %q", ranked.missingTerm)
	}
	if extract.HasCausalIntent(req.query) {
		if resp.CausalChain, err = a.causalChain(ctx, leading); err != nil {
			return SearchResponse{}, err
		}
	}
	if err := a.pullWinners(ctx); err != nil {
		return SearchResponse{}, err
	}
	if resp.Results, resp.EstimatedTokens, err = a.finish(ctx, maxTokens); err != nil {
		return SearchResponse{}, err
	}
	resp.Count = len(resp.Results)
	return resp, nil
}

func (s *Store) recent(ctx context.Context, bucket, scope, superseded string, limit, maxTokens int) (SearchResponse, error) {
	whereSQL, args := buildWhereClause(bucket, scope)
	now := UTCNowISO()
	args = append(args, now)
	excludeSQL := ""
	if superseded == supersededExclude {
		excludeSQL = ` AND NOT EXISTS (SELECT 1 FROM memories w
			WHERE w.id = m.superseded_by AND (w.expires_at IS NULL OR w.expires_at > ?))`
		args = append(args, now)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	memories, err := queryMemories(ctx, s.db, "SELECT "+memoryColumns+" FROM memories m WHERE 1=1"+
		whereSQL+expiryFilter()+excludeSQL+" ORDER BY m.updated_at DESC, m.id ASC LIMIT ?", append(args, limit)...)
	if err != nil {
		return SearchResponse{}, err
	}
	r := &ranker{db: s.db, expiryNow: now}
	r.whereSQL, r.whereArgs = buildWhereClause(bucket, scope)
	a := &recall{db: s.db, bucket: bucket, scope: scope, mode: superseded, expiryNow: now}
	if a.superseded, err = r.loadSuperseded(ctx); err != nil {
		return SearchResponse{}, err
	}
	for _, m := range memories {
		a.items = append(a.items, scoredMemory{memory: m})
	}
	slices.SortStableFunc(a.items, func(x, y scoredMemory) int {
		if a.demoted(x.memory.ID) == a.demoted(y.memory.ID) {
			return 0
		}
		if a.demoted(y.memory.ID) {
			return -1
		}
		return 1
	})
	results, tokens, err := a.finish(ctx, maxTokens)
	if err != nil {
		return SearchResponse{}, err
	}
	return SearchResponse{
		Mode: "recent", Count: len(results), Results: results, Status: statusOK, EstimatedTokens: tokens,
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
		whereSQL, whereParams := buildWhereClause(bucket, scope)
		now := UTCNowISO()
		sqlQuery := `SELECT m.id, m.bucket, m.scope, m.title, m.content, m.tags_json,
		                    m.source_harness, m.occurrence_count, m.access_count,
		                    m.last_accessed_at, m.created_at, m.updated_at, m.expires_at
		             FROM memories m
		             WHERE 1=1` + whereSQL + expiryFilter() + `
		             ORDER BY m.updated_at DESC, m.id ASC`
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
	queryVec, err := s.embedQuery(ctx, qClean)
	if err != nil {
		return IndexResponse{}, err
	}
	s.mu.RLock()
	ranked, err := s.rankLocked(ctx, rankRequest{
		query: qClean, bucket: bucket, scope: scope, tag: tag,
		ftsLimit: ftsLimit, offset: offset, limit: limit,
		superseded: supersededDemote, now: time.Now(), queryVec: queryVec,
	})
	s.mu.RUnlock()
	if err != nil {
		return IndexResponse{}, err
	}

	items := make([]IndexItem, 0, len(ranked.page))
	for _, entry := range ranked.page {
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
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
			UpdatedAt:       m.UpdatedAt,
			Score:           &scoreVal,
		})
	}
	return IndexResponse{
		Query:  qClean,
		Mode:   ranked.mode,
		Count:  len(items),
		Total:  ranked.total,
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
