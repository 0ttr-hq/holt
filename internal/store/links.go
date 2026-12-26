package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// States of a statement link. Only an active link marks a statement outdated
// in search; a conflict link is reported as a disagreement.
const (
	LinkActive   = "active"
	LinkConflict = "conflict"
	LinkHeld     = "held"
	LinkRejected = "rejected"
)

// Reasons AddStatementLink stores nothing, or stores a link that has no effect.
const (
	LinkRejectUnknown     = "unknown_or_other_scope"
	LinkRejectNoQuote     = "quote_not_in_note"
	LinkRejectShortQuote  = "quote_not_a_statement"
	LinkRejectRestated    = "later_quote_restates_earlier_note"
	LinkRejectStillStated = "later_note_repeats_earlier_quote"
	LinkRejectDirection   = "dates_disagree_with_order"
	LinkRejectReverted    = "pair_rejected_before"
	LinkRejectTooMany     = "over_pair_limit"

	LinkReasonSameDay   = "same_day"
	LinkReasonUndated   = "undated"
	LinkReasonAuthority = "lower_authority"
)

const (
	maxQuoteRunes   = 200
	minQuoteTokens  = 2
	maxLinksPerPair = 3
)

// StatementLink records that a statement quoted from one memory replaces a
// statement quoted from an older one. Both quotes are text of their memories.
type StatementLink struct {
	ID        int64  `json:"id"`
	OldID     string `json:"old_memory_id"`
	NewID     string `json:"new_memory_id"`
	OldQuote  string `json:"old_quote"`
	NewQuote  string `json:"new_quote"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	Source    string `json:"source"`
	DecidedAt string `json:"decided_at"`
}

// LinkInput is a judgment that LaterQuote, in the later memory, replaces
// EarlierQuote, in the earlier one. DryRun checks it without storing.
type LinkInput struct {
	EarlierID, LaterID       string
	EarlierQuote, LaterQuote string
	Source                   string
	DryRun                   bool
}

// LinkOutcome is the stored link, or the reason nothing was stored.
type LinkOutcome struct {
	Link   StatementLink
	Reject string
}

type quoteSpan struct{ start, end int }

func tokenSpans(text string) (words []string, at []quoteSpan) {
	for _, loc := range tokenRE.FindAllStringIndex(text, -1) {
		words = append(words, strings.ToLower(text[loc[0]:loc[1]]))
		at = append(at, quoteSpan{loc[0], loc[1]})
	}
	return words, at
}

// FindQuote locates a quote in text as an unbroken run of the same words,
// ignoring case, spacing, and punctuation, and returns the text it covers.
func FindQuote(quote, text string) (string, bool) {
	span, ok := locateQuote(quote, text, true)
	if !ok {
		return "", false
	}
	return text[span.start:span.end], true
}

// locateQuote finds the first run of the quote's words in text. With whole set,
// a run that starts or ends inside a joined run of characters does not count.
func locateQuote(quote, text string, whole bool) (quoteSpan, bool) {
	want, _ := tokenSpans(quote)
	have, at := tokenSpans(text)
	if len(want) == 0 {
		return quoteSpan{}, false
	}
	for i := 0; i+len(want) <= len(have); i++ {
		span := quoteSpan{at[i].start, at[i+len(want)-1].end}
		if slices.Equal(have[i:i+len(want)], want) && (!whole || !splitsWord(text, span)) {
			return span, true
		}
	}
	return quoteSpan{}, false
}

// splitsWord reports whether a span starts or ends inside a joined run such as
// "1,500", "9:30", "db-01.example", or "won't".
func splitsWord(text string, span quoteSpan) bool {
	joiner := func(r rune) bool { return strings.ContainsRune(".,:-/'’", r) }
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	if after, n := utf8.DecodeRuneInString(text[span.end:]); n > 0 && joiner(after) {
		if next, m := utf8.DecodeRuneInString(text[span.end+n:]); m > 0 && word(next) {
			return true
		}
	}
	if before, n := utf8.DecodeLastRuneInString(text[:span.start]); n > 0 && joiner(before) {
		if prev, m := utf8.DecodeLastRuneInString(text[:span.start-n]); m > 0 && word(prev) {
			return true
		}
	}
	return false
}

type linkNote struct {
	id, bucket, scope, title, content string
	occurred, validAt                 string
	authority                         int
}

func (n linkNote) quote(q string) (string, bool) {
	if found, ok := FindQuote(q, n.content); ok {
		return found, true
	}
	return FindQuote(q, n.title)
}

func (n linkNote) hash() string { return textHash(n.title, n.content) }

func loadLinkNoteTx(ctx context.Context, tx *sql.Tx, id, now string) (linkNote, error) {
	n := linkNote{id: id}
	var occurred sql.NullString
	var created string
	err := tx.QueryRowContext(ctx, "SELECT m.bucket, m.scope, m.title, m.content, m.occurred_at, m.created_at, m.authority "+
		"FROM memories m WHERE m.id = ?"+expiryFilter(), id, now).
		Scan(&n.bucket, &n.scope, &n.title, &n.content, &occurred, &created, &n.authority)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	if err != nil {
		return n, fmt.Errorf("query linked memory: %w", err)
	}
	n.occurred, n.validAt = occurred.String, validTime(occurred.String, created)
	return n, nil
}

// AddStatementLink records that a statement in a later memory replaces one in
// an earlier memory of the same bucket and scope. Each quote must be text of
// its own memory, the later quote must not already be in the earlier one, and
// the earlier quote must not still be in the later one.
// The memories' dates decide the outcome, never the caller: a pair written the
// same day, or with either date missing, is stored as a conflict; a later
// memory of lower authority is held without effect. A link only annotates
// search results: it never sets superseded_by and never lets a memory be
// pruned.
func (s *Store) AddStatementLink(ctx context.Context, in LinkInput) (LinkOutcome, error) {
	source := in.Source
	if source == "" {
		source = "llm"
	}
	if claimSourceRank[source] == 0 {
		return LinkOutcome{}, validationErr("link source must be one of rule, llm, caller")
	}
	now := UTCNowISO()

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LinkOutcome{}, fmt.Errorf("begin statement link tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	reject := func(reason string) (LinkOutcome, error) { return LinkOutcome{Reject: reason}, nil }
	older, err := loadLinkNoteTx(ctx, tx, strings.TrimSpace(in.EarlierID), now)
	if errors.Is(err, ErrNotFound) {
		return reject(LinkRejectUnknown)
	}
	if err != nil {
		return LinkOutcome{}, err
	}
	newer, err := loadLinkNoteTx(ctx, tx, strings.TrimSpace(in.LaterID), now)
	if errors.Is(err, ErrNotFound) {
		return reject(LinkRejectUnknown)
	}
	if err != nil {
		return LinkOutcome{}, err
	}
	if older.id == newer.id || older.bucket != newer.bucket || older.scope != newer.scope {
		return reject(LinkRejectUnknown)
	}

	oldQuote, ok := older.quote(in.EarlierQuote)
	if !ok {
		return reject(LinkRejectNoQuote)
	}
	newQuote, ok := newer.quote(in.LaterQuote)
	if !ok {
		return reject(LinkRejectNoQuote)
	}
	for _, q := range []string{oldQuote, newQuote} {
		if words, _ := tokenSpans(q); len(words) < minQuoteTokens || len(textTerms(q)) == 0 || utf8.RuneCountInString(q) > maxQuoteRunes {
			return reject(LinkRejectShortQuote)
		}
	}
	if _, restated := older.quote(newQuote); restated {
		return reject(LinkRejectRestated)
	}
	if _, kept := newer.quote(oldQuote); kept {
		return reject(LinkRejectStillStated)
	}

	undated := older.occurred == "" || newer.occurred == ""
	together := sameDay(older.validAt, newer.validAt)
	if !undated && !together && older.validAt > newer.validAt {
		return reject(LinkRejectDirection)
	}

	var reverted bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM statement_links WHERE state = ? AND "+
		"((old_memory_id = ? AND new_memory_id = ?) OR (old_memory_id = ? AND new_memory_id = ?)) "+
		"AND old_hash IN (?, ?) AND new_hash IN (?, ?))",
		LinkRejected, older.id, newer.id, newer.id, older.id,
		older.hash(), newer.hash(), older.hash(), newer.hash()).Scan(&reverted); err != nil {
		return LinkOutcome{}, fmt.Errorf("query rejected links: %w", err)
	}
	if reverted {
		return reject(LinkRejectReverted)
	}

	link := StatementLink{
		OldID: older.id, NewID: newer.id, OldQuote: oldQuote, NewQuote: newQuote,
		State: LinkActive, Source: source, DecidedAt: now,
	}
	switch {
	case undated:
		link.State, link.Reason = LinkConflict, LinkReasonUndated
	case together:
		link.State, link.Reason = LinkConflict, LinkReasonSameDay
	case newer.authority < older.authority:
		link.State, link.Reason = LinkHeld, LinkReasonAuthority
	}

	var have int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM statement_links "+
		"WHERE old_memory_id = ? AND new_memory_id = ? AND old_quote <> ? AND state <> ? AND old_hash = ? AND new_hash = ?",
		older.id, newer.id, oldQuote, LinkRejected, older.hash(), newer.hash()).Scan(&have); err != nil {
		return LinkOutcome{}, fmt.Errorf("count statement links: %w", err)
	}
	if have >= maxLinksPerPair {
		return reject(LinkRejectTooMany)
	}
	if in.DryRun {
		return LinkOutcome{Link: link}, nil
	}

	if _, err := tx.ExecContext(ctx, "INSERT INTO statement_links (bucket, scope, old_memory_id, new_memory_id, "+
		"old_quote, new_quote, state, reason, old_hash, new_hash, source, decided_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) "+
		"ON CONFLICT(old_memory_id, new_memory_id, old_quote) DO UPDATE SET new_quote = excluded.new_quote, "+
		"state = excluded.state, reason = excluded.reason, old_hash = excluded.old_hash, new_hash = excluded.new_hash, "+
		"source = excluded.source, decided_at = excluded.decided_at "+
		"WHERE statement_links.state <> ?",
		older.bucket, older.scope, older.id, newer.id, oldQuote, newQuote, link.State, link.Reason,
		older.hash(), newer.hash(), source, now, LinkRejected); err != nil {
		return LinkOutcome{}, fmt.Errorf("insert statement link: %w", err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT id, state, reason FROM statement_links "+
		"WHERE old_memory_id = ? AND new_memory_id = ? AND old_quote = ?", older.id, newer.id, oldQuote).
		Scan(&link.ID, &link.State, &link.Reason); err != nil {
		return LinkOutcome{}, fmt.Errorf("read statement link: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LinkOutcome{}, fmt.Errorf("commit statement link tx: %w", err)
	}
	if link.State == LinkRejected {
		return LinkOutcome{Reject: LinkRejectReverted}, nil
	}
	return LinkOutcome{Link: link}, nil
}

// RejectStatementLink withdraws a link for good: it stops affecting search at
// once and the same pair of texts is never linked again.
func (s *Store) RejectStatementLink(ctx context.Context, id int64, by string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, "UPDATE statement_links SET state = ?, reason = ? WHERE id = ?",
		LinkRejected, "rejected by "+strings.TrimSpace(by), id)
	if err != nil {
		return fmt.Errorf("reject statement link: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListStatementLinks returns every link that quotes the memory, in any state,
// oldest first.
func (s *Store) ListStatementLinks(ctx context.Context, memoryID string) ([]StatementLink, error) {
	id := strings.TrimSpace(memoryID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, "SELECT id, old_memory_id, new_memory_id, old_quote, new_quote, state, reason, "+
		"source, decided_at FROM statement_links WHERE old_memory_id = ? OR new_memory_id = ? ORDER BY id", id, id)
	if err != nil {
		return nil, fmt.Errorf("query statement links: %w", err)
	}
	defer rows.Close()
	out := []StatementLink{}
	for rows.Next() {
		var l StatementLink
		if err := rows.Scan(&l.ID, &l.OldID, &l.NewID, &l.OldQuote, &l.NewQuote, &l.State, &l.Reason,
			&l.Source, &l.DecidedAt); err != nil {
			return nil, fmt.Errorf("scan statement link: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListUnadjudicated returns unexpired memories whose current text has not been
// compared with related memories, oldest update first. Memories written by
// skipHarness are left out. An empty bucket means all.
func (s *Store) ListUnadjudicated(ctx context.Context, bucket, skipHarness string, limit int) ([]Memory, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket != "" && !IsValidBucket(bucket) {
		return nil, validationErr("bucket must be 'personal' or 'team'")
	}
	whereSQL, args := buildWhereClause(bucket, "")
	args = append(args, UTCNowISO(), skipHarness, max(limit, 1))

	s.mu.RLock()
	defer s.mu.RUnlock()

	return queryMemories(ctx, s.db, "SELECT "+memoryColumns+" FROM memories m WHERE m.adjudicated_at IS NULL"+
		whereSQL+expiryFilter()+" AND m.source_harness <> ? ORDER BY m.updated_at ASC, m.id ASC LIMIT ?", args...)
}

// MarkAdjudicated records that a memory's text as of updatedAt has been
// compared with related memories. It returns false when the memory is gone or
// has been updated since.
func (s *Store) MarkAdjudicated(ctx context.Context, id, updatedAt string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, "UPDATE memories SET adjudicated_at = ? WHERE id = ? AND updated_at = ?",
		UTCNowISO(), strings.TrimSpace(id), updatedAt)
	if err != nil {
		return false, fmt.Errorf("mark adjudicated: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check adjudicated rows affected: %w", err)
	}
	return n > 0, nil
}

// DatedMemory is a memory with the day its content took effect, or "" when
// the memory carries no occurred_at.
type DatedMemory struct {
	Memory
	Date string
}

const (
	maxRelatedProbeTerms = 40
	relatedScanLimit     = 24
	minSharedTerms       = 2
)

// RelatedMemories returns up to limit live memories of the same bucket and
// scope that may state the same facts as the given one: first those that share
// a claim slot or a supersedes link with it, then the best full-text matches
// that share a rare word and at least two words with it. Memories written by
// skipHarness are left out. It needs no embeddings.
func (s *Store) RelatedMemories(ctx context.Context, id, skipHarness string, limit int) (DatedMemory, []DatedMemory, error) {
	id = strings.TrimSpace(id)
	now := UTCNowISO()
	s.mu.RLock()
	defer s.mu.RUnlock()

	load := func(ids []string) ([]DatedMemory, error) {
		var out []DatedMemory
		for _, mid := range ids {
			rows, err := s.db.QueryContext(ctx, "SELECT "+memoryColumns+", COALESCE(m.occurred_at, '') FROM memories m WHERE m.id = ?"+
				expiryFilter()+" AND m.source_harness <> ?", mid, now, skipHarness)
			if err != nil {
				return nil, fmt.Errorf("query related memory: %w", err)
			}
			for rows.Next() {
				var d DatedMemory
				m, err := scanMemoryRow(trailingScanner{rows, []any{&d.Date}})
				if err != nil {
					rows.Close()
					return nil, fmt.Errorf("scan related memory: %w", err)
				}
				d.Memory = m
				if len(d.Date) >= 10 {
					d.Date = d.Date[:10]
				}
				out = append(out, d)
			}
			if err := rows.Close(); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	self, err := load([]string{id})
	if err != nil {
		return DatedMemory{}, nil, err
	}
	if len(self) == 0 {
		return DatedMemory{}, nil, ErrNotFound
	}
	focus := self[0]

	linked, err := queryIDs(ctx, s.db, "SELECT DISTINCT o.memory_id FROM claims c "+
		"JOIN claims o ON o.bucket = c.bucket AND o.scope = c.scope AND o.slot_key = c.slot_key AND o.memory_id <> c.memory_id "+
		"WHERE c.memory_id = ? UNION "+
		"SELECT dst_memory_id FROM causal_edges WHERE src_memory_id = ? AND relation = 'supersedes' UNION "+
		"SELECT src_memory_id FROM causal_edges WHERE dst_memory_id = ? AND relation = 'supersedes' ORDER BY 1", id, id, id)
	if err != nil {
		return DatedMemory{}, nil, fmt.Errorf("query linked memories: %w", err)
	}

	var terms []string
	raw := make(map[string]string)
	for _, t := range textTerms(focus.Title + " " + focus.Content) {
		if _, seen := raw[t.norm]; !seen {
			terms = append(terms, t.norm)
			raw[t.norm] = t.raw
		}
	}
	var scopeSize int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM memories WHERE bucket = ? AND scope = ?",
		focus.Bucket, focus.Scope).Scan(&scopeSize); err != nil {
		return DatedMemory{}, nil, fmt.Errorf("count scope: %w", err)
	}
	rare := make(idSet)
	var probe []string
	for _, t := range terms {
		if len(probe) >= maxRelatedProbeTerms {
			break
		}
		probe = append(probe, raw[t])
		var df int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT 1 FROM memories_fts WHERE memories_fts MATCH ? LIMIT ?)",
			scopeMatch(focus.Scope)+ftsString(raw[t]), max(scopeSize/10, 3)+1).Scan(&df); err != nil {
			return DatedMemory{}, nil, fmt.Errorf("probe term frequency: %w", err)
		}
		if df <= max(scopeSize/10, 3) {
			rare.add(t)
		}
	}
	var matched []string
	if len(probe) > 0 {
		matched, err = queryIDs(ctx, s.db, "SELECT m.id FROM memories_fts JOIN memories m ON m.id = memories_fts.memory_id "+
			"WHERE memories_fts MATCH ? AND m.bucket = ? AND m.scope = ? AND m.id <> ?"+expiryFilter()+
			" ORDER BY bm25(memories_fts), m.id LIMIT ?",
			scopeMatch(focus.Scope)+"("+quotedTerms(probe)+")", focus.Bucket, focus.Scope, id, now, relatedScanLimit)
		if err != nil {
			return DatedMemory{}, nil, fmt.Errorf("query related memories: %w", err)
		}
	}

	var ids []string
	for _, mid := range linked {
		if mid != id && !slices.Contains(ids, mid) {
			ids = append(ids, mid)
		}
	}
	first, err := load(ids)
	if err != nil {
		return DatedMemory{}, nil, err
	}
	out := first[:min(len(first), limit)]
	found, err := load(matched)
	if err != nil {
		return DatedMemory{}, nil, err
	}
	for _, c := range found {
		if len(out) >= limit {
			break
		}
		if slices.ContainsFunc(out, func(o DatedMemory) bool { return o.ID == c.ID }) {
			continue
		}
		shared, sharedRare := 0, false
		theirs := contentTerms(c.Title + " " + c.Content)
		for _, t := range terms {
			if slices.ContainsFunc(theirs, func(o string) bool { return similarToken(t, o) }) {
				shared++
				sharedRare = sharedRare || rare.has(t)
			}
		}
		if shared >= minSharedTerms && sharedRare {
			out = append(out, c)
		}
	}
	return focus, out, nil
}
