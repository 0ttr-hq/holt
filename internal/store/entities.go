package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// ExtractedEntity represents a deterministic entity extracted from memory or query text.
type ExtractedEntity struct {
	CanonicalName string
	EntityType    string
	Role          string
}

// EntityRef describes an entity linked to a memory.
type EntityRef struct {
	ID            string `json:"id"`
	CanonicalName string `json:"canonical_name"`
	EntityType    string `json:"entity_type"`
	Role          string `json:"role"`
}

var (
	urlRE        = regexp.MustCompile(`https?://[^\s<>"'\)\]]+`)
	backtickRE   = regexp.MustCompile("`([^`\\n]{2,64})`")
	pathTokenRE  = regexp.MustCompile(`(?:~/)?[A-Za-z0-9_.-]*(?:/[A-Za-z0-9_.-]+)+`)
	bareHostRE   = regexp.MustCompile(`\b(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?\.)+[a-zA-Z]{2,12}\b`)
	queryTokenRE = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_.:/-]{1,63}`)
)

var fileExtensions = map[string]bool{
	"go": true, "py": true, "js": true, "ts": true, "tsx": true, "jsx": true,
	"md": true, "txt": true, "json": true, "yaml": true, "yml": true, "toml": true,
	"sql": true, "db": true, "sh": true, "bash": true, "zsh": true, "env": true,
	"log": true, "svg": true, "png": true, "jpg": true, "jpeg": true, "gif": true,
	"css": true, "html": true, "htm": true, "xml": true, "csv": true, "ini": true,
	"cfg": true, "conf": true, "service": true, "sock": true, "lock": true,
	"mod": true, "sum": true, "rs": true, "c": true, "h": true, "cpp": true,
	"java": true, "rb": true, "php": true, "proto": true, "tf": true,
}

var pathPrefixes = map[string]bool{
	"etc": true, "usr": true, "var": true, "tmp": true, "home": true, "opt": true,
	"bin": true, "sbin": true, "lib": true, "dev": true, "proc": true, "sys": true,
	"internal": true, "cmd": true, "pkg": true, "src": true, "examples": true,
	"docs": true, "scripts": true, "config": true, "configs": true, "test": true,
	"tests": true, "lora": true, "brand": true,
}

func entityTypePriority(et string) int {
	switch et {
	case "repo":
		return 5
	case "path":
		return 4
	case "host":
		return 3
	case "identifier":
		return 2
	case "tag":
		return 1
	default:
		return 0
	}
}

// ExtractEntities deterministically extracts normalized entities from memory
// title, content, and tags without network or LLM calls.
func ExtractEntities(title, content string, tags []string) []ExtractedEntity {
	byName := make(map[string]ExtractedEntity)
	add := func(name, entityType, role string) {
		canon := strings.ToLower(strings.TrimSpace(name))
		canon = strings.Trim(canon, ".,;:!?\"'()[]{}")
		if len(canon) < 2 {
			return
		}
		if existing, ok := byName[canon]; ok {
			if entityTypePriority(entityType) > entityTypePriority(existing.EntityType) {
				byName[canon] = ExtractedEntity{
					CanonicalName: canon,
					EntityType:    entityType,
					Role:          role,
				}
			}
			return
		}
		byName[canon] = ExtractedEntity{
			CanonicalName: canon,
			EntityType:    entityType,
			Role:          role,
		}
	}

	// 1. Normalized lowercase tags
	for _, t := range tags {
		trimmed := strings.ToLower(strings.TrimSpace(t))
		if trimmed != "" {
			add(trimmed, "tag", "tag")
		}
	}

	combined := title + "\n" + content

	// 2. Backtick-quoted identifiers
	for _, m := range backtickRE.FindAllStringSubmatch(combined, -1) {
		if len(m) < 2 {
			continue
		}
		ident := strings.Join(strings.Fields(m[1]), " ")
		if ident != "" && len(ident) <= 64 {
			add(ident, "identifier", "mention")
		}
	}

	// 3. URLs -> hostnames (and strip URLs before path/repo matching so URL paths aren't misclassified)
	strippedURLs := urlRE.ReplaceAllStringFunc(combined, func(rawURL string) string {
		cleaned := strings.TrimRight(rawURL, ".,;:!?\"')]>")
		if u, err := url.Parse(cleaned); err == nil {
			host := strings.ToLower(u.Hostname())
			if host != "" {
				add(host, "host", "mention")
			}
		}
		return " "
	})

	// 4. Bare hostnames (excluding file extensions)
	for _, m := range bareHostRE.FindAllString(strippedURLs, -1) {
		lower := strings.ToLower(m)
		parts := strings.Split(lower, ".")
		tld := parts[len(parts)-1]
		if fileExtensions[tld] {
			continue
		}
		add(lower, "host", "mention")
	}

	// 5. Slash tokens: classify into file paths vs owner/repo slugs
	for _, rawTok := range pathTokenRE.FindAllString(strippedURLs, -1) {
		tok := strings.TrimRight(rawTok, ".,;:!?\"')]>")
		if tok == "" {
			continue
		}
		if isFilePath(tok) {
			add(tok, "path", "mention")
			continue
		}
		if isRepoSlug(tok) {
			add(tok, "repo", "mention")
		}
	}

	out := make([]ExtractedEntity, 0, len(byName))
	for _, e := range byName {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EntityType != out[j].EntityType {
			return out[i].EntityType < out[j].EntityType
		}
		return out[i].CanonicalName < out[j].CanonicalName
	})
	return out
}

func hasFileExtension(segment string) bool {
	idx := strings.LastIndex(segment, ".")
	if idx <= 0 || idx >= len(segment)-1 {
		return false
	}
	ext := strings.ToLower(segment[idx+1:])
	return fileExtensions[ext]
}

func isFilePath(tok string) bool {
	if strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "~/") || strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") {
		// Require at least one non-empty path segment after leading slash.
		trimmed := strings.TrimLeft(tok, "~/")
		return strings.Contains(trimmed, "/") || hasFileExtension(trimmed)
	}
	segments := strings.Split(tok, "/")
	if len(segments) >= 3 {
		return true
	}
	if len(segments) == 2 {
		if hasFileExtension(segments[1]) {
			return true
		}
		if pathPrefixes[strings.ToLower(segments[0])] {
			return true
		}
	}
	return false
}

func isRepoSlug(tok string) bool {
	if strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "~/") || strings.HasPrefix(tok, ".") {
		return false
	}
	segments := strings.Split(tok, "/")
	if len(segments) != 2 {
		return false
	}
	owner, repo := segments[0], segments[1]
	if len(owner) < 2 || len(repo) < 2 {
		return false
	}
	if isAllDigits(owner) || isAllDigits(repo) {
		return false
	}
	if hasFileExtension(repo) {
		return false
	}
	if pathPrefixes[strings.ToLower(owner)] {
		return false
	}
	return true
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// extractQueryCandidateNames returns normalized canonical entity names that
// might appear in the entities table for a given query string.
func extractQueryCandidateNames(query string) []string {
	seen := make(map[string]struct{})
	add := func(s string) {
		c := strings.ToLower(strings.Trim(strings.TrimSpace(s), ".,;:!?\"'()[]{}"))
		if len(c) >= 2 {
			seen[c] = struct{}{}
		}
	}

	for _, e := range ExtractEntities("", query, nil) {
		add(e.CanonicalName)
	}
	for _, tok := range queryTokenRE.FindAllString(query, -1) {
		add(tok)
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// linkMemoryEntitiesTx replaces memory_entities links for memoryID within tx.
func linkMemoryEntitiesTx(
	ctx context.Context,
	tx *sql.Tx,
	memoryID, bucket, title, content string,
	tags []string,
	now string,
) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM memory_entities WHERE memory_id = ?", memoryID); err != nil {
		return fmt.Errorf("clear memory_entities: %w", err)
	}

	entities := ExtractEntities(title, content, tags)
	for _, ent := range entities {
		var entityID string
		err := tx.QueryRowContext(
			ctx,
			"SELECT id FROM entities WHERE bucket = ? AND canonical_name = ?",
			bucket, ent.CanonicalName,
		).Scan(&entityID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			entityID, err = generateID()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO entities (id, bucket, canonical_name, entity_type, created_at)
				 VALUES (?, ?, ?, ?, ?)`,
				entityID, bucket, ent.CanonicalName, ent.EntityType, now,
			); err != nil {
				return fmt.Errorf("insert entity %q: %w", ent.CanonicalName, err)
			}
		case err != nil:
			return fmt.Errorf("lookup entity %q: %w", ent.CanonicalName, err)
		}

		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO memory_entities (memory_id, entity_id, role)
			 VALUES (?, ?, ?)`,
			memoryID, entityID, ent.Role,
		); err != nil {
			return fmt.Errorf("link memory_entity %q: %w", ent.CanonicalName, err)
		}
	}
	return nil
}

// queryEntityGraphLocked computes 1-hop and 2-hop graph scores for active (or
// all when includeSuperseded is true) memories starting from query-matched
// entities and entities attached to seedMemoryIDs.
func (s *Store) queryEntityGraphLocked(
	ctx context.Context,
	query, bucket, scope string,
	includeSuperseded bool,
	seedMemoryIDs []string,
	limit int,
) (map[string]float64, error) {
	queryEntitySet := make(map[string]struct{})

	// (a) Entities matched directly from query text.
	candNames := extractQueryCandidateNames(query)
	if len(candNames) > 0 {
		placeholders := makePlaceholders(len(candNames))
		sqlQ := "SELECT id FROM entities WHERE canonical_name IN (" + placeholders + ")"
		args := make([]any, 0, len(candNames)+1)
		for _, n := range candNames {
			args = append(args, n)
		}
		if bucket != "" {
			sqlQ += " AND bucket = ?"
			args = append(args, bucket)
		}
		rows, err := s.db.QueryContext(ctx, sqlQ, args...)
		if err != nil {
			return nil, fmt.Errorf("query entities by name: %w", err)
		}
		for rows.Next() {
			var eid string
			if err := rows.Scan(&eid); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan seed entity id: %w", err)
			}
			queryEntitySet[eid] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate seed entities: %w", err)
		}
		_ = rows.Close()
	}

	// (b) Entities attached to top high-confidence seed memories (excluding direct query entities).
	seedMemEntityOwners := make(map[string][]string)
	if len(seedMemoryIDs) > 0 {
		placeholders := makePlaceholders(len(seedMemoryIDs))
		sqlQ := "SELECT memory_id, entity_id FROM memory_entities WHERE memory_id IN (" + placeholders + ")"
		args := make([]any, 0, len(seedMemoryIDs))
		for _, mid := range seedMemoryIDs {
			args = append(args, mid)
		}
		rows, err := s.db.QueryContext(ctx, sqlQ, args...)
		if err != nil {
			return nil, fmt.Errorf("query seed memory entities: %w", err)
		}
		for rows.Next() {
			var mid, eid string
			if err := rows.Scan(&mid, &eid); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan seed memory entity: %w", err)
			}
			if _, inQuery := queryEntitySet[eid]; !inQuery {
				seedMemEntityOwners[eid] = append(seedMemEntityOwners[eid], mid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate seed memory entities: %w", err)
		}
		_ = rows.Close()
	}

	if len(queryEntitySet) == 0 && len(seedMemEntityOwners) == 0 {
		return nil, nil
	}

	queryEntities := sortedSetKeys(queryEntitySet)

	seedMemEntities := make([]string, 0, len(seedMemEntityOwners))
	seedSelfLoops := make(map[string]int)
	for eid, owners := range seedMemEntityOwners {
		seedMemEntities = append(seedMemEntities, eid)
		if len(owners) == 1 {
			seedSelfLoops[owners[0]]++
		}
	}
	sort.Strings(seedMemEntities)

	allSeedEntitySet := make(map[string]struct{}, len(queryEntitySet)+len(seedMemEntityOwners))
	for eid := range queryEntitySet {
		allSeedEntitySet[eid] = struct{}{}
	}
	for eid := range seedMemEntityOwners {
		allSeedEntitySet[eid] = struct{}{}
	}

	whereSQL, whereParams := buildFilterWhereClause(bucket, scope, includeSuperseded)
	if limit < 50 {
		limit = 50
	}

	scores := make(map[string]float64)
	hop1Set := make(map[string]struct{})
	var hop1MemIDs []string
	addHop1 := func(mid string) {
		if _, ok := hop1Set[mid]; ok || len(hop1MemIDs) >= 25 {
			return
		}
		hop1Set[mid] = struct{}{}
		hop1MemIDs = append(hop1MemIDs, mid)
	}

	// 1-hop (a): memories directly linked to query-matched entities.
	if len(queryEntities) > 0 {
		placeholders := makePlaceholders(len(queryEntities))
		sqlQ := `SELECT me.memory_id, COUNT(*) AS shared_cnt
		         FROM memory_entities me
		         JOIN memories m ON m.id = me.memory_id
		         WHERE me.entity_id IN (` + placeholders + `)` + whereSQL + `
		         GROUP BY me.memory_id
		         ORDER BY shared_cnt DESC, me.memory_id ASC
		         LIMIT ?`
		args := make([]any, 0, len(queryEntities)+len(whereParams)+1)
		for _, eid := range queryEntities {
			args = append(args, eid)
		}
		args = append(args, whereParams...)
		args = append(args, limit)

		rows, err := s.db.QueryContext(ctx, sqlQ, args...)
		if err != nil {
			return nil, fmt.Errorf("query 1-hop query-entity graph: %w", err)
		}
		for rows.Next() {
			var (
				mid string
				cnt int
			)
			if err := rows.Scan(&mid, &cnt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan 1-hop query-entity memory: %w", err)
			}
			scores[mid] += 1.5 * float64(cnt)
			addHop1(mid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate 1-hop query-entity memories: %w", err)
		}
		_ = rows.Close()
	}

	// 1-hop (b): memories connected to seed memories via shared entities (excluding trivial self-loops).
	if len(seedMemEntities) > 0 {
		entPH := makePlaceholders(len(seedMemEntities))
		sqlQ := `SELECT me.memory_id, COUNT(*) AS shared_cnt
		         FROM memory_entities me
		         JOIN memories m ON m.id = me.memory_id
		         WHERE me.entity_id IN (` + entPH + `)` + whereSQL + `
		         GROUP BY me.memory_id
		         ORDER BY shared_cnt DESC, me.memory_id ASC
		         LIMIT ?`
		args := make([]any, 0, len(seedMemEntities)+len(whereParams)+1)
		for _, eid := range seedMemEntities {
			args = append(args, eid)
		}
		args = append(args, whereParams...)
		args = append(args, limit+len(seedSelfLoops))

		rows, err := s.db.QueryContext(ctx, sqlQ, args...)
		if err != nil {
			return nil, fmt.Errorf("query 1-hop seed-entity graph: %w", err)
		}
		for rows.Next() {
			var (
				mid string
				cnt int
			)
			if err := rows.Scan(&mid, &cnt); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan 1-hop seed-entity memory: %w", err)
			}
			effective := cnt - seedSelfLoops[mid]
			if effective <= 0 {
				continue
			}
			scores[mid] += float64(effective)
			addHop1(mid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate 1-hop seed-entity memories: %w", err)
		}
		_ = rows.Close()
	}

	// 2-hop: memories sharing neighbor entities with 1-hop memories.
	if len(hop1MemIDs) > 0 {
		memPH := makePlaceholders(len(hop1MemIDs))
		sqlN := "SELECT memory_id, entity_id FROM memory_entities WHERE memory_id IN (" + memPH + ")"
		nArgs := make([]any, 0, len(hop1MemIDs))
		for _, mid := range hop1MemIDs {
			nArgs = append(nArgs, mid)
		}
		nRows, err := s.db.QueryContext(ctx, sqlN, nArgs...)
		if err != nil {
			return nil, fmt.Errorf("query 2-hop neighbor entities: %w", err)
		}
		neighborOwners := make(map[string][]string)
		for nRows.Next() {
			var mid, eid string
			if err := nRows.Scan(&mid, &eid); err != nil {
				_ = nRows.Close()
				return nil, fmt.Errorf("scan 2-hop neighbor entity: %w", err)
			}
			if _, isSeed := allSeedEntitySet[eid]; !isSeed {
				neighborOwners[eid] = append(neighborOwners[eid], mid)
			}
		}
		if err := nRows.Err(); err != nil {
			_ = nRows.Close()
			return nil, fmt.Errorf("iterate 2-hop neighbor entities: %w", err)
		}
		_ = nRows.Close()

		if len(neighborOwners) > 0 {
			neighborEntities := make([]string, 0, len(neighborOwners))
			hop2SelfLoops := make(map[string]int)
			for eid, owners := range neighborOwners {
				neighborEntities = append(neighborEntities, eid)
				if len(owners) == 1 {
					hop2SelfLoops[owners[0]]++
				}
			}
			sort.Strings(neighborEntities)

			entPH := makePlaceholders(len(neighborEntities))
			sqlQ := `SELECT me.memory_id, COUNT(*) AS hop2_cnt
			         FROM memory_entities me
			         JOIN memories m ON m.id = me.memory_id
			         WHERE me.entity_id IN (` + entPH + `)` + whereSQL + `
			         GROUP BY me.memory_id
			         ORDER BY hop2_cnt DESC, me.memory_id ASC
			         LIMIT ?`
			args := make([]any, 0, len(neighborEntities)+len(whereParams)+1)
			for _, eid := range neighborEntities {
				args = append(args, eid)
			}
			args = append(args, whereParams...)
			args = append(args, limit+len(hop2SelfLoops))

			rows, err := s.db.QueryContext(ctx, sqlQ, args...)
			if err != nil {
				return nil, fmt.Errorf("query 2-hop entity graph: %w", err)
			}
			for rows.Next() {
				var (
					mid string
					cnt int
				)
				if err := rows.Scan(&mid, &cnt); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan 2-hop memory: %w", err)
				}
				effective := cnt - hop2SelfLoops[mid]
				if effective <= 0 {
					continue
				}
				scores[mid] += 0.5 * float64(effective)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("iterate 2-hop memories: %w", err)
			}
			_ = rows.Close()
		}
	}

	return scores, nil
}

func sortedSetKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func makePlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
