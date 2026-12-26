package store

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/0ttr-hq/holt/internal/extract"
	"github.com/0ttr-hq/holt/internal/fusion"
)

// Scopes of an outdated mark on a search result.
const (
	OutdatedForQuestion = "question"
	OutdatedNote        = "note"
)

// OutdatedStatement is a passage of a returned memory that a later memory
// replaces, with the passage that replaces it.
type OutdatedStatement struct {
	LinkID      int64  `json:"link_id"`
	Text        string `json:"text"`
	Replacement string `json:"replacement"`
	ReplacedBy  string `json:"replaced_by"`
	Since       string `json:"since,omitempty"`
}

// LeftOut is a result that exclude mode left out because it is outdated, with
// up to three of its replaced statements.
type LeftOut struct {
	ID         string   `json:"id"`
	Outdated   string   `json:"outdated"`
	OccurredAt string   `json:"occurred_at,omitempty"`
	Statements []string `json:"statements"`
}

const maxLeftOutStatements = 3

var fillerWords = func() idSet {
	set := make(idSet)
	set.add(strings.Fields("a an the of to in on at for with from by and or is was are were be been am it its this that " +
		"these those there here what which who whom whose when where why how do does did done can could should would will " +
		"shall may might must have has had i we you they he she me us my our your their his her them not no yes if so as " +
		"than then about into per any some much many very just also still now get got go going went")...)
	return set
}()

type textTerm struct {
	raw, norm string
	at        quoteSpan
}

func textTerms(text string) []textTerm {
	var out []textTerm
	for _, loc := range tokenRE.FindAllStringIndex(text, -1) {
		raw := strings.ToLower(text[loc[0]:loc[1]])
		if fillerWords.has(raw) {
			continue
		}
		norm := raw
		if n := extract.SlotTerms(raw); len(n) == 1 {
			norm = n[0]
		}
		out = append(out, textTerm{raw, norm, quoteSpan{loc[0], loc[1]}})
	}
	return out
}

// contentTerms returns the distinct content words of text, normalized.
func contentTerms(text string) []string {
	var out []string
	for _, t := range textTerms(text) {
		if !slices.Contains(out, t.norm) {
			out = append(out, t.norm)
		}
	}
	return out
}

func hasTerm(set []string, term string) bool {
	return slices.ContainsFunc(set, func(o string) bool { return similarToken(term, o) })
}

// clauseAround widens a span to the clause that holds it: up to sentence
// punctuation, a line break, or a comma followed by a space.
func clauseAround(text string, span quoteSpan) quoteSpan {
	boundary := func(i int) bool {
		switch text[i] {
		case '\n', ';', '!', '?':
			return true
		case '.', ',':
			return i+1 == len(text) || text[i+1] == ' ' || text[i+1] == '\n'
		}
		return false
	}
	for span.start > 0 && !boundary(span.start-1) {
		span.start--
	}
	for span.end < len(text) && !boundary(span.end) {
		span.end++
	}
	return span
}

type liveLink struct {
	StatementLink
	newDate string
}

// usableLinks returns the links between live memories whose quoted texts are
// unchanged since the link was made, keyed by the given side's memory id. An
// active link stops counting while the later memory has lower authority or
// the memories' dates no longer put the later one on a later day.
func (a *recall) usableLinks(ctx context.Context, ids []string, state, side string) (map[string][]liveLink, error) {
	out := make(map[string][]liveLink)
	if len(ids) == 0 {
		return out, nil
	}
	if a.anyLinks == nil {
		var found bool
		if err := a.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM statement_links WHERE state IN (?, ?))",
			LinkActive, LinkConflict).Scan(&found); err != nil {
			return nil, fmt.Errorf("check statement links: %w", err)
		}
		a.anyLinks = &found
	}
	if !*a.anyLinks {
		return out, nil
	}
	where, args := a.filter()
	rows, err := a.db.QueryContext(ctx, "SELECT l.id, l.old_memory_id, l.new_memory_id, l.old_quote, l.new_quote, "+
		"l.state, l.reason, l.source, l.decided_at, l.old_hash, l.new_hash, "+
		"o.title, o.content, m.title, m.content, COALESCE(NULLIF(m.occurred_at, ''), m.created_at), o.authority, m.authority, "+
		"COALESCE(o.occurred_at, ''), o.created_at, COALESCE(m.occurred_at, ''), m.created_at "+
		"FROM statement_links l "+
		"CROSS JOIN memories o ON o.id = l.old_memory_id AND (o.expires_at IS NULL OR o.expires_at > ?) "+
		"CROSS JOIN memories m ON m.id = l.new_memory_id AND m.bucket = +o.bucket AND m.scope = +o.scope "+
		"WHERE l.state = ? AND l."+side+" IN ("+placeholders(len(ids))+")"+where+" ORDER BY l.id",
		append(append([]any{a.expiryNow, state}, anyArgs(ids)...), args...)...)
	if err != nil {
		return nil, fmt.Errorf("query statement links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			l                                    liveLink
			oldHash, newHash                     string
			oldTitle, oldText, newTitle, newText string
			oldAuthority, newAuthority           int
			oldOccurred, oldCreated              string
			newOccurred, newCreated              string
		)
		if err := rows.Scan(&l.ID, &l.OldID, &l.NewID, &l.OldQuote, &l.NewQuote, &l.State, &l.Reason, &l.Source,
			&l.DecidedAt, &oldHash, &newHash, &oldTitle, &oldText, &newTitle, &newText, &l.newDate,
			&oldAuthority, &newAuthority, &oldOccurred, &oldCreated, &newOccurred, &newCreated); err != nil {
			return nil, fmt.Errorf("scan statement link: %w", err)
		}
		if oldHash != textHash(oldTitle, oldText) || newHash != textHash(newTitle, newText) {
			continue
		}
		oldValid, newValid := validTime(oldOccurred, oldCreated), validTime(newOccurred, newCreated)
		if l.State == LinkActive && (newAuthority < oldAuthority || oldOccurred == "" || newOccurred == "" ||
			sameDay(oldValid, newValid) || oldValid > newValid) {
			continue
		}
		key := l.OldID
		if side == "new_memory_id" {
			key = l.NewID
		}
		out[key] = append(out[key], l)
	}
	return out, rows.Err()
}

type liveClaim struct{ slot, value string }

func (a *recall) liveClaims(ctx context.Context, ids []string) (map[string][]liveClaim, error) {
	out := make(map[string][]liveClaim)
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := a.db.QueryContext(ctx, "SELECT memory_id, slot_key, value FROM claims WHERE superseded_by IS NULL "+
		"AND memory_id IN ("+placeholders(len(ids))+") ORDER BY id", anyArgs(ids)...)
	if err != nil {
		return nil, fmt.Errorf("query live claims: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id string
			c  liveClaim
		)
		if err := rows.Scan(&id, &c.slot, &c.value); err != nil {
			return nil, fmt.Errorf("scan live claim: %w", err)
		}
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

func slotParts(slot string) (subject, attr []string) {
	i := strings.LastIndex(slot, ".")
	if i < 0 {
		return nil, extract.SlotTerms(slot)
	}
	return extract.SlotTerms(slot[:i]), extract.SlotTerms(slot[i+1:])
}

// replaced is one statement of a memory that a later memory replaces.
type replaced struct {
	by, since string
	spans     []quoteSpan
	terms     []string
	subject   []string
	linked    bool
	kinds     valueKind
}

// valueKind is the sort of answer a value gives: a time, an amount, a person,
// or a place.
type valueKind uint8

const (
	kindTime valueKind = 1 << iota
	kindAmount
	kindPerson
	kindPlace
)

type kindPattern struct {
	re   *regexp.Regexp
	kind valueKind
}

var (
	askedKinds = []kindPattern{
		{regexp.MustCompile(`(?i)\bwhere\b`), kindPlace},
		{regexp.MustCompile(`(?i)\b(?:when|what time|what day|which day|what date|how often)\b`), kindTime},
		{regexp.MustCompile(`(?i)\b(?:who|whom|whose)\b`), kindPerson},
		{regexp.MustCompile(`(?i)\b(?:how (?:much|many|long|big|large|far)|what (?:price|cost|rate|fee|amount|size))\b`), kindAmount},
	}
	valueKinds = []kindPattern{
		{regexp.MustCompile(`(?i)\b\d{1,2}(?:[:.]\d{2})?\s*(?:am|pm)\b|\b\d{1,2}:\d{2}\b|\b\d{4}-\d{2}-\d{2}\b|` +
			`\b(?:noon|midnight|daily|weekly|monthly|fortnightly|(?:mon|tues|wednes|thurs|fri|satur|sun)days?|` +
			`january|february|march|april|june|july|august|september|october|november|december)\b`), kindTime},
		{regexp.MustCompile(`(?i)\d|[$£€¥]|\b(?:one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|` +
			`twenty|thirty|forty|fifty|hundred|thousand|half|double)\b`), kindAmount},
		{regexp.MustCompile(`(?i)\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}\b|\b\d{1,3}(?:\.\d{1,3}){3}\b`), kindPlace},
	}
	attrKinds = []kindPattern{
		{regexp.MustCompile(`(?i)\b(?:time|date|day|schedule|deadline|start|end)s?\b`), kindTime},
		{regexp.MustCompile(`(?i)\b(?:price|cost|fee|amount|rate|budget|count|size|limit|total)s?\b`), kindAmount},
		{regexp.MustCompile(`(?i)\b(?:owner|lead|contact|manager|assignee|maintainer|person|admin)s?\b`), kindPerson},
		{regexp.MustCompile(`(?i)\b(?:host|location|place|venue|room|address|site|server|region|city)s?\b`), kindPlace},
	}
	calendarWord = regexp.MustCompile(`(?i)^(?:i|(?:mon|tues|wednes|thurs|fri|satur|sun)days?|january|february|march|april|may|june|` +
		`july|august|september|october|november|december)$`)
)

func matchKinds(patterns []kindPattern, text string) valueKind {
	var k valueKind
	for _, p := range patterns {
		if p.re.MatchString(text) {
			k |= p.kind
		}
	}
	return k
}

// kindsOf returns the sorts of value text holds. A capitalized word names a
// person unless it opens a sentence of running text.
func kindsOf(text string, running bool) valueKind {
	k := matchKinds(valueKinds, text)
	for _, loc := range tokenRE.FindAllStringIndex(text, -1) {
		word := text[loc[0]:loc[1]]
		first, _ := utf8.DecodeRuneInString(word)
		if !unicode.IsUpper(first) || calendarWord.MatchString(word) || strings.ToUpper(word) == word {
			continue
		}
		before := strings.TrimRight(text[:loc[0]], " \t")
		if running && (before == "" || strings.ContainsAny(before[len(before)-1:], ".!?\n")) {
			continue
		}
		k |= kindPerson
	}
	return k
}

func slotKinds(slot string) valueKind {
	attr := slot[strings.LastIndex(slot, ".")+1:]
	return matchKinds(attrKinds, strings.NewReplacer("_", " ", "-", " ").Replace(attr))
}

// liveKinds returns the sorts of value held by the parts of a memory that no
// later memory replaces.
func liveKinds(content string, stale []quoteSpan, live []liveClaim) valueKind {
	var k valueKind
	for _, c := range live {
		k |= slotKinds(c.slot) | kindsOf(c.value, false)
	}
	spans := slices.Clone(stale)
	slices.SortFunc(spans, func(x, y quoteSpan) int { return x.start - y.start })
	var rest strings.Builder
	at := 0
	for _, s := range spans {
		if s.start > at {
			rest.WriteString(content[at:s.start] + ". ")
		}
		at = max(at, s.end)
	}
	rest.WriteString(content[min(at, len(content)):])
	return k | kindsOf(rest.String(), true)
}

// reading sorts the words of a question by the part of a memory they touch.
type reading struct {
	stale, live, neutral []string
	spans                []quoteSpan
	whole                bool
}

func readMemory(content string, statements []replaced, live []liveClaim) reading {
	var r reading
	linkedOnly := len(statements) > 0
	for _, st := range statements {
		r.spans = append(r.spans, st.spans...)
		r.stale = append(r.stale, st.terms...)
		r.neutral = append(r.neutral, st.subject...)
		linkedOnly = linkedOnly && st.linked
	}
	covered := true
	for _, t := range textTerms(content) {
		if slices.ContainsFunc(r.spans, func(s quoteSpan) bool { return t.at.start >= s.start && t.at.end <= s.end }) {
			if !hasTerm(r.neutral, t.norm) {
				r.stale = append(r.stale, t.norm)
			}
		} else {
			r.live = append(r.live, t.norm)
			covered = false
		}
	}
	for _, c := range live {
		r.live = append(r.live, extract.SlotTerms(c.slot)...)
		r.live = append(r.live, contentTerms(c.value)...)
	}
	r.whole = linkedOnly && covered && len(live) == 0
	return r
}

// asks reports which words of the question touch only the replaced part of the
// memory, which touch only the part that still holds, and which touch the
// replaced part or its subject at all. A word naming the subject of a replaced
// claim never counts for the part that still holds, and a word naming the
// subject of a claim that still holds never counts for the replaced part.
func (r reading) asks(question []string) (staleOnly, liveOnly, staleAny []string) {
	for _, q := range question {
		inStale, inLive := hasTerm(r.stale, q), hasTerm(r.live, q)
		if inStale || hasTerm(r.neutral, q) {
			staleAny = append(staleAny, q)
		}
		switch {
		case inStale && !inLive:
			staleOnly = append(staleOnly, q)
		case inLive && !inStale && !hasTerm(r.neutral, q):
			liveOnly = append(liveOnly, q)
		}
	}
	return staleOnly, liveOnly, staleAny
}

// askedKind returns the sorts of answer a question's interrogative asks for.
func askedKind(question string) valueKind {
	return matchKinds(askedKinds, question)
}

type outdatedMark struct {
	scope, by  string
	statements []OutdatedStatement
	holdsKind  bool
}

// markOutdated decides which results the question would be answered wrongly
// from: a memory is marked when the question's words reach only a part of it
// that a later memory, also in the results, replaces. A question about a time
// range ignores replacements made after the range, and marks a memory from
// before the range that a memory inside it replaces. A question about causes
// marks nothing: what was true earlier is its answer. A memory every part of
// which is replaced through statement links is marked whatever the question.
// Unless mode is include, a marked memory's replacement moves up to its place.
func (a *recall) markOutdated(ctx context.Context, stale map[string][]StaleClaim) error {
	a.outdated = make(map[string]outdatedMark)
	a.statements = make(map[string][]OutdatedStatement)
	ids := a.ids()
	links, err := a.usableLinks(ctx, ids, LinkActive, "old_memory_id")
	if err != nil {
		return err
	}
	if len(links) == 0 && !slices.ContainsFunc(ids, func(id string) bool { return len(stale[id]) > 0 }) {
		return nil
	}
	live, err := a.liveClaims(ctx, ids)
	if err != nil {
		return err
	}
	prov, err := a.provenance(ctx, ids)
	if err != nil {
		return err
	}
	question := contentTerms(a.query)
	if extract.HasCausalIntent(a.query) {
		question = nil
	}
	want := askedKind(a.query)
	window, ranged := extract.TemporalWindow(a.query, a.now)
	inWindow := func(stamp string) bool {
		t, ok := parseStamp(stamp)
		return ok && !t.Before(window.Start) && !t.After(window.End)
	}

	for _, item := range a.items {
		m := item.memory
		for _, l := range links[m.ID] {
			a.statements[m.ID] = append(a.statements[m.ID], OutdatedStatement{
				LinkID: l.ID, Text: l.OldQuote, Replacement: l.NewQuote, ReplacedBy: l.NewID, Since: l.newDate,
			})
		}
		if _, whole := a.superseded[m.ID]; whole || a.query == "" {
			continue
		}
		var statements []replaced
		usable := func(by string) bool {
			if a.index(by) < 0 {
				return false
			}
			if _, gone := a.superseded[by]; gone {
				return false
			}
			t, ok := parseStamp(prov[by].validAt)
			return !ranged || (ok && !t.After(window.End))
		}
		for _, c := range stale[m.ID] {
			if !usable(c.SupersededBy) {
				continue
			}
			subject, attr := slotParts(c.Slot)
			st := replaced{by: c.SupersededBy, since: prov[c.SupersededBy].validAt, subject: subject,
				kinds: slotKinds(c.Slot) | kindsOf(c.Value, false)}
			st.terms = append(attr, contentTerms(c.Value)...)
			if span, ok := locateQuote(c.Value, m.Content, false); ok {
				st.spans = append(st.spans, clauseAround(m.Content, span))
			}
			statements = append(statements, st)
		}
		for _, l := range links[m.ID] {
			if !usable(l.NewID) {
				continue
			}
			st := replaced{by: l.NewID, since: l.newDate, linked: true, kinds: kindsOf(l.OldQuote, true)}
			kept := contentTerms(l.NewQuote)
			for _, term := range contentTerms(l.OldQuote) {
				if hasTerm(kept, term) {
					st.subject = append(st.subject, term)
				} else {
					st.terms = append(st.terms, term)
				}
			}
			if span, ok := locateQuote(l.OldQuote, m.Content, true); ok {
				st.spans, st.terms = append(st.spans, span), nil
			}
			statements = append(statements, st)
		}
		if len(statements) == 0 {
			continue
		}
		r := readMemory(m.Content, statements, live[m.ID])
		staleOnly, liveOnly, staleAny := r.asks(question)
		best, most := statements[0], -1
		for _, st := range statements {
			own, _, _ := readMemory(m.Content, []replaced{st}, nil).asks(staleOnly)
			if len(own) > most {
				best, most = st, len(own)
			}
		}
		mark := outdatedMark{by: best.by}
		switch {
		case r.whole:
			mark.scope = OutdatedNote
		case len(liveOnly) > 0:
		case len(staleOnly) > 0:
			mark.scope = OutdatedForQuestion
		case ranged && len(staleAny) > 0 && !inWindow(prov[m.ID].validAt) && inWindow(best.since):
			mark.scope = OutdatedForQuestion
		case want != 0 && len(staleAny) > 0 && liveKinds(m.Content, r.spans, live[m.ID])&want == 0:
			for _, st := range statements {
				if st.kinds&want != 0 || st.kinds == 0 {
					mark = outdatedMark{scope: OutdatedForQuestion, by: st.by}
					break
				}
			}
		}
		if mark.scope != "" {
			mark.holdsKind = mark.scope == OutdatedForQuestion && want != 0 &&
				liveKinds(m.Content, r.spans, live[m.ID])&want != 0
			a.outdated[m.ID] = mark
		}
	}

	resolved := make(map[string]string, len(a.outdated))
	for id, mark := range a.outdated {
		seen := idSet{id: {}}
		by := mark.by
		for next, ok := a.outdated[by]; ok && !seen.has(by); next, ok = a.outdated[by] {
			seen.add(by)
			by = next.by
		}
		resolved[id] = by
	}
	for id, by := range resolved {
		if by != id {
			mark := a.outdated[id]
			mark.by = by
			a.outdated[id] = mark
		}
	}

	if a.mode == supersededInclude {
		return nil
	}
	for _, id := range ids {
		mark, ok := a.outdated[id]
		if !ok {
			continue
		}
		at, from := a.index(id), a.index(mark.by)
		if at < 0 || from < at {
			continue
		}
		item := a.items[from]
		a.items = slices.Delete(a.items, from, from+1)
		a.items = slices.Insert(a.items, at, item)
	}
	return nil
}

// leavable returns the marked results that exclude mode may leave out once
// their replacements are settled. None are when the question asks why, and a
// result stays when its replacement is itself marked, when what still holds in
// it has the kind of value asked for, or when a conflict involves either note.
func (a *recall) leavable(ctx context.Context) (idSet, error) {
	out, involved := make(idSet), make(idSet)
	if a.mode != supersededExclude || extract.HasCausalIntent(a.query) {
		return out, nil
	}
	for id, mark := range a.outdated {
		if _, marked := a.outdated[mark.by]; !marked && !mark.holdsKind {
			out.add(id)
			involved.add(id, mark.by)
		}
	}
	ids := involved.sorted()
	disputed := make(idSet)
	for _, side := range []string{"old_memory_id", "new_memory_id"} {
		links, err := a.usableLinks(ctx, ids, LinkConflict, side)
		if err != nil {
			return nil, err
		}
		for id := range links {
			disputed.add(id)
		}
	}
	for _, id := range ids {
		conflicts, err := a.conflictsOf(ctx, id)
		if err != nil {
			return nil, err
		}
		if len(conflicts) > 0 {
			disputed.add(id)
		}
	}
	for id := range out {
		if disputed.has(id) || disputed.has(a.outdated[id].by) {
			delete(out, id)
		}
	}
	return out, nil
}

// pack applies the token budget and returns, in rank order, the ids of the
// results that exclude mode leaves out. One is left out only when every memory
// that replaces a part of it is kept or left out too. While that is still open
// it is charged like any other result, so a budget that cuts nothing changes
// nothing.
func (a *recall) pack(ctx context.Context, stale map[string][]StaleClaim, cost func(scoredMemory) int, maxTokens int) ([]string, error) {
	leavable, err := a.leavable(ctx)
	if err != nil {
		return nil, err
	}
	if len(leavable) == 0 {
		a.items = fusion.Pack(a.items, cost, 0, maxTokens)
		return nil, nil
	}
	kept, left := make(idSet), make(idSet)
	settled := func(id string) bool {
		open := func(by string) bool { return !kept.has(by) && !left.has(by) }
		return !slices.ContainsFunc(stale[id], func(c StaleClaim) bool { return open(c.SupersededBy) }) &&
			!slices.ContainsFunc(a.statements[id], func(s OutdatedStatement) bool { return open(s.ReplacedBy) })
	}
	var (
		packed  []scoredMemory
		waiting []string
		used    int
	)
	for _, item := range a.items {
		id := item.memory.ID
		if leavable.has(id) && kept.has(a.outdated[id].by) {
			if settled(id) {
				left.add(id)
				continue
			}
			waiting = append(waiting, id)
		}
		if len(packed) > 0 && maxTokens > 0 && used+cost(item) > maxTokens {
			continue
		}
		packed = append(packed, item)
		kept.add(id)
		used += cost(item)
	}
	for before := -1; before != len(left); {
		before = len(left)
		for _, id := range waiting {
			if settled(id) {
				left.add(id)
			}
		}
	}
	ranked := slices.DeleteFunc(a.ids(), func(id string) bool { return !left.has(id) })
	a.items = slices.DeleteFunc(packed, func(m scoredMemory) bool { return left.has(m.memory.ID) })
	return ranked, nil
}

// leftOutStatements lists what a left-out memory said that later memories
// replace, starting with what the memory by replaces.
func leftOutStatements(by string, quotes []OutdatedStatement, claims []StaleClaim) []string {
	var out, quoted []string
	for _, own := range []bool{true, false} {
		for _, q := range quotes {
			if (q.ReplacedBy == by) == own {
				out = append(out, q.Text)
				quoted = append(quoted, q.Text)
			}
		}
		for _, c := range claims {
			if (c.SupersededBy == by) != own || slices.ContainsFunc(quoted, func(q string) bool {
				_, ok := locateQuote(c.Value, q, true)
				return ok
			}) {
				continue
			}
			out = append(out, c.Slot+" = "+c.Value)
		}
	}
	out = out[:min(len(out), maxLeftOutStatements)]
	for i, s := range out {
		if r := []rune(s); len(r) > maxQuoteRunes {
			out[i] = string(r[:maxQuoteRunes])
		}
	}
	return out
}

// linkConflicts returns the disagreements that statement links record for a
// leading result, when the question names at least half of the disputed
// passage's words and nothing else in the memory.
func (a *recall) linkConflicts(ctx context.Context, id string) ([]Conflict, error) {
	i := a.index(id)
	if i < 0 {
		return nil, nil
	}
	content := a.items[i].memory.Content
	question := contentTerms(a.query)
	var out []Conflict
	for _, side := range []string{"old_memory_id", "new_memory_id"} {
		links, err := a.usableLinks(ctx, []string{id}, LinkConflict, side)
		if err != nil {
			return nil, err
		}
		for _, l := range links[id] {
			quote := l.OldQuote
			if side == "new_memory_id" {
				quote = l.NewQuote
			}
			st := replaced{linked: true, terms: contentTerms(quote)}
			if span, ok := locateQuote(quote, content, true); ok {
				st = replaced{linked: true, spans: []quoteSpan{span}}
			}
			_, liveOnly, _ := readMemory(content, []replaced{st}, nil).asks(question)
			if len(liveOnly) > 0 || tokenCoverage(contentTerms(quote), question) < minSlotCoverage {
				continue
			}
			out = append(out, Conflict{Values: []ConflictValue{
				{Value: l.OldQuote, MemoryID: l.OldID}, {Value: l.NewQuote, MemoryID: l.NewID},
			}})
		}
	}
	return out, nil
}
