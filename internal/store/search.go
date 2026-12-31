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
	// IndexSummaryMaxRunes is the hard rune cap for standardized phase-1 memory_index headlines.
	IndexSummaryMaxRunes = 180

	summaryMaxRunes    = 400
	recencyBlendWeight = 0.5

	indexSummarySep          = " | "
	indexSummaryDefaultID    = "unknown"
	indexSummaryDefaultDate  = "0000-00-00"
	indexSummaryDefaultDom   = "domain:general"
	indexSummaryDefaultTitle = "Untitled"
	indexSummaryMinTitleCap  = 16
	indexSummaryMaxDomShare  = 64
)

// TierHalfLifeDays returns the default recency decay half-life in days for tier.
// World-fact memories are durable (0 disables automatic decay unless configured),
// operational memories decay with a 30-day half-life, and ephemeral memories
// decay with a 7-day half-life.
func TierHalfLifeDays(tier string) float64 {
	switch tier {
	case TierOperational:
		return 30.0
	case TierEphemeral:
		return 7.0
	case TierWorldFact:
		return 0.0
	default:
		return 0.0
	}
}

// AccessDecayBoost returns a gentle multiplicative boost based on access_count,
// capped at 1.5x. Returns 1.0 when accessCount <= 0.
func AccessDecayBoost(accessCount int) float64 {
	if accessCount <= 0 {
		return 1.0
	}
	return math.Min(1.5, 1.0+0.1*math.Log1p(float64(accessCount)))
}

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

func latestActivityTime(updatedAt, lastAccessedAt string) (time.Time, bool) {
	var (
		best time.Time
		ok   bool
	)
	if updatedAt != "" {
		if t, err := parseRFC3339(updatedAt); err == nil {
			best = t
			ok = true
		}
	}
	if lastAccessedAt != "" {
		if t, err := parseRFC3339(lastAccessedAt); err == nil {
			if !ok || t.After(best) {
				best = t
				ok = true
			}
		}
	}
	return best, ok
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

func sanitizeIndexField(raw string) string {
	replaced := strings.ReplaceAll(raw, "|", "-")
	return strings.Join(strings.Fields(replaced), " ")
}

func isYYYYMMDD(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseIndexDate(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if t, err := parseRFC3339(trimmed); err == nil {
		u := t.UTC()
		if y := u.Year(); y >= 0 && y <= 9999 {
			return u.Format("2006-01-02"), true
		}
		return "", false
	}
	if len(trimmed) >= 10 {
		prefix := trimmed[:10]
		if len(trimmed) == 10 || trimmed[10] < '0' || trimmed[10] > '9' {
			if isYYYYMMDD(prefix) {
				if _, err := time.Parse("2006-01-02", prefix); err == nil {
					return prefix, true
				}
			}
		}
	}
	return "", false
}

func indexDate(updatedAt, createdAt string) string {
	if d, ok := parseIndexDate(updatedAt); ok {
		return d
	}
	if d, ok := parseIndexDate(createdAt); ok {
		return d
	}
	return indexSummaryDefaultDate
}

func domainSlug(raw string) string {
	noPipes := strings.ReplaceAll(raw, "|", "")
	lower := strings.ToLower(noPipes)
	fields := strings.Fields(lower)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, "-")
}

func indexDomainTag(m Memory) string {
	for _, tag := range m.Tags {
		norm, err := normalizeDomainTag(tag)
		if err == nil && !strings.Contains(norm, "|") {
			return norm
		}
	}
	if slug := domainSlug(m.Scope); slug != "" {
		return domainTagPrefix + slug
	}
	if slug := domainSlug(m.Bucket); slug != "" {
		return domainTagPrefix + slug
	}
	return indexSummaryDefaultDom
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimRight(string(runes[:maxRunes]), " ")
}

func truncateIndexTitle(title string, budget int) string {
	runes := []rune(title)
	if len(runes) <= budget {
		return title
	}
	if budget > 3 {
		trimmed := strings.TrimRight(string(runes[:budget-3]), " ")
		return trimmed + "..."
	}
	return strings.TrimRight(string(runes[:budget]), " ")
}

// FormatIndexSummary formats a memory into a deterministic single-line 4-field
// headline capped at IndexSummaryMaxRunes runes:
// "<id> | <YYYY-MM-DD> | <domain_tag> | <distilled_title>".
func FormatIndexSummary(m Memory) string {
	id := sanitizeIndexField(m.ID)
	if id == "" {
		id = indexSummaryDefaultID
	}

	date := indexDate(m.UpdatedAt, m.CreatedAt)
	domain := indexDomainTag(m)

	title := sanitizeIndexField(m.Title)
	if title == "" {
		title = sanitizeIndexField(m.Content)
	}
	if title == "" {
		title = indexSummaryDefaultTitle
	}

	const fixedOverhead = 3*len(indexSummarySep) + len(indexSummaryDefaultDate) // 9 + 10 = 19 runes
	idRunes := utf8.RuneCountInString(id)
	domRunes := utf8.RuneCountInString(domain)

	if fixedOverhead+idRunes+domRunes >= IndexSummaryMaxRunes {
		maxIDDom := IndexSummaryMaxRunes - fixedOverhead - indexSummaryMinTitleCap
		maxDomShare := indexSummaryMaxDomShare
		maxIDShare := maxIDDom - maxDomShare

		switch {
		case idRunes <= maxIDShare:
			domain = truncateRunes(domain, maxIDDom-idRunes)
		case domRunes <= maxDomShare:
			id = truncateRunes(id, maxIDDom-domRunes)
		default:
			id = truncateRunes(id, maxIDShare)
			domain = truncateRunes(domain, maxDomShare)
		}
		idRunes = utf8.RuneCountInString(id)
		domRunes = utf8.RuneCountInString(domain)
	}

	prefix := id + indexSummarySep + date + indexSummarySep + domain + indexSummarySep
	remaining := IndexSummaryMaxRunes - (fixedOverhead + idRunes + domRunes)
	title = truncateIndexTitle(title, remaining)
	return prefix + title
}

// SearchParams configures a GET /memories/search query.
type SearchParams struct {
	Query               string
	Mode                string
	Bucket              string
	Scope               string
	Profile             string
	AllScopes           bool
	Tier                string
	AsOf                string
	IncludeInvalid      bool
	IncludeArchived     bool
	Limit               int
	Caller              string
	NoTrack             bool
	RRFK                int
	RecencyHalfLifeDays *float64
	Domain              string
	DownrankWeight      *float64
}

// SearchResult is a single scored memory returned by GET /memories/search.
type SearchResult struct {
	ID            string       `json:"id"`
	Bucket        string       `json:"bucket"`
	Scope         string       `json:"scope"`
	Tier          string       `json:"tier"`
	Title         string       `json:"title"`
	Content       string       `json:"content"`
	Tags          []string     `json:"tags"`
	Mentions      []string     `json:"mentions,omitempty"`
	SourceHarness string       `json:"source_harness"`
	SourceRef     string       `json:"source_ref,omitempty"`
	AuthorProfile string       `json:"author_profile,omitempty"`
	VerifiedAt    *string      `json:"verified_at,omitempty"`
	RelatedID     *string      `json:"related_id,omitempty"`
	ValidAt       *string      `json:"valid_at,omitempty"`
	InvalidAt     *string      `json:"invalid_at,omitempty"`
	ArchivedAt    *string      `json:"archived_at,omitempty"`
	CreatedAt     string       `json:"created_at"`
	UpdatedAt     string       `json:"updated_at"`
	Pinned        bool         `json:"pinned,omitempty"`
	LockedUntil   *string      `json:"locked_until,omitempty"`
	Score         float64      `json:"score"`
	FTSScore      float64      `json:"fts_score"`
	VectorScore   float64      `json:"vector_score"`
	Superseded    bool         `json:"superseded,omitempty"`
	SupersededBy  string       `json:"superseded_by,omitempty"`
	StaleClaims   []StaleClaim `json:"stale_claims,omitempty"`
}

// SearchResponse is returned by GET /memories/search.
type SearchResponse struct {
	Query     string         `json:"query"`
	Mode      string         `json:"mode"`
	Status    string         `json:"status"`
	Count     int            `json:"count"`
	Results   []SearchResult `json:"results"`
	Conflicts []Conflict     `json:"conflicts,omitempty"`
}

// IndexParams configures a Phase 1 GET /memories/index query.
type IndexParams struct {
	Query               string
	Bucket              string
	Scope               string
	Profile             string
	AllScopes           bool
	Tier                string
	AsOf                string
	IncludeInvalid      bool
	IncludeArchived     bool
	Tag                 string
	Limit               int
	Offset              int
	RRFK                int
	RecencyHalfLifeDays *float64
	Domain              string
	DownrankWeight      *float64
}

// IndexItem is a lightweight memory summary returned by GET /memories/index.
type IndexItem struct {
	ID              string   `json:"id"`
	Bucket          string   `json:"bucket"`
	Scope           string   `json:"scope"`
	Tier            string   `json:"tier"`
	Title           string   `json:"title"`
	Tags            []string `json:"tags"`
	Mentions        []string `json:"mentions,omitempty"`
	Summary         string   `json:"summary"`
	SourceHarness   string   `json:"source_harness"`
	ValidAt         *string  `json:"valid_at,omitempty"`
	InvalidAt       *string  `json:"invalid_at,omitempty"`
	ArchivedAt      *string  `json:"archived_at,omitempty"`
	OccurrenceCount int      `json:"occurrence_count"`
	AccessCount     int      `json:"access_count"`
	UpdatedAt       string   `json:"updated_at"`
	Pinned          bool     `json:"pinned,omitempty"`
	LockedUntil     *string  `json:"locked_until,omitempty"`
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

const profileScopePrefix = "profile:"

func normalizeProfileScope(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, profileScopePrefix) {
		name := strings.TrimSpace(strings.TrimPrefix(lower, profileScopePrefix))
		if name == "" {
			return "", validationErr("profile must specify a non-empty name")
		}
		return profileScopePrefix + name, nil
	}
	return profileScopePrefix + lower, nil
}

func parseScopeFilter(raw string) ([]string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false, nil
	}
	if trimmed == "*" {
		return nil, true, nil
	}
	if !strings.Contains(trimmed, ",") {
		return []string{trimmed}, false, nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[string]struct{}, len(parts))
	scopes := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, false, validationErr("scope list must not contain empty elements")
		}
		if item == "*" {
			return nil, false, validationErr("scope '*' cannot be combined with other scopes")
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		scopes = append(scopes, item)
	}
	return scopes, false, nil
}

type searchFilter struct {
	bucket          string
	scopes          []string
	profileScope    string
	allScopes       bool
	tier            string
	asOf            string
	now             string
	includeInvalid  bool
	includeArchived bool
}

func (f searchFilter) matchesScope(scope string) bool {
	if f.allScopes {
		return true
	}
	if len(f.scopes) > 0 {
		for _, allowed := range f.scopes {
			if scope == allowed {
				return true
			}
		}
		return false
	}
	if f.profileScope != "" {
		lower := strings.ToLower(scope)
		return lower == f.profileScope || !strings.HasPrefix(lower, profileScopePrefix)
	}
	return true
}

func (f searchFilter) sqlWhere(includeBucketScope bool) (string, []any) {
	var clauses []string
	var params []any

	if includeBucketScope {
		if f.bucket != "" {
			clauses = append(clauses, "m.bucket = ?")
			params = append(params, f.bucket)
		}
		if !f.allScopes {
			switch {
			case len(f.scopes) == 1:
				clauses = append(clauses, "m.scope = ?")
				params = append(params, f.scopes[0])
			case len(f.scopes) > 1:
				placeholders := strings.Repeat("?,", len(f.scopes))
				placeholders = placeholders[:len(placeholders)-1]
				clauses = append(clauses, "m.scope IN ("+placeholders+")")
				for _, sc := range f.scopes {
					params = append(params, sc)
				}
			case f.profileScope != "":
				clauses = append(clauses, "(LOWER(m.scope) = ? OR LOWER(m.scope) NOT LIKE 'profile:%')")
				params = append(params, f.profileScope)
			}
		}
	}
	if f.tier != "" {
		clauses = append(clauses, "m.tier = ?")
		params = append(params, f.tier)
	}

	if f.asOf != "" {
		clauses = append(clauses, "COALESCE(NULLIF(m.valid_at, ''), m.created_at) <= ?")
		params = append(params, f.asOf)
		clauses = append(clauses, "(m.invalid_at IS NULL OR m.invalid_at = '' OR m.invalid_at > ?)")
		params = append(params, f.asOf)
		clauses = append(clauses, "(m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)")
		params = append(params, f.asOf)
		if !f.includeArchived {
			clauses = append(clauses, "(m.archived_at IS NULL OR m.archived_at = '' OR m.archived_at > ?)")
			params = append(params, f.asOf)
		}
	} else {
		if !f.includeInvalid {
			clauses = append(clauses, "(m.valid_at IS NULL OR m.valid_at = '' OR m.valid_at <= ?)")
			params = append(params, f.now)
			clauses = append(clauses, "(m.invalid_at IS NULL OR m.invalid_at = '' OR m.invalid_at > ?)")
			params = append(params, f.now)
		}
		if !f.includeArchived {
			clauses = append(clauses, "(m.archived_at IS NULL OR m.archived_at = '')")
		}
		clauses = append(clauses, "(m.expires_at IS NULL OR m.expires_at = '' OR m.expires_at > ?)")
		params = append(params, f.now)
	}

	if len(clauses) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(clauses, " AND "), params
}

func (f searchFilter) matchesCached(entry cachedEmbedding) bool {
	if f.tier != "" && entry.tier != f.tier {
		return false
	}
	if f.asOf != "" {
		effValid := entry.validAt
		if effValid == "" {
			effValid = entry.createdAt
		}
		if effValid > f.asOf {
			return false
		}
		if entry.invalidAt != "" && entry.invalidAt <= f.asOf {
			return false
		}
		if entry.expiresAt != "" && entry.expiresAt <= f.asOf {
			return false
		}
		if !f.includeArchived && entry.archivedAt != "" && entry.archivedAt <= f.asOf {
			return false
		}
		return true
	}

	if !f.includeInvalid {
		if entry.validAt != "" && entry.validAt > f.now {
			return false
		}
		if entry.invalidAt != "" && entry.invalidAt <= f.now {
			return false
		}
	}
	if !f.includeArchived && entry.archivedAt != "" {
		return false
	}
	if entry.expiresAt != "" && entry.expiresAt <= f.now {
		return false
	}
	return true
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

func normalizeSearchMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "hybrid":
		return "hybrid", nil
	case "fts", "fts5", "fts5_only":
		return "fts", nil
	case "vector", "vec":
		return "vector", nil
	default:
		return "", validationErr("mode must be 'hybrid', 'fts', or 'vector'")
	}
}

// Search performs hybrid (BM25 + cosine) or FTS5-only search, or returns recent
// memories when query is empty. Non-empty searches log a "search" access and
// increment access_count for each returned memory unless NoTrack is true.
// Empty-query recent listings never record accesses.
func (s *Store) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	searchMode, err := normalizeSearchMode(p.Mode)
	if err != nil {
		return SearchResponse{}, err
	}
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return SearchResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	tier := strings.TrimSpace(p.Tier)
	if tier != "" && !IsValidTier(tier) {
		return SearchResponse{}, validationErr("tier must be 'world-fact', 'operational', or 'ephemeral'")
	}
	asOf := strings.TrimSpace(p.AsOf)
	if asOf != "" {
		normalized, err := normalizeTimestamp(asOf, "as_of")
		if err != nil {
			return SearchResponse{}, err
		}
		asOf = normalized
	}
	if err := validateRankParams(p.RRFK, p.RecencyHalfLifeDays); err != nil {
		return SearchResponse{}, err
	}
	effectiveDomain := ""
	if strings.TrimSpace(p.Domain) != "" {
		normalizedDomain, err := normalizeDomainTag(p.Domain)
		if err != nil {
			return SearchResponse{}, err
		}
		effectiveDomain = normalizedDomain
	}
	if p.DownrankWeight != nil {
		if err := validateDownrankWeight(*p.DownrankWeight); err != nil {
			return SearchResponse{}, err
		}
	}
	scopes, scopeAll, err := parseScopeFilter(p.Scope)
	if err != nil {
		return SearchResponse{}, err
	}
	profileScope, err := normalizeProfileScope(p.Profile)
	if err != nil {
		return SearchResponse{}, err
	}
	allScopes := p.AllScopes || scopeAll
	limit := p.Limit
	if limit < 1 {
		limit = 1
	} else if limit > 100 {
		limit = 100
	}
	qClean := strings.TrimSpace(p.Query)

	if qClean == "" {
		s.mu.RLock()
		now := s.now().UTC().Format(time.RFC3339)
		flt := searchFilter{
			bucket:          bucket,
			scopes:          scopes,
			profileScope:    profileScope,
			allScopes:       allScopes,
			tier:            tier,
			asOf:            asOf,
			now:             now,
			includeInvalid:  p.IncludeInvalid,
			includeArchived: p.IncludeArchived,
		}
		whereSQL, whereParams := flt.sqlWhere(true)
		sqlQuery := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE 1=1` + whereSQL + `
		             ORDER BY m.updated_at DESC
		             LIMIT ?`
		args := append(append([]any{}, whereParams...), limit)

		rows, err := s.readDB.QueryContext(ctx, sqlQuery, args...)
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
		recentIDs := make([]string, 0, len(memories))
		for _, m := range memories {
			recentIDs = append(recentIDs, m.ID)
			results = append(results, SearchResult{
				ID:            m.ID,
				Bucket:        m.Bucket,
				Scope:         m.Scope,
				Tier:          m.Tier,
				Title:         m.Title,
				Content:       m.Content,
				Tags:          m.Tags,
				Mentions:      m.Mentions,
				SourceHarness: m.SourceHarness,
				SourceRef:     m.SourceRef,
				AuthorProfile: m.AuthorProfile,
				VerifiedAt:    m.VerifiedAt,
				RelatedID:     m.RelatedID,
				ValidAt:       m.ValidAt,
				InvalidAt:     m.InvalidAt,
				ArchivedAt:    m.ArchivedAt,
				CreatedAt:     m.CreatedAt,
				UpdatedAt:     m.UpdatedAt,
				Pinned:        m.Pinned,
				LockedUntil:   m.LockedUntil,
				Score:         0,
				FTSScore:      0,
				VectorScore:   0,
			})
		}

		status, conflicts, err := s.annotateSearchResults(ctx, results, recentIDs)
		if err != nil {
			return SearchResponse{}, err
		}

		return SearchResponse{
			Query:     qClean,
			Mode:      "recent",
			Status:    status,
			Count:     len(results),
			Results:   results,
			Conflicts: conflicts,
		}, nil
	}

	ftsLimit := limit * 5
	if ftsLimit < 50 {
		ftsLimit = 50
	}
	mode, _, scored, err := s.rankMemories(
		ctx, qClean, searchMode,
		searchFilter{
			bucket:          bucket,
			scopes:          scopes,
			profileScope:    profileScope,
			allScopes:       allScopes,
			tier:            tier,
			asOf:            asOf,
			includeInvalid:  p.IncludeInvalid,
			includeArchived: p.IncludeArchived,
		},
		"", ftsLimit, 0, limit, p.RRFK, p.RecencyHalfLifeDays,
		effectiveDomain, p.DownrankWeight,
	)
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
			Tier:          m.Tier,
			Title:         m.Title,
			Content:       m.Content,
			Tags:          m.Tags,
			Mentions:      m.Mentions,
			SourceHarness: m.SourceHarness,
			SourceRef:     m.SourceRef,
			AuthorProfile: m.AuthorProfile,
			VerifiedAt:    m.VerifiedAt,
			RelatedID:     m.RelatedID,
			ValidAt:       m.ValidAt,
			InvalidAt:     m.InvalidAt,
			ArchivedAt:    m.ArchivedAt,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
			Pinned:        m.Pinned,
			LockedUntil:   m.LockedUntil,
			Score:         round6(entry.combined),
			FTSScore:      round6(entry.ftsScore),
			VectorScore:   round6(entry.vectorScore),
		})
	}

	status, conflicts, err := s.annotateSearchResults(ctx, results, ids)
	if err != nil {
		return SearchResponse{}, err
	}

	if !p.NoTrack {
		if err := s.recordSearchAccesses(ctx, ids, qClean, p.Caller); err != nil {
			return SearchResponse{}, err
		}
	}

	return SearchResponse{
		Query:     qClean,
		Mode:      mode,
		Status:    status,
		Count:     len(results),
		Results:   results,
		Conflicts: conflicts,
	}, nil
}

func (s *Store) annotateSearchResults(ctx context.Context, results []SearchResult, ids []string) (string, []Conflict, error) {
	if len(ids) == 0 {
		return "ok", nil, nil
	}
	s.mu.RLock()
	now := s.now().UTC().Format(time.RFC3339)
	staleByID, hasLiveClaim, conflicts, err := s.querySearchAnnotationsLocked(ctx, ids, now)
	s.mu.RUnlock()
	if err != nil {
		return "", nil, err
	}
	for i := range results {
		stale := staleByID[results[i].ID]
		if len(stale) > 0 {
			results[i].StaleClaims = stale
			if !hasLiveClaim[results[i].ID] {
				results[i].Superseded = true
				results[i].SupersededBy = stale[0].SupersededBy
			}
		}
	}
	status := "ok"
	if len(conflicts) > 0 {
		status = "conflict"
	}
	return status, conflicts, nil
}

// Index returns lightweight memory summaries for Phase 1 two-phase recall.
func (s *Store) Index(ctx context.Context, p IndexParams) (IndexResponse, error) {
	bucket := strings.TrimSpace(p.Bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return IndexResponse{}, validationErr("bucket must be 'personal' or 'team'")
	}
	tier := strings.TrimSpace(p.Tier)
	if tier != "" && !IsValidTier(tier) {
		return IndexResponse{}, validationErr("tier must be 'world-fact', 'operational', or 'ephemeral'")
	}
	asOf := strings.TrimSpace(p.AsOf)
	if asOf != "" {
		normalized, err := normalizeTimestamp(asOf, "as_of")
		if err != nil {
			return IndexResponse{}, err
		}
		asOf = normalized
	}
	if err := validateRankParams(p.RRFK, p.RecencyHalfLifeDays); err != nil {
		return IndexResponse{}, err
	}
	effectiveDomain := ""
	if strings.TrimSpace(p.Domain) != "" {
		normalizedDomain, err := normalizeDomainTag(p.Domain)
		if err != nil {
			return IndexResponse{}, err
		}
		effectiveDomain = normalizedDomain
	}
	if p.DownrankWeight != nil {
		if err := validateDownrankWeight(*p.DownrankWeight); err != nil {
			return IndexResponse{}, err
		}
	}
	scopes, scopeAll, err := parseScopeFilter(p.Scope)
	if err != nil {
		return IndexResponse{}, err
	}
	profileScope, err := normalizeProfileScope(p.Profile)
	if err != nil {
		return IndexResponse{}, err
	}
	allScopes := p.AllScopes || scopeAll
	tag := strings.TrimSpace(p.Tag)
	if effectiveDomain == "" && strings.HasPrefix(tag, domainTagPrefix) {
		if norm, err := normalizeDomainTag(tag); err == nil {
			effectiveDomain = norm
		}
	}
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
		s.mu.RLock()
		now := s.now().UTC().Format(time.RFC3339)
		flt := searchFilter{
			bucket:          bucket,
			scopes:          scopes,
			profileScope:    profileScope,
			allScopes:       allScopes,
			tier:            tier,
			asOf:            asOf,
			now:             now,
			includeInvalid:  p.IncludeInvalid,
			includeArchived: p.IncludeArchived,
		}
		whereSQL, whereParams := flt.sqlWhere(true)
		sqlQuery := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE 1=1` + whereSQL + `
		             ORDER BY m.updated_at DESC`

		rows, err := s.readDB.QueryContext(ctx, sqlQuery, whereParams...)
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
				Tier:            m.Tier,
				Title:           m.Title,
				Tags:            m.Tags,
				Mentions:        m.Mentions,
				Summary:         FormatIndexSummary(m),
				SourceHarness:   m.SourceHarness,
				ValidAt:         m.ValidAt,
				InvalidAt:       m.InvalidAt,
				ArchivedAt:      m.ArchivedAt,
				OccurrenceCount: m.OccurrenceCount,
				AccessCount:     m.AccessCount,
				UpdatedAt:       m.UpdatedAt,
				Pinned:          m.Pinned,
				LockedUntil:     m.LockedUntil,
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
	mode, total, page, err := s.rankMemories(
		ctx, qClean, "hybrid",
		searchFilter{
			bucket:          bucket,
			scopes:          scopes,
			profileScope:    profileScope,
			allScopes:       allScopes,
			tier:            tier,
			asOf:            asOf,
			includeInvalid:  p.IncludeInvalid,
			includeArchived: p.IncludeArchived,
		},
		tag, ftsLimit, offset, limit, p.RRFK, p.RecencyHalfLifeDays,
		effectiveDomain, p.DownrankWeight,
	)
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
			Tier:            m.Tier,
			Title:           m.Title,
			Tags:            m.Tags,
			Mentions:        m.Mentions,
			Summary:         FormatIndexSummary(m),
			SourceHarness:   m.SourceHarness,
			ValidAt:         m.ValidAt,
			InvalidAt:       m.InvalidAt,
			ArchivedAt:      m.ArchivedAt,
			OccurrenceCount: m.OccurrenceCount,
			AccessCount:     m.AccessCount,
			UpdatedAt:       m.UpdatedAt,
			Pinned:          m.Pinned,
			LockedUntil:     m.LockedUntil,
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

type candidateMeta struct {
	updatedAt      string
	tier           string
	accessCount    int
	lastAccessedAt string
}

func (s *Store) rankMemories(
	ctx context.Context,
	query string,
	requestedMode string,
	flt searchFilter,
	tag string,
	ftsLimit, offset, limit, rrfKOverride int,
	recencyOverride *float64,
	effectiveDomain string,
	downrankWeightOverride *float64,
) (string, int, []scoredMemory, error) {
	runFTS := requestedMode != "vector"
	runVector := requestedMode != "fts"

	var queryVec []float64
	if runVector && s.embedder != nil {
		vec, err := s.embedder.Embed(ctx, query)
		if err == nil && len(vec) > 0 {
			queryVec = vec
		}
	}

	queryVec32 := vector.ToFloat32(queryVec)
	queryNorm := vector.Norm32(queryVec32)
	if runVector && queryNorm > 0 {
		if err := s.ensureVectorCache(ctx); err != nil {
			return "", 0, nil, err
		}
	}

	var ftsQuery string
	if runFTS {
		ftsQuery = BuildFTSQuery(query)
	}

	ftsScores := make(map[string]float64)
	vectorScores := make(map[string]float64)
	var ftsRanked []rankedItem
	var vecRanked []rankedItem
	byID := make(map[string]Memory)
	metaByID := make(map[string]candidateMeta)

	s.mu.RLock()
	defer s.mu.RUnlock()

	rrfK := s.rrfK
	if rrfKOverride > 0 {
		rrfK = rrfKOverride
	}
	if rrfK <= 0 {
		rrfK = DefaultRRFK
	}
	storeHalfLife := s.recencyHalfLifeDays
	storeDownrankWeight := s.downrankWeight
	if validateDownrankWeight(storeDownrankWeight) != nil {
		storeDownrankWeight = DefaultDownrankWeight
	}
	var domainDownranks map[string]downrankEntry
	if effectiveDomain != "" {
		var err error
		domainDownranks, err = s.loadDownranksForDomainLocked(ctx, effectiveDomain)
		if err != nil {
			return "", 0, nil, err
		}
	}
	nowTime := s.now().UTC()
	now := nowTime.Format(time.RFC3339)
	flt.now = now

	refTime := nowTime
	if flt.asOf != "" {
		if t, err := parseRFC3339(flt.asOf); err == nil {
			refTime = t
		}
	}

	whereSQL, whereParams := flt.sqlWhere(true)

	if ftsQuery != "" {
		ftsSQL := `SELECT ` + memoryColsAliased + `,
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

		rows, err := s.readDB.QueryContext(ctx, ftsSQL, args...)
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
				validAt        sql.NullString
				invalidAt      sql.NullString
				archivedAt     sql.NullString
				pinnedInt      int
				lockedUntil    sql.NullString
				bm25Rank       float64
			)
			if err := rows.Scan(
				&m.ID, &m.Bucket, &m.Scope, &m.Title, &m.Content, &tagsJSON,
				&m.SourceHarness, &m.OccurrenceCount, &m.AccessCount,
				&lastAccessedAt, &m.CreatedAt, &m.UpdatedAt, &expiresAt, &mentionsJSON,
				&m.SourceRef, &m.AuthorProfile, &verifiedAt, &relatedID,
				&m.Tier, &validAt, &invalidAt, &archivedAt,
				&pinnedInt, &lockedUntil, &bm25Rank,
			); err != nil {
				_ = rows.Close()
				return "", 0, nil, fmt.Errorf("scan fts5 row: %w", err)
			}
			if m.Tier == "" {
				m.Tier = DefaultTier
			}
			m.Tags = decodeTags(tagsJSON)
			m.Mentions = decodeMentions(mentionsJSON.String)
			m.Pinned = pinnedInt != 0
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
			if validAt.Valid && validAt.String != "" {
				val := validAt.String
				m.ValidAt = &val
			}
			if invalidAt.Valid && invalidAt.String != "" {
				val := invalidAt.String
				m.InvalidAt = &val
			}
			if archivedAt.Valid && archivedAt.String != "" {
				val := archivedAt.String
				m.ArchivedAt = &val
			}
			if lockedUntil.Valid && lockedUntil.String != "" {
				val := lockedUntil.String
				m.LockedUntil = &val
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
			metaByID[m.ID] = candidateMeta{
				updatedAt:      m.UpdatedAt,
				tier:           m.Tier,
				accessCount:    m.AccessCount,
				lastAccessedAt: ptrStrValue(m.LastAccessedAt),
			}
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
				if !flt.matchesCached(entry) {
					continue
				}
				if !hasExactTag(entry.tags, tag) {
					continue
				}
				sim := vector.CosineSimilarityWithNorms32(queryVec32, queryNorm, entry.vec, entry.norm)
				if sim > 0 {
					vectorScores[entry.id] = sim
					vecRanked = append(vecRanked, rankedItem{
						id:        entry.id,
						score:     sim,
						updatedAt: entry.updatedAt,
					})
					if _, exists := metaByID[entry.id]; !exists {
						metaByID[entry.id] = candidateMeta{
							updatedAt:      entry.updatedAt,
							tier:           entry.tier,
							accessCount:    entry.accessCount,
							lastAccessedAt: entry.lastAccessedAt,
						}
					}
				}
			}
		}

		if flt.bucket != "" && !flt.allScopes && len(flt.scopes) == 1 {
			scanEntries(s.vecCache[bucketScope{bucket: flt.bucket, scope: flt.scopes[0]}])
		} else {
			for bs, entries := range s.vecCache {
				if flt.bucket != "" && bs.bucket != flt.bucket {
					continue
				}
				if !flt.matchesScope(bs.scope) {
					continue
				}
				scanEntries(entries)
			}
		}
	}

	mode := "fts5_only"
	if requestedMode == "vector" {
		mode = "vector"
	} else if runVector && len(queryVec) > 0 {
		mode = "hybrid"
	}

	var bm25Ranks map[string]int
	if runFTS {
		bm25Ranks = assignRanks(ftsRanked)
	}
	var vectorRanks map[string]int
	if mode == "hybrid" || mode == "vector" {
		vectorRanks = assignRanks(vecRanked)
	}

	explicitDisabled := recencyOverride != nil && *recencyOverride == 0

	candidates := make([]scoredCandidate, 0, len(metaByID))
	for id, meta := range metaByID {
		var rrfScore float64
		if runFTS {
			if rank, ok := bm25Ranks[id]; ok {
				rrfScore += 1.0 / float64(rrfK+rank)
			}
		}
		if mode == "hybrid" || mode == "vector" {
			if rank, ok := vectorRanks[id]; ok {
				rrfScore += 1.0 / float64(rrfK+rank)
			}
		}
		if rrfScore <= 0 {
			continue
		}

		combined := rrfScore
		if !explicitDisabled {
			var effectiveHalfLife float64
			if recencyOverride != nil {
				effectiveHalfLife = *recencyOverride
			} else if storeHalfLife > 0 {
				tierHL := TierHalfLifeDays(meta.tier)
				if tierHL > 0 {
					effectiveHalfLife = math.Min(storeHalfLife, tierHL)
				} else {
					effectiveHalfLife = storeHalfLife
				}
			} else {
				effectiveHalfLife = TierHalfLifeDays(meta.tier)
			}

			boost := AccessDecayBoost(meta.accessCount)
			if effectiveHalfLife > 0 {
				ageDays := 0.0
				if actTime, ok := latestActivityTime(meta.updatedAt, meta.lastAccessedAt); ok {
					ageDays = refTime.Sub(actTime).Hours() / 24.0
				}
				combined = applyRecencyWeight(rrfScore, ageDays, effectiveHalfLife) * boost
			} else {
				combined = rrfScore * boost
			}
		}

		if effectiveDomain != "" {
			if rec, ok := domainDownranks[id]; ok && rec.count > 0 {
				w := storeDownrankWeight
				if downrankWeightOverride != nil {
					w = *downrankWeightOverride
				} else if rec.weight != nil {
					w = *rec.weight
				}
				combined *= math.Pow(w, float64(rec.count))
			}
		}

		candidates = append(candidates, scoredCandidate{
			id:          id,
			updatedAt:   meta.updatedAt,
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
		fetchWhereSQL, fetchWhereParams := flt.sqlWhere(false)
		fetchSQL := `SELECT ` + memoryColsAliased + `
		             FROM memories m
		             WHERE m.id IN (` + placeholders + `)` + fetchWhereSQL
		fetchArgs := make([]any, 0, len(missingIDs)+len(fetchWhereParams))
		for _, id := range missingIDs {
			fetchArgs = append(fetchArgs, id)
		}
		fetchArgs = append(fetchArgs, fetchWhereParams...)

		rows, err := s.readDB.QueryContext(ctx, fetchSQL, fetchArgs...)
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

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC().Format(time.RFC3339)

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

	for _, id := range ids {
		s.touchVectorCacheAccessLocked(id, now)
	}
	return nil
}
