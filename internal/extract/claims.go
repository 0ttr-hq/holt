package extract

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Claim is a slot-value statement found in text. Transition marks a stated
// change, and PrevValue holds the old value when the text gives one. Weak marks
// a statement that does not say clearly enough what it is about: it can show
// that two texts differ, but must not be matched against other memories.
type Claim struct {
	Slot, Value, PrevValue string
	Transition             bool
	Weak                   bool
}

const (
	maxClaimValue     = 80
	maxClaimsPerLine  = 200
	maxClaimTextBytes = 64 << 10
)

var (
	bulletRe    = regexp.MustCompile(`^(?:[-*+]\s+|\d+[.)]\s+)`)
	spacedEqRe  = regexp.MustCompile(`([A-Za-z_][\w.\-]*)\s+=\s+("[^"]*"|[^;,=]+?)\s*(?:[;,]|$)`)
	compactEqRe = regexp.MustCompile(`([A-Za-z_][\w.\-]*)=("[^"]*"|[^\s;,="]+)`)
	colonRe     = regexp.MustCompile(`^([A-Za-z_][\w.\-]*(?:\s+[\w.\-]+){0,5})\s*:\s+(.+)$`)
	fromToRe    = regexp.MustCompile(`(?i)^(.*?)\s*\b` + changeVerb + `\s+(?:.*?\s)?from\s+(.+?)\s+to\s+(.+)$`)
	nowUsesRe   = regexp.MustCompile(`(?i)^(.+?)\s+(?:(?:is|are)\s+now|now\s+(?:is|are|uses?|runs?|targets|points to))\s+(.+)$`)
	cutValueRe  = regexp.MustCompile(`(?i)(?:[.;!?](?:\s|$)|\s+(?:because|since|but|which|while|until|when|although|though)\b|\s+[—–]\s)`)
	auxTailRe   = regexp.MustCompile(`(?i)\s+(?:was|were|is|are|has been|have been|got)$`)
	dependentRe = regexp.MustCompile(`(?i)^(?:(?:caused|triggered|fixed|resolved|mitigated|prevented|replaced) by|due to|because)\b|^\S+(?: \S+){0,2} (?:it|them|this|that)$`)
	labelWords  = toSet(`note warning todo example summary why context update tip important see idea draft proposal question fixme
		was is old new now current previous previously former formerly before after deprecated avoid tried`)

	oldMarkerRe     = markerRe(`was|old|previous(?:ly)?|prior|former(?:ly)?|original(?:ly)?|legacy|before|deprecated|outdated|obsolete|superseded`)
	currentMarkerRe = markerRe(`is|now|current(?:ly)?|new|after|updated`)
	attemptRe       = regexp.MustCompile(`(?i)\b(?:avoid(?:s|ed|ing)?|tri(?:ed|es)|try(?:ing)?|test(?:ed|ing)|attempt(?:s|ed|ing)?|experiment(?:s|ed|ing)?|with|without|instead\s+of|rather\s+than)\b`)
	consequenceRe   = regexp.MustCompile(`(?i)\b(?:br(?:oke|eaks?|eaking|oken)|fail(?:s|ed|ing|ure)?|caus(?:ed|es|ing)|crash(?:ed|es|ing)?|outage|regress(?:ed|ion))\b`)
	quantityHeadRe  = regexp.MustCompile(`(?i)^[$€£]?(` + numberPat + `)(?:(\s*)(%|[a-z]+\b))?`)
	listItemRe      = regexp.MustCompile(`^,(\s*)([^\s,;="'()]+)`)
	thousandsTailRe = regexp.MustCompile(`^\d{3}$`)
	bareMRe         = regexp.MustCompile(`^(\d+(?:\.\d+)?)[mM]$`)
	sizeWords       = toSet("heap memory mem ram size buffer xmx xms disk storage quota")

	undoRe          = regexp.MustCompile(`(?i)\b(?:revert(?:s|ed|ing)?|roll(?:s|ed|ing)?\s+(?:(?:it|that|this|them|the\s+change)\s+)?back|back(?:s|ed|ing)?\s+(?:(?:it|that|this|them|the\s+change)\s+)?out|undo(?:ne|es|ing)?|undid|abandon(?:s|ed|ing)?|scrapped|reversed|(?:did\s+not|didn['’]t|never)\s+(?:stick|last|hold|work|take(?:\s+effect)?|land|ship)|gave\s+up\s+on|(?:went|go(?:es)?|gone|going|moved|changed|set|put|brought|turned|lowered|raised|dropped|switched|dialed|dialled)\s+(?:(?:it|that|this|them)\s+)?back|reset|restor(?:e|ed|es|ing))\b`)
	failedRe        = regexp.MustCompile(`^(?:did\s+not|didn['’]t|never)\s`)
	needsObjectRe   = regexp.MustCompile(`^(?:reset|restor)`)
	pronounInsideRe = regexp.MustCompile(`\s(?:it|that|this|them|the\s+change)\s`)
	returnVerbRe    = regexp.MustCompile(`^(?:went|go(?:es)?|gone|going|moved)\s+back$`)
	people          = toSet("we i they you he she")
	clauseBreakRe   = regexp.MustCompile(`(?i)[,;:—–(]|\s-\s|\b(?:and|but|then|so|though|although|however|later|eventually|afterwards)\b`)
	negationRe      = regexp.MustCompile(`(?i)\b(?:not|never|nobody|nothing|neither|nor|no\s+one)\b|n['’]t\b`)
	passiveTailRe   = regexp.MustCompile(`(?i)\s+(?:was|were|is|are|got|get|gets|has\s+been|have\s+been|had\s+been|been|be|being)$`)
	auxHeadRe       = regexp.MustCompile(`(?i)^(?:was|is|were|are|has|had|did|does|will|would|could|should|seemed|looked|went)\b`)
	determiners     = toSet("the a an this that these those its their our my his her your any no each every some")
	targetStops     = toSet(`to on at in after before for from by with within during next later again yesterday today tonight tomorrow
		last immediately quickly soon shortly promptly right back down up out when because since as and but so then
		hour hours day days week weeks minute minutes month months moment while morning night afternoon evening`)
	changeNouns = toSet(`change changes increase decrease bump update upgrade downgrade switch move migration raise cut reduction
		edit tweak adjustment setting settings value values config configuration fix patch commit rollout deploy deployment`)
	changeModifiers = toSet("old previous prior original earlier new last recent whole entire latest same")
	timeWords       = toSet("ttl timeout interval delay duration time age window period retention expiry backoff")
)

// markerRe matches a label such as "Old setting:" or "Was (2024) -", and a
// parenthesised marker such as "(old)".
func markerRe(words string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)^\s*(?:the\s+)?(?:` + words + `)(?:\s+(?:settings?|values?|config(?:uration)?s?|versions?|defaults?|behaviou?r|approach|numbers?|entry|one|limits?|runbooks?|docs?|wiki|notes?|plans?|design|setup))?\s*(?:\([^)]*\))?\s*(?::|[-–—]\s)|\(\s*(?:` + words + `)\s*\)`)
}

type span struct{ start, end int }

type located struct {
	start, end   int
	claim        Claim
	marker, diff int
}

// ExtractClaims is an alias for Claims.
func ExtractClaims(title, content string) []Claim {
	return Claims(title, content)
}

// Claims returns slot-value claims from the title and content, in text order,
// with at most one claim per slot. When several values are given for one slot,
// one marked current (now, new, "+" in a diff) beats the others and one marked
// old (was, previously, "-" in a diff) becomes the previous value. Values that
// nothing tells apart leave only a weak claim. Only the first 64 KiB are read.
func Claims(title, content string) []Claim {
	text, _ := claimText(title + "\n" + content)
	lines := strings.Split(text, "\n")
	titleEnvs := slotEnvironments(title)
	var slots []string
	bySlot := make(map[string][]located)
	cleaned, following := cleanLines(lines)
	for i, raw := range lines {
		for _, l := range claimsInLine(cleaned[i], following[i], titleEnvs) {
			l.diff = diffMarker(raw)
			if _, seen := bySlot[l.claim.Slot]; !seen {
				slots = append(slots, l.claim.Slot)
			}
			bySlot[l.claim.Slot] = append(bySlot[l.claim.Slot], l)
		}
	}
	var out []Claim
	for _, slot := range slots {
		out = append(out, settle(bySlot[slot]))
	}
	return out
}

// claimText bounds the text that claims are read from, since reading costs a
// few seconds per megabyte. It ends at a line or sentence break, so no value is
// cut short, and reports whether anything was left out.
func claimText(text string) (string, bool) {
	if len(text) <= maxClaimTextBytes {
		return text, false
	}
	head := text[:maxClaimTextBytes+1]
	if i := strings.LastIndexByte(head, '\n'); i >= 0 {
		return head[:i], true
	}
	ends := sentenceEndRe.FindAllStringIndex(head, -1)
	for i := len(ends) - 1; i >= 0; i-- {
		if end := ends[i]; head[end[1]-1] == ' ' || head[end[1]-1] == '\t' {
			return head[:end[0]+1], true
		}
	}
	return "", true
}

func settle(found []located) Claim {
	added, removed := false, false
	for _, l := range found {
		added, removed = added || l.diff > 0, removed || l.diff < 0
	}
	var current, plain []Claim
	prev := ""
	for _, l := range found {
		if l.marker == 0 && added && removed {
			l.marker = l.diff
		}
		switch {
		case l.claim.Weak:
		case l.marker < 0:
			if prev == "" {
				prev = l.claim.Value
			}
		case l.marker > 0:
			current = append(current, l.claim)
		default:
			plain = append(plain, l.claim)
		}
	}
	pick := current
	if len(pick) == 0 {
		pick = plain
	}
	if len(pick) == 0 {
		first := found[0].claim
		first.Weak = true
		return first
	}
	win := pick[0]
	for _, c := range pick[1:] {
		if NormalizeValue(c.Value) != NormalizeValue(win.Value) {
			win.Weak = true
			return win
		}
	}
	if win.PrevValue == "" && prev != "" && NormalizeValue(prev) != NormalizeValue(win.Value) {
		win.PrevValue = prev
	}
	return win
}

func diffMarker(raw string) int {
	switch t := strings.TrimLeft(raw, " \t"); {
	case strings.HasPrefix(t, "+") && !strings.HasPrefix(t, "++"):
		return 1
	case strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--"):
		return -1
	}
	return 0
}

// cleanLines returns each line cleaned, and the next non-empty cleaned line after it.
func cleanLines(lines []string) (cleaned, following []string) {
	cleaned, following = make([]string, len(lines)), make([]string, len(lines))
	next := ""
	for i := len(lines) - 1; i >= 0; i-- {
		cleaned[i], following[i] = cleanLine(lines[i]), next
		if cleaned[i] != "" {
			next = cleaned[i]
		}
	}
	return cleaned, following
}

// Uncovered counts the sentences of content that state something no claim
// captures, leaving out fragments that only comment on one. A memory with such sentences still holds information when all of its
// claims are out of date. Text beyond what Claims reads counts as one more.
func Uncovered(title, content string) int {
	n := 0
	text, cut := claimText(content)
	if cut {
		n++
	}
	titleEnvs := slotEnvironments(title)
	cleaned, following := cleanLines(strings.Split(text, "\n"))
	for i, line := range cleaned {
		claims := claimsInLine(line, following[i], titleEnvs)
		for _, s := range sentences(line) {
			if sentence := line[s.start:s.end]; len(strings.Fields(sentence)) < 3 || dependentRe.MatchString(sentence) {
				continue
			}
			covered := false
			for _, l := range claims {
				covered = covered || (!l.claim.Weak && l.start < s.end && s.start < l.end)
			}
			if !covered {
				n++
			}
		}
	}
	return n
}

func cleanLine(raw string) string {
	line := strings.TrimSpace(strings.NewReplacer("`", "", "**", "").Replace(raw))
	return bulletRe.ReplaceAllString(line, "")
}

func claimsInLine(line, next string, titleEnvs []string) []located {
	var found []located
	add := func(l located) {
		l.claim.Slot = CanonicalSlot(l.claim.Slot)
		l.claim.Value, l.claim.PrevValue = sizedValue(l.claim.Slot, cleanValue(l.claim.Value)), sizedValue(l.claim.Slot, cleanValue(l.claim.PrevValue))
		if l.claim.Slot == "" || l.claim.Value == "" || len(found) >= maxClaimsPerLine {
			return
		}
		for _, f := range found {
			if l.start < f.end && f.start < l.end {
				return
			}
		}
		l.claim.Weak = l.claim.Weak || !HasSubject(l.claim.Slot)
		found = append(found, l)
	}

	for _, s := range sentences(line) {
		if strings.HasPrefix(line[s.end:], "?") {
			continue
		}
		for _, l := range assignmentClaims(line[s.start:s.end], titleEnvs) {
			l.start, l.end = l.start+s.start, l.end+s.start
			add(l)
		}
	}
	if l, ok := labelledClaim(line, titleEnvs); ok {
		add(l)
	}
	for _, l := range proseClaims(line, titleEnvs) {
		add(l)
	}
	for _, s := range sentences(line) {
		if c, ok := looseClaim(line[s.start:s.end]); ok {
			add(located{start: s.start, end: s.end, claim: c})
		}
	}

	sort.SliceStable(found, func(i, j int) bool { return found[i].start < found[j].start })
	spans := sentences(line)
	var undos, nextUndos []undo
	if len(found) > 0 {
		undos = findUndos(line, spans)
		if first := sentences(next); len(first) > 0 {
			nextUndos = findUndos(next, first[:1])
		}
	}
	markers := make(map[int]int)
	kept := found[:0]
	for _, l := range found {
		if reversedLater(line, spans, undos, nextUndos, l) {
			continue
		}
		if s := spanAt(spans, l.start); s < len(spans) {
			marker, known := markers[s]
			if !known {
				marker = markerOf(line[spans[s].start:spans[s].end])
				markers[s] = marker
			}
			l.marker = marker
		}
		kept = append(kept, l)
	}
	return kept
}

func markerOf(sentence string) int {
	switch {
	case oldMarkerRe.MatchString(sentence):
		return -1
	case currentMarkerRe.MatchString(sentence):
		return 1
	}
	return 0
}

func spanAt(spans []span, pos int) int {
	return sort.Search(len(spans), func(i int) bool { return spans[i].end >= pos })
}

func reversedLater(line string, spans []span, undos []undo, nextUndos []undo, l located) bool {
	from := l.start
	if v := strings.ToLower(l.claim.Value); v != "" {
		if i := strings.LastIndex(strings.ToLower(line[l.start:l.end]), v); i >= 0 {
			from = l.start + i + len(v)
		}
	}
	s := spanAt(spans, from)
	if s >= len(spans) {
		return false
	}
	to := spans[s].end
	if s+1 < len(spans) {
		to = spans[s+1].end
	} else if takesBack(nextUndos, l.claim.Slot) {
		return true
	}
	i := sort.Search(len(undos), func(i int) bool { return undos[i].start >= from })
	return takesBack(undos[i:sort.Search(len(undos), func(i int) bool { return undos[i].start >= to })], l.claim.Slot)
}

// undo is a reversal word in a sentence. It takes back the change before it
// when always is set, or when its target names the claim's subject.
type undo struct {
	start  int
	always bool
	target []string
}

func takesBack(undos []undo, slot string) bool {
	var subject []string
	for i, u := range undos {
		if u.always {
			return true
		}
		if len(u.target) == 0 {
			continue
		}
		if subject == nil {
			subject = subjectWords(slot)
		}
		for _, w := range undos[i].target {
			if contains(subject, singular(w)) {
				return true
			}
		}
	}
	return false
}

const undoContextBytes = 160

// findUndos classifies every reversal in the given spans of line: "it was
// reverted", "we rolled back the change", and "Reverted." take back what came
// before; a reversal that names something else, is negated, or is only an
// adjective does not.
func findUndos(line string, spans []span) []undo {
	var out []undo
	for _, sp := range spans {
		for _, m := range undoRe.FindAllStringIndex(line[sp.start:sp.end], -1) {
			start, end := sp.start+m[0], sp.start+m[1]
			pre := line[max(sp.start, start-undoContextBytes):start]
			if b := clauseBreakRe.FindAllStringIndex(pre, -1); b != nil {
				pre = pre[b[len(b)-1][1]:]
			}
			pre = strings.ToLower(strings.TrimSpace(pre))
			verb := strings.ToLower(line[start:end])
			post := strings.TrimSpace(line[end:min(sp.end, end+undoContextBytes)])
			words := strings.Fields(pre)
			last := ""
			if len(words) > 0 {
				last = words[len(words)-1]
			}
			u := undo{start: start}
			switch {
			case failedRe.MatchString(verb):
				u.always, u.target = targetOf(pre, true)
			case negationRe.MatchString(pre), inSet(determiners, last):
				continue
			case passiveTailRe.MatchString(" " + pre):
				u.always, u.target = targetOf(passiveTailRe.ReplaceAllString(" "+pre, ""), true)
			case auxHeadRe.MatchString(post):
				continue
			case pronounInsideRe.MatchString(verb):
				u.always = true
			case returnVerbRe.MatchString(verb):
				u.always, u.target = returnTarget(words, post)
			default:
				u.always, u.target = targetOf(post, !needsObjectRe.MatchString(verb))
			}
			if u.always || len(u.target) > 0 {
				out = append(out, u)
			}
		}
	}
	return out
}

// targetOf reads what a reversal acts on. It applies outright when there is no
// target, or the target is a pronoun or a word like "the change" or "the old
// value"; otherwise it returns the target's words to compare with a subject.
func targetOf(text string, emptyApplies bool) (bool, []string) {
	var nouns []string
	for _, w := range strings.Fields(strings.ToLower(text)) {
		w = strings.Trim(w, ".,;:!?\"'()")
		if len(nouns) == 0 && inSet(determiners, w) {
			continue
		}
		if inSet(targetStops, w) || inSet(determiners, w) || (w != "" && w[0] >= '0' && w[0] <= '9') {
			break
		}
		nouns = append(nouns, w)
	}
	if len(nouns) == 0 {
		return emptyApplies, nil
	}
	for _, w := range nouns {
		if !inSet(changeNouns, w) && !inSet(changeModifiers, w) && !inSet(anaphoric, w) && w != "it" && w != "them" {
			return false, nouns
		}
	}
	return true, nil
}

// returnTarget reads what "went back" or "moved back" acts on: the thing that
// went back, or when people did, where they went back to.
func returnTarget(subject []string, post string) (bool, []string) {
	if len(subject) > 0 && !inSet(people, subject[len(subject)-1]) {
		return targetOf(strings.Join(subject, " "), true)
	}
	rest := strings.Fields(post)
	if len(rest) > 0 && strings.EqualFold(rest[0], "to") {
		rest = rest[1:]
	}
	return targetOf(strings.Join(rest, " "), true)
}

func subjectWords(slot string) []string {
	var out []string
	for _, t := range slotTokens(slot) {
		if !isAttr(t) && !inSet(genericWords, t) && !inSet(environments, t) {
			out = append(out, t)
		}
	}
	return out
}

func withEnvironment(slot string, envs []string) (string, bool) {
	if len(slotEnvironments(slot)) > 0 {
		return slot, true
	}
	return strings.Join(envs, " ") + " " + slot, len(envs) <= 1
}

func assignmentClaims(sentence string, titleEnvs []string) []located {
	var out []located
	unsettled := hedgeRe.MatchString(sentence) || sentenceHedgeRe.MatchString(sentence) || unsettledLabel(sentence)
	firstAttempt := len(sentence) + 1
	for _, re := range []*regexp.Regexp{attemptRe, reversalRe} {
		if m := re.FindStringIndex(sentence); m != nil {
			firstAttempt = min(firstAttempt, m[1])
		}
	}
	lastConsequence := -1
	if ms := consequenceRe.FindAllStringIndex(sentence, -1); ms != nil {
		lastConsequence = ms[len(ms)-1][0]
	}
	envs := slotEnvironments(sentence)
	if len(envs) == 0 {
		envs = titleEnvs
	}
	for _, re := range []*regexp.Regexp{spacedEqRe, compactEqRe} {
		for _, m := range re.FindAllStringSubmatchIndex(sentence, maxClaimsPerLine) {
			key, raw := sentence[m[2]:m[3]], sentence[m[4]:m[5]]
			before, after := sentence[:m[0]], sentence[m[1]:]
			isFlag := strings.HasSuffix(before, "-")
			inCommand := re == compactEqRe && strings.Trim(after, " ,;.") != "" && !strings.ContainsAny(after[:1], ",;")
			attempted := firstAttempt <= m[0] || lastConsequence >= m[1]

			slot := key
			if s := parseSubject(before[max(0, len(before)-maxClauseBytes):]); s.valid && !isFlag && !strings.Contains(key, ".") && len(strings.Fields(s.text)) <= 3 {
				slot = s.text + " " + key
			}
			v, loose := typedValue{class: classWord, text: raw}, false
			if re == spacedEqRe {
				var ok bool
				if v, loose, ok = assignedValue(raw); !ok {
					continue
				}
			} else if typed := readValue(raw); typed.class != classNone {
				v = typed
			}
			end := m[1]
			listed, listEnd, unclear := listValue(sentence, m[5], v.text, key)
			if listEnd > m[5] {
				v.text, v.rest, end = listed, "", max(end, listEnd)
			}
			slot, single := withEnvironment(slot, envs)
			prefix, unconditional := qualify(v.rest, v.class, clause{})
			if prefix != "" {
				slot = prefix + " " + slot
			}
			out = append(out, located{start: m[0], end: end, claim: Claim{
				Slot: slot, Value: v.text,
				Weak: unsettled || attempted || isFlag || inCommand || !single || !unconditional || loose || unclear ||
					!strings.ContainsAny(slot, "._ "),
			}})
		}
	}
	return out
}

// listValue extends a value that a comma continues: "8443,9443" and "web-1,
// web-2" are lists, "1,000" is one number. It reports where the value ends, and
// whether a further value-like item trails off into words.
func listValue(sentence string, end int, first, key string) (string, int, bool) {
	value := first
	if codeValueRe.FindString(first) == "" {
		return value, end, false
	}
	isPort := strings.Contains(strings.ToLower(key), "port")
	for {
		m := listItemRe.FindStringSubmatchIndex(strings.TrimLeft(sentence[end:], " \t"))
		if m == nil {
			return value, end, false
		}
		offset := end + len(sentence[end:]) - len(strings.TrimLeft(sentence[end:], " \t"))
		space, item := sentence[offset+m[2]:offset+m[3]], sentence[offset+m[4]:offset+m[5]]
		rest := strings.TrimLeft(sentence[offset+m[1]:], " \t")
		if strings.HasPrefix(rest, "=") || codeValueRe.FindString(item) == "" {
			return value, end, false
		}
		if !isPort && space == "" && thousandsTailRe.MatchString(leadingDigits(item)) && strings.Trim(value, "$€£0123456789,") == "" {
			value, end = value+","+item, offset+m[1]
			continue
		}
		if rest != "" && !strings.ContainsAny(rest[:1], ",;.!?#(") {
			return value, end, true
		}
		value, end = value+", "+item, offset+m[1]
	}
}

func leadingDigits(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

func unsettledLabel(sentence string) bool {
	m := labelPrefixRe.FindStringSubmatch(sentence)
	if m == nil {
		return false
	}
	first, _, _ := strings.Cut(strings.ToLower(m[1]), " ")
	return inSet(unsettledLabels, first)
}

func assignedValue(raw string) (v typedValue, loose, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw[0] == '"' {
		return typedValue{class: classWord, text: raw}, false, true
	}
	v = readValue(raw)
	if v.class == classQuantity {
		m := quantityHeadRe.FindStringSubmatchIndex(raw)
		if m == nil {
			return typedValue{}, false, false
		}
		end := m[1]
		if m[6] >= 0 {
			if _, known := lookupUnit(raw[m[4]:m[5]], raw[m[6]:m[7]]); !known {
				end = m[3]
			}
		}
		v = typedValue{classQuantity, cleanValue(raw[:end]), strings.TrimSpace(raw[end:])}
	}
	if v.class == classNone {
		word, rest, _ := strings.Cut(raw, " ")
		if rest = strings.TrimSpace(rest); settledTail(rest) {
			return typedValue{classWord, word, rest}, false, true
		}
		return typedValue{class: classWord, text: raw}, true, true
	}
	return v, false, settledTail(v.rest)
}

func settledTail(rest string) bool {
	return rest == "" || strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, "#") || strings.HasPrefix(rest, "//") ||
		qualifierRe.MatchString(rest)
}

func labelledClaim(line string, titleEnvs []string) (located, bool) {
	m := colonRe.FindStringSubmatchIndex(line)
	if m == nil {
		return located{}, false
	}
	key, raw := line[m[2]:m[3]], line[m[4]:m[5]]
	if inSet(labelWords, strings.ToLower(key)) {
		return located{}, false
	}
	first := raw
	if stop := sentenceEndRe.FindStringIndex(raw); stop != nil {
		first = raw[:stop[0]]
	}
	s := parseSubject(key)
	dotted := !strings.Contains(key, " ") && strings.Contains(key, ".")
	if s.valid && len(first) <= maxClauseBytes && !hedgeRe.MatchString(first) && !sentenceHedgeRe.MatchString(first) {
		c := clause{text: first, envs: slotEnvironments(line)}
		if len(c.envs) == 0 {
			c.envs = titleEnvs
		}
		claim, ok := c.bind(s, first)
		if v := readValue(first); v.class == classNone {
			word := readWord(first)
			ok = ok && (word.rest == "" || word.rest[0] == ',' || word.rest[0] == '(')
		}
		if !ok && dotted {
			v := readValue(first)
			if v.class == classNone {
				v = readWord(first)
			}
			claim, ok = c.build(key, "", v)
		}
		if ok {
			claim.Transition = false
			return located{start: m[0], end: m[4] + len(first), claim: claim}, true
		}
	}
	if len(strings.Fields(key)) > 3 {
		return located{}, false
	}
	value := raw
	if stop := cutValueRe.FindStringIndex(raw); stop != nil {
		value = raw[:stop[0]]
	}
	return located{start: m[0], end: m[3], claim: Claim{Slot: key, Value: value, Weak: true}}, true
}

func looseClaim(sentence string) (Claim, bool) {
	if m := fromToRe.FindStringSubmatch(sentence); m != nil {
		if s := parseSubject(auxTailRe.ReplaceAllString(m[1], "")); s.valid {
			return Claim{Slot: s.text, Value: untilStop(m[3]), PrevValue: m[2], Transition: true, Weak: true}, true
		}
	}
	if m := nowUsesRe.FindStringSubmatch(sentence); m != nil {
		if s := parseSubject(m[1]); s.valid {
			return Claim{Slot: s.text, Value: untilStop(m[2]), Transition: true, Weak: true}, true
		}
	}
	return Claim{}, false
}

// sizedValue reads a bare "m" after a number as megabytes when the slot names a
// size, since it means minutes elsewhere.
func sizedValue(slot, value string) string {
	m := bareMRe.FindStringSubmatch(value)
	if m == nil {
		return value
	}
	size := false
	for _, t := range slotTokens(slot) {
		if inSet(timeWords, t) {
			return value
		}
		size = size || inSet(sizeWords, t)
	}
	if !size {
		return value
	}
	return m[1] + " MB"
}

func untilStop(s string) string {
	if m := valueStopRe.FindStringIndex(s); m != nil && m[0] > 0 {
		return s[:m[0]]
	}
	return s
}

func cleanValue(s string) string {
	s = strings.Trim(s, " \t\"'`.,;:!?")
	if utf8.RuneCountInString(s) > maxClaimValue {
		s = string([]rune(s)[:maxClaimValue])
	}
	return strings.TrimSpace(s)
}
