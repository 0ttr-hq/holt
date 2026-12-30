package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/0ttr-hq/holt/internal/vector"
)

// ParityReport summarizes row-count, record-ID, field-level, and integrity
// parity across the memories table, memories_fts virtual table, SQLite
// embeddings, in-memory vecCache, and ListMemoriesWithEmbeddings.
type ParityReport struct {
	MemoriesCount            int
	FTSCount                 int
	SQLiteVectorCount        int
	VectorCacheCount         int
	ListedVectorCount        int
	MissingFromFTS           []string
	ExtraInFTS               []string
	DuplicateFTSIDs          []string
	FTSFieldMismatches       []string
	FTSIntegrityOK           bool
	MissingFromVectorCache   []string
	ExtraInVectorCache       []string
	MissingFromListedVectors []string
	ExtraInListedVectors     []string
}

type ftsComparableRow struct {
	title    string
	content  string
	tags     string
	scope    string
	mentions string
}

// CheckStorageParity verifies exact row-count, record-ID, and field-level
// parity across memories, memories_fts (including SQLite FTS5 integrity-check),
// SQLite embedding_json values, in-memory vecCache/vecCacheByID, and
// ListMemoriesWithEmbeddings.
func (s *Store) CheckStorageParity(ctx context.Context) (*ParityReport, error) {
	if err := s.ensureVectorCache(ctx); err != nil {
		return nil, fmt.Errorf("ensure vector cache for parity check: %w", err)
	}

	listed, err := s.ListMemoriesWithEmbeddings(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list memories with embeddings for parity check: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	report := &ParityReport{}
	var problems []string

	// 1. Load canonical rows from memories.
	memRows, err := s.db.QueryContext(
		ctx,
		`SELECT id, title, content, tags_json, scope, mentions, embedding_json FROM memories`,
	)
	if err != nil {
		return nil, fmt.Errorf("query memories for parity check: %w", err)
	}

	memExpected := make(map[string]ftsComparableRow)
	sqliteVecIDs := make(map[string]struct{})
	for memRows.Next() {
		var (
			id, title, content, tagsJSON, scope string
			mentionsJSON, embJSON               sql.NullString
		)
		if err := memRows.Scan(&id, &title, &content, &tagsJSON, &scope, &mentionsJSON, &embJSON); err != nil {
			_ = memRows.Close()
			return nil, fmt.Errorf("scan memory for parity check: %w", err)
		}
		memExpected[id] = ftsComparableRow{
			title:    title,
			content:  content,
			tags:     strings.Join(decodeTags(tagsJSON), " "),
			scope:    scope,
			mentions: strings.Join(decodeMentions(mentionsJSON.String), " "),
		}
		if embJSON.Valid && embJSON.String != "" {
			var vec []float32
			if err := json.Unmarshal([]byte(embJSON.String), &vec); err == nil && len(vec) > 0 && vector.Norm32(vec) > 0 {
				sqliteVecIDs[id] = struct{}{}
			}
		}
	}
	if err := memRows.Err(); err != nil {
		_ = memRows.Close()
		return nil, fmt.Errorf("iterate memories for parity check: %w", err)
	}
	if err := memRows.Close(); err != nil {
		return nil, fmt.Errorf("close memories rows for parity check: %w", err)
	}

	report.MemoriesCount = len(memExpected)
	report.SQLiteVectorCount = len(sqliteVecIDs)

	// 2. Load rows from memories_fts and compare counts, IDs, duplicates, and fields.
	ftsRows, err := s.db.QueryContext(
		ctx,
		`SELECT memory_id, title, content, tags, scope, mentions FROM memories_fts`,
	)
	if err != nil {
		return nil, fmt.Errorf("query memories_fts for parity check: %w", err)
	}

	ftsIDCounts := make(map[string]int)
	ftsSeen := make(map[string]struct{})
	for ftsRows.Next() {
		var id, title, content, tags, scope, mentions string
		if err := ftsRows.Scan(&id, &title, &content, &tags, &scope, &mentions); err != nil {
			_ = ftsRows.Close()
			return nil, fmt.Errorf("scan memories_fts for parity check: %w", err)
		}
		report.FTSCount++
		ftsIDCounts[id]++
		ftsSeen[id] = struct{}{}

		expected, ok := memExpected[id]
		if !ok {
			continue
		}
		var diffs []string
		if title != expected.title {
			diffs = append(diffs, fmt.Sprintf("title got %q want %q", title, expected.title))
		}
		if content != expected.content {
			diffs = append(diffs, fmt.Sprintf("content got %q want %q", content, expected.content))
		}
		if tags != expected.tags {
			diffs = append(diffs, fmt.Sprintf("tags got %q want %q", tags, expected.tags))
		}
		if scope != expected.scope {
			diffs = append(diffs, fmt.Sprintf("scope got %q want %q", scope, expected.scope))
		}
		if mentions != expected.mentions {
			diffs = append(diffs, fmt.Sprintf("mentions got %q want %q", mentions, expected.mentions))
		}
		if len(diffs) > 0 {
			report.FTSFieldMismatches = append(
				report.FTSFieldMismatches,
				fmt.Sprintf("%s: %s", id, strings.Join(diffs, ", ")),
			)
		}
	}
	if err := ftsRows.Err(); err != nil {
		_ = ftsRows.Close()
		return nil, fmt.Errorf("iterate memories_fts for parity check: %w", err)
	}
	if err := ftsRows.Close(); err != nil {
		return nil, fmt.Errorf("close memories_fts rows for parity check: %w", err)
	}

	for id := range memExpected {
		if _, ok := ftsSeen[id]; !ok {
			report.MissingFromFTS = append(report.MissingFromFTS, id)
		}
	}
	for id, count := range ftsIDCounts {
		if _, ok := memExpected[id]; !ok {
			report.ExtraInFTS = append(report.ExtraInFTS, id)
		}
		if count > 1 {
			report.DuplicateFTSIDs = append(report.DuplicateFTSIDs, id)
		}
	}
	sort.Strings(report.MissingFromFTS)
	sort.Strings(report.ExtraInFTS)
	sort.Strings(report.DuplicateFTSIDs)
	sort.Strings(report.FTSFieldMismatches)

	if report.FTSCount != report.MemoriesCount {
		problems = append(problems, fmt.Sprintf("row count drift: memories=%d memories_fts=%d", report.MemoriesCount, report.FTSCount))
	}
	if len(report.MissingFromFTS) > 0 {
		problems = append(problems, fmt.Sprintf("missing from memories_fts: %v", report.MissingFromFTS))
	}
	if len(report.ExtraInFTS) > 0 {
		problems = append(problems, fmt.Sprintf("extra in memories_fts: %v", report.ExtraInFTS))
	}
	if len(report.DuplicateFTSIDs) > 0 {
		problems = append(problems, fmt.Sprintf("duplicate memory_id in memories_fts: %v", report.DuplicateFTSIDs))
	}
	if len(report.FTSFieldMismatches) > 0 {
		problems = append(problems, fmt.Sprintf("memories_fts field mismatches: %v", report.FTSFieldMismatches))
	}

	// 3. Run built-in SQLite FTS5 integrity check.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO memories_fts(memories_fts) VALUES('integrity-check')`); err != nil {
		report.FTSIntegrityOK = false
		problems = append(problems, fmt.Sprintf("fts5 integrity-check failed: %v", err))
	} else {
		report.FTSIntegrityOK = true
	}

	// 4. Compare SQLite valid embedding IDs against vecCacheByID and vecCache.
	cacheIDs := make(map[string]struct{}, len(s.vecCacheByID))
	for id, bs := range s.vecCacheByID {
		cacheIDs[id] = struct{}{}
		bucketMap := s.vecCache[bs]
		if bucketMap == nil {
			problems = append(problems, fmt.Sprintf("vecCacheByID[%s] references missing bucket/scope %+v", id, bs))
		} else if _, ok := bucketMap[id]; !ok {
			problems = append(problems, fmt.Sprintf("vecCacheByID[%s] missing corresponding entry in vecCache[%+v]", id, bs))
		}
	}
	vecCacheTotal := 0
	for bs, bucketMap := range s.vecCache {
		for id := range bucketMap {
			vecCacheTotal++
			if _, ok := cacheIDs[id]; !ok {
				cacheIDs[id] = struct{}{}
				problems = append(problems, fmt.Sprintf("vecCache[%+v] contains %q missing from vecCacheByID", bs, id))
			} else if mappedBS := s.vecCacheByID[id]; mappedBS != bs {
				problems = append(problems, fmt.Sprintf("vecCache[%+v] contains %q but vecCacheByID points to %+v", bs, id, mappedBS))
			}
		}
	}
	report.VectorCacheCount = vecCacheTotal

	for id := range sqliteVecIDs {
		if _, ok := cacheIDs[id]; !ok {
			report.MissingFromVectorCache = append(report.MissingFromVectorCache, id)
		}
	}
	for id := range cacheIDs {
		if _, ok := sqliteVecIDs[id]; !ok {
			report.ExtraInVectorCache = append(report.ExtraInVectorCache, id)
		}
	}
	sort.Strings(report.MissingFromVectorCache)
	sort.Strings(report.ExtraInVectorCache)

	if len(report.MissingFromVectorCache) > 0 {
		problems = append(problems, fmt.Sprintf("missing from vecCache: %v", report.MissingFromVectorCache))
	}
	if len(report.ExtraInVectorCache) > 0 {
		problems = append(problems, fmt.Sprintf("extra in vecCache: %v", report.ExtraInVectorCache))
	}
	if vecCacheTotal != len(s.vecCacheByID) {
		problems = append(problems, fmt.Sprintf("vecCache entry count drift: vecCache=%d vecCacheByID=%d", vecCacheTotal, len(s.vecCacheByID)))
	}

	// 5. Compare SQLite valid embedding IDs against ListMemoriesWithEmbeddings.
	listedVecIDs := make(map[string]struct{})
	for _, item := range listed {
		vec32 := vector.ToFloat32(item.Embedding)
		if len(vec32) > 0 && vector.Norm32(vec32) > 0 {
			listedVecIDs[item.ID] = struct{}{}
		}
	}
	report.ListedVectorCount = len(listedVecIDs)

	for id := range sqliteVecIDs {
		if _, ok := listedVecIDs[id]; !ok {
			report.MissingFromListedVectors = append(report.MissingFromListedVectors, id)
		}
	}
	for id := range listedVecIDs {
		if _, ok := sqliteVecIDs[id]; !ok {
			report.ExtraInListedVectors = append(report.ExtraInListedVectors, id)
		}
	}
	sort.Strings(report.MissingFromListedVectors)
	sort.Strings(report.ExtraInListedVectors)

	if len(report.MissingFromListedVectors) > 0 {
		problems = append(problems, fmt.Sprintf("missing from ListMemoriesWithEmbeddings: %v", report.MissingFromListedVectors))
	}
	if len(report.ExtraInListedVectors) > 0 {
		problems = append(problems, fmt.Sprintf("extra in ListMemoriesWithEmbeddings: %v", report.ExtraInListedVectors))
	}

	if len(problems) > 0 {
		return report, fmt.Errorf("storage parity check failed: %s", strings.Join(problems, "; "))
	}
	return report, nil
}
