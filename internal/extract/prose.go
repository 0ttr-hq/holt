package extract

import (
	"regexp"
	"strings"
)

const (
	maxClauseBytes = 400

	adverb     = `(?:now|currently|still|also|already|recently|since|just|always|only)`
	changeVerb = `(?:changed|raised|lowered|moved|switched|migrated|relocated|increased|decreased|reduced|bumped|upgraded|downgraded|updated|dropped|cut|set|shifted|extended|shortened|went|grew)`
	placeVerb  = `(?:lives?|runs?|resides?|listens?|starts?|begins?|happens?|occurs?|fires?|kicks? off|takes? place|goes out|go out|(?:is|are) (?:now |currently )?(?:hosted|located|deployed|listening|running|served|scheduled))`
	numberPat  = `(?:\d[\d,]*(?:\.\d+)?|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve)`
	weekdayPat = `(?:mon|tues|wednes|thurs|fri|satur|sun)days?`
	clockPat   = `(?:\d{1,2}:\d{2}(?::\d{2})?(?:\s*(?:am|pm))?|\d{1,2}\s*(?:am|pm)|noon|midnight)(?-i:\s+(?:UTC|GMT|[A-Z]{1,3}[SD]?T)\b)?`
	unitPat    = `(?:ms|msecs?|milliseconds?|s|secs?|seconds?|m|mins?|minutes?|h|hrs?|hours?|d|days?|w|wks?|weeks?|months?|y|yrs?|years?)`
)

var (
	sentenceEndRe   = regexp.MustCompile(`[.!?]+["')]*(?:\s+|$)|;\s+`)
	clauseEndRe     = regexp.MustCompile(`(?i),\s+(?:(?:and|but|so)\s+)?|:\s+|\s+[–—-]+\s+|\s+(?:and|but|so|because|since|while|whereas)\s+(?:the|we|our|its?|they|i)\s`)
	hedgeRe         = regexp.MustCompile(`(?i:\b(?:not|never|no longer|cannot|should|could|would|might|maybe|probably|perhaps|propos(?:ed|es|al)|consider(?:ing)?|plan(?:s|ned|ning)? to|wants? to|will|used to|previously|formerly|going to|about to|if|unless|whether|when|whenever|while|until|assuming|suppose|except|depending|for example|for instance|such as|temporarily|locally|tomorrow|for now|for the (?:moment|time being)|just for|(?:this|next) (?:week|month|quarter|sprint|time) only|next (?:week|month|quarter|sprint|year)|this (?:mon|tues|wednes|thurs|fri|satur|sun)day|apparently|reportedly|supposedly|allegedly|seemingly|presumably|possibly|(?:un)?likely|rumou?red|unconfirmed|afaik|iirc|i (?:think|believe|guess)|seems?|appears? to|as long as|so long as|provided\s+(?:that\s+)?(?:the|we|it|they|you|our|a|an|there)|providing|once\s+(?:the|we|it|they|you|our|this|that|there))\b|n['’]t\b|\be\.g\.)|\bmay\b`)
	sentenceHedgeRe = regexp.MustCompile(`(?i)\b(?:(?:i|we)\s+(?:think|believe|guess|heard|hear|assume|suspect)|not\s+(?:sure|certain|confirmed|verified)|unsure|unverified|unconfirmed|tbc|tbd|to\s+be\s+(?:confirmed|determined|decided|checked|verified))\b|\(\s*(?:temp|temporary|tentative|wip|guess|estimated?)\s*\)`)
	reversalRe      = regexp.MustCompile(`(?i)\b(?:revert(?:s|ed|ing)?|roll(?:s|ed|ing)?\s+(?:(?:it|that|this|them|the\s+change)\s+)?back|back(?:s|ed|ing)?\s+(?:(?:it|that|this|them|the\s+change)\s+)?out|undo(?:ne)?|undid|abandon(?:s|ed|ing)?|scrapped|reversed|(?:did\s+not|didn['’]t|never)\s+(?:stick|last|hold|work|take(?:\s+effect)?|land|ship)|gave\s+up\s+on)\b`)
	recurrenceRe    = regexp.MustCompile(`(?i)\b(?:every|each|daily|nightly|weekly|hourly|monthly|quarterly|yearly|annually|bi-?weekly|fortnightly|weekdays|weekends|weeknights|mornings|afternoons|evenings|nights|(?:mon|tues|wednes|thurs|fri|satur|sun)days|per\s+(?:day|week|month|year)|a\s+(?:day|week|month|year)|usually|normally|always|routinely|regularly|recurring|by\s+default|cron)\b`)
	singleDayRe     = regexp.MustCompile(`(?i)^(?:mon|tues|wednes|thurs|fri|satur|sun)day(?:\s|$)`)
	timezoneRe      = regexp.MustCompile(`\s(?:UTC|GMT|[A-Z]{1,3}[SD]?T)$`)
	decimalUnitRe   = regexp.MustCompile(`(?i)^\d+\.\d+\s*(?:%|(?:percent|` + unitPat + `|b|bytes?|[kmgt]i?b)\b)`)
	conditionRe     = regexp.MustCompile(`(?i)^(?:only\b|(?:if|unless|whether|when|whenever|while|until|assuming|suppose|except|depending|as long as|so long as|provided|providing)\b|(?:starting|beginning|effective)\s+(?:on\s+|from\s+)?(?:` + monthNames + `|` + monthAbbrevs + `|next|tomorrow|\d))`)

	copulaRe         = regexp.MustCompile(`(?i)^(.+?)\s+(?:` + adverb + `\s+)?(?:is|are)\s+(?:` + adverb + `\s+)?(?:(?:set|configured)\s+to\s+)?(.+)$`)
	nowRe            = regexp.MustCompile(`(?i)\bnow\b`)
	configuredRe     = regexp.MustCompile(`(?i)^(.+?)\s+(?:set|configured)\s+to\s+(.+)$`)
	changedRe        = regexp.MustCompile(`(?i)^(.+?)\s+(?:(?:was|were|has been|have been|had been|is|are|got|gets|has|have)\s+)?(?:` + adverb + `\s+)?` + changeVerb + `\s+(?:(?:up|down|over|back)\s+)?(?:from\s+(.+?)\s+)?to\s+(.+)$`)
	weChangedRe      = regexp.MustCompile(`(?i)\b(?:we|i|they)(?:['’]ve)?\s+(?:have\s+)?(?:` + adverb + `\s+)?` + changeVerb + `\s+(.+?)\s+(?:(?:up|down|over|back)\s+)?(?:from\s+(.+?)\s+)?to\s+(.+)$`)
	placeVerbRe      = regexp.MustCompile(`(?i)\b` + placeVerb + `\b`)
	trailingAdverbRe = regexp.MustCompile(`(?i)\s+` + adverb + `\s*$`)
	placeRe          = regexp.MustCompile(`(?i)^(` + placeVerb + `)\s+(?:(?:on|at|in|every|each)\s+)?(.+)$`)
	roleRe           = regexp.MustCompile(`^([A-Z][\w'-]*(?:\s+[A-Z][\w'-]*)?)\s+(?:is|became)\s+(?:now\s+)?(?:the\s+)?(?:new\s+|current\s+)?([\w-]+(?:\s+[\w-]+){0,2})\s+(?:for|of)\s+(.+)$`)
	tookOverRe       = regexp.MustCompile(`^([A-Z][\w'-]*(?:\s+[A-Z][\w'-]*)?)\s+(?:has\s+taken|took|takes|is\s+taking)\s+over\s+(?:as\s+)?(?:the\s+)?([\w-]+(?:\s+[\w-]+){0,2})\s+(?:for|of)\s+(.+)$`)
	ownsRe           = regexp.MustCompile(`^((?:[Tt]he\s+)?[\w-]+(?:\s+[\w-]+)?)\s+(?:now\s+)?owns\s+(.+)$`)
	keepsRe          = regexp.MustCompile(`(?i)^(.+?)\s+(?:now\s+)?(?:keeps?|retains?|stores?)\s+(.+?)\s+for\s+(` + numberPat + `\s*` + unitPat + `\b.*)$`)
	keptRe           = regexp.MustCompile(`(?i)^(.+?)\s+(?:is|are)\s+(?:now\s+)?(?:kept|retained|stored)\s+for\s+(` + numberPat + `\s*` + unitPat + `\b.*)$`)
	productRe        = regexp.MustCompile(`^(.+?)\s+(?:(?:[Nn]ow|[Cc]urrently)\s+)?(?:runs?|uses?|(?:is|are)\s+(?:now\s+)?(?:on|running|using)|(?:(?:was|were|has been)\s+)?(?:upgraded|moved|migrated|went\s+up)\s+to)\s+([A-Z][A-Za-z+#]*)\s+(v?\d+(?:\.\d+)*)\b(.*)$`)
	usesAttrRe       = regexp.MustCompile(`(?i)^(.+?)\s+(?:now\s+)?(?:uses?|has|have)\s+(?:the\s+|an?\s+)?([\w-]+(?:\s+[\w-]+){0,2}?)\s+(?:of\s+)?(\S*[\d_/.-]\S*.*)$`)
	usesAsRe         = regexp.MustCompile(`(?i)^(.+?)\s+(?:now\s+)?uses?\s+(\S+(?:\s+\S+)?)\s+(?:as|for)\s+(?:its|the|their|our)\s+(.+)$`)
	weRunCountRe     = regexp.MustCompile(`(?i)^we\s+(?:now\s+)?(?:run|have|operate)\s+(` + numberPat + `)\s+(.+)$`)
	thresholdRe      = regexp.MustCompile(`(?i)^(.+?\s+\S*[^s\s]s(?:\s+(?:out|off|down|up))?)\s+after\s+(` + numberPat + `)\s*(.+)$`)
	unitOnlyRe       = regexp.MustCompile(`(?i)^` + unitPat + `\b(.*)$`)
	labelPrefixRe    = regexp.MustCompile(`^([A-Za-z][\w.\-]*(?:\s+[\w.\-]+){0,5}):\s+(.+)$`)
	leadingInRe      = regexp.MustCompile(`(?i)^(?:in|on|for|under|with|at|during)\s+(.+)$`)

	ipValueRe      = regexp.MustCompile(`^(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	urlValueRe     = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://\S+`)
	pathValueRe    = regexp.MustCompile(`^(?:~|\.{1,2})?/[\w.@<>+-]+(?:/[\w.@<>+-]*)*`)
	fqdnValueRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}(?::\d{1,5})?`)
	hostValueRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:-[A-Za-z0-9]+)*-\d+\b`)
	fileSuffixRe   = regexp.MustCompile(`(?i)\.(?:ya?ml|json|toml|ini|conf|cfg|md|txt|csv|log|sh|py|go|js|ts|rb|rs|java|sql|html|xml|lock|env|gz|zip|tar)$`)
	portValueRe    = regexp.MustCompile(`(?i)^(?:TCP |UDP )?port\s+(\d{1,5})\b`)
	leadingPortRe  = regexp.MustCompile(`^\d{1,5}\b`)
	bareNumberRe   = regexp.MustCompile(`^\d{2,5}\b`)
	clockValueRe   = regexp.MustCompile(`^(?i:(?:at\s+)?)(?:(?i)` + clockPat + `)`)
	dayValueRe     = regexp.MustCompile(`^(?i)(?:every\s+|each\s+)?(?:second\s+|other\s+)?` + weekdayPat + `\b(?:\s+(?:at\s+)?` + clockPat + `)?`)
	monthDayRe     = regexp.MustCompile(`^(?i)(?:the\s+)?(?:\d{1,2}(?:st|nd|rd|th)|first|last)(?:\s+(?:business|working|calendar))?(?:\s+day)?(?:\s+of\s+(?:each|every|the)\s+(?:month|quarter|week))?`)
	versionValueRe = regexp.MustCompile(`^v?\d+(?:\.\d+)+[\w-]*`)
	quantValueRe   = regexp.MustCompile(`^(?i)[$€£]?` + numberPat + `\s*(?:%|[a-z]+\b)?`)
	codeValueRe    = regexp.MustCompile(`^\S*[\d_/.-]\S*`)

	valueStopRe    = regexp.MustCompile(`(?i)(?:^|\s+)(?:as of|as|once|provided|providing|per\s+(?:the|our|their|his|her|my|an?)|because|since|after|before|behind|but|which|that|so|now|then|instead|to|followed|via|by|with|through|and|or|in|on|at|for|under|from|within|if|when|unless|while|until|although|though|whereas|these|this|today|again|starting|only|during|temporarily|(?-i:per\s+[A-Z][a-z]+))\b|\s*[(,]|\s+(?:[–—-]+\s|#)`)
	oneOffRe       = regexp.MustCompile(`(?i)^(?:today|tonight|this|next)\b`)
	limitedRe      = regexp.MustCompile(`(?i)^(?:for|just)\s+(?:this|the next|a)\b`)
	abbreviationRe = regexp.MustCompile(`(?i)\b(?:e\.g|i\.e|vs|approx|incl)$`)
	rejectRestRe   = regexp.MustCompile(`(?i)^(?:(?:if|when|whenever|unless|while|until|during|only|except|depending|or|between|to\s+\d|versus|vs)\b|(?:and|,|-|–|/|&)\s*(?:the\s+)?(?:\d|port\b|` + weekdayPat + `|[a-z][\w-]*[-.]\d))`)
	venueRe        = regexp.MustCompile(`(?i)^(?:in|at)\s`)
	ownPartRe      = regexp.MustCompile(`(?i)^(?:in|on|at)\s+its\s+`)
	qualifierRe    = regexp.MustCompile(`(?i)^(?:in|on|for|under|within|at)\s+(.+)$`)
	temporalWordRe = regexp.MustCompile(`(?i)^(?:the\s+)?(?:now|moment|time being|today|this|last|next|past|start|end|beginning|good|\d{4}\b|early|late|mid|` + monthNames + `|` + monthAbbrevs + `|` + clockPat + `)\b`)
	objectCutRe    = regexp.MustCompile(`(?i)\s+(?:this|these|at|as of|starting|from|since|until|in|on|next|last|now|today|again|because|after|before|while|when|if|and|or|but|with|to|by|so)\b|\s*[(,]`)

	subjectDrop = toSet("the our also now currently today so and but then still fyi btw update reminder")
	anaphoric   = toSet("its their his her my your this that these those each every some any most all no a an another other both such one nobody noone none everyone everybody someone somebody anyone anybody whoever")
	subjectStop = toSet(`is are was were be been being am has have had do does did can to with from by on in at into onto over under
		and or than that which who whom whose when where if as because since after before per via about
		says said say think thinks thought believes claims claimed reported reports noticed noted found suggests suggested wants
		asked told means shows showed makes using adds
		we i you they he she it there here what how why not no never the a an`)
	imperatives     = toSet("make set run use add export let keep see check move raise lower")
	valueLeadReject = toSet(`a an not too very so on in at to for about being going still only based up down out what where how why
		that one as under over also more less much better worse from with by per if when always never often usually it there`)
	vagueValues = toSet(`wrong broken fine ok okay good bad high low slow fast missing unknown important required optional different
		same similar unclear stale outdated old new empty full available unavailable ready done down up gone here there right
		correct incorrect safe unsafe critical big small large long short clear easy hard late early true-ish necessary`)
	settledValues   = toSet("enabled disabled unlimited deprecated")
	qualifierNoise  = toSet("config configuration environment env")
	unsettledLabels = toSet(`todo example proposal idea question draft fixme avoid tried attempted rejected reverted rolled backed abandoned
		alternative alternatives option options plan fallback suggestion suggestions hypothesis unverified guess maybe candidate q`)
	contextLabels = toSet("note notes warning todo example summary why context update tip important see fyi reminder heads-up fix solution resolution answer decision outcome")
)

type valueClass int

const (
	classNone valueClass = iota
	classHost
	classURL
	classPath
	classPort
	classClock
	classDay
	classVersion
	classQuantity
	classWord
)

var classAttr = map[valueClass]string{
	classHost: "host", classURL: "url", classPath: "path", classPort: "port", classClock: "time", classDay: "day",
}

type typedValue struct {
	class valueClass
	text  string
	rest  string
}

type phrase struct {
	text  string
	attr  bool
	valid bool
}

type clause struct {
	text       string
	start      int
	label      string
	envs       []string
	qualifier  string
	incomplete bool
}

func proseClaims(line string, titleEnvs []string) []located {
	var out []located
	for _, s := range sentences(line) {
		sentence := line[s.start:s.end]
		if strings.Contains(line[s.end:min(len(line), s.end+1)], "?") || sentenceHedgeRe.MatchString(sentence) {
			continue
		}
		for _, c := range clausesOf(sentence, titleEnvs) {
			if c.incomplete || len(c.text) > maxClauseBytes || hedgeRe.MatchString(c.text) {
				continue
			}
			if claim, ok := clauseClaim(c); ok {
				out = append(out, located{start: s.start + c.start, end: s.start + c.start + len(c.text), claim: claim})
			}
		}
	}
	return out
}

func sentences(line string) []span {
	var out []span
	for _, s := range splitSpans(line, sentenceEndRe) {
		if n := len(out); n > 0 && abbreviationRe.MatchString(line[max(out[n-1].start, out[n-1].end-8):out[n-1].end]) {
			out[n-1].end = s.end
			continue
		}
		out = append(out, s)
	}
	return out
}

func splitSpans(text string, re *regexp.Regexp) []span {
	var out []span
	at := 0
	for _, m := range re.FindAllStringIndex(text, -1) {
		if m[0] > at {
			out = append(out, span{at, m[0]})
		}
		at = m[1]
	}
	if at < len(text) {
		out = append(out, span{at, len(text)})
	}
	return out
}

func clausesOf(sentence string, titleEnvs []string) []clause {
	label, offset := "", 0
	if m := labelPrefixRe.FindStringSubmatchIndex(sentence); m != nil {
		label, offset = sentence[m[2]:m[3]], m[4]
	}
	if first, _, _ := strings.Cut(strings.ToLower(label), " "); inSet(unsettledLabels, first) {
		return nil
	}
	body := sentence[offset:]
	envs := slotEnvironments(sentence)
	if len(envs) == 0 {
		envs = titleEnvs
	}
	if one := singular(strings.ToLower(label)); strings.Contains(label, " ") || inSet(contextLabels, one) || inSet(genericWords, one) || isAttr(one) {
		label = ""
	}

	var spans []span
	at := 0
	for _, m := range clauseEndRe.FindAllStringIndex(body, -1) {
		if m[0] > at {
			spans = append(spans, span{at, m[0]})
		}
		at = m[1]
		if tail := strings.TrimRight(body[m[0]:m[1]], " "); !strings.ContainsAny(tail, ",:") {
			if i := strings.LastIndexByte(tail, ' '); i > 0 && strings.ContainsAny(tail, "abcdefghijklmnopqrstuvwxyz") {
				at = m[0] + i + 1
			}
		}
	}
	spans = append(spans, span{at, len(body)})

	var out []clause
	qualifier, conditional := "", false
	for i, s := range spans {
		text := strings.TrimSpace(body[s.start:s.end])
		if text == "" {
			continue
		}
		if conditionRe.MatchString(text) {
			conditional = true
			if len(out) > 0 {
				out[len(out)-1].incomplete = true
			}
		}
		if i == 0 && len(spans) > 1 {
			if m := leadingInRe.FindStringSubmatch(text); m != nil && !temporalWordRe.MatchString(m[1]) {
				qualifier = m[1]
			}
		}
		if len(out) > 0 && s.start > 0 && rejectRestRe.MatchString(", "+text) && !portValueRe.MatchString(text) {
			out[len(out)-1].incomplete = true
		}
		out = append(out, clause{
			text: text, start: offset + s.start, label: label, envs: envs, qualifier: qualifier, incomplete: conditional,
		})
	}
	return out
}

func parseSubject(raw string) phrase {
	words := strings.Fields(strings.Trim(raw, " ,"))
	for len(words) > 0 && inSet(subjectDrop, strings.ToLower(words[0])) {
		words = words[1:]
	}
	if len(words) == 0 || len(words) > 8 || inSet(anaphoric, strings.ToLower(words[0])) || inSet(imperatives, strings.ToLower(words[0])) {
		return phrase{}
	}
	joined := strings.Join(words, " ")
	for _, sep := range []string{" of ", " for "} {
		if head, tail, ok := strings.Cut(joined, sep); ok {
			joined = strings.TrimPrefix(strings.TrimPrefix(tail, "the "), "our ") + " " + head
			break
		}
	}
	words = strings.Fields(joined)
	for _, w := range words {
		lw := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(w, "'s"), "’s"))
		if inSet(subjectStop, lw) || inSet(anaphoric, lw) || lw == "of" || lw == "for" || strings.ContainsAny(w, "\"()=<>|{}[]$") {
			return phrase{}
		}
	}
	tokens := slotTokens(joined)
	if len(tokens) == 0 {
		return phrase{}
	}
	return phrase{text: joined, attr: isAttr(tokens[len(tokens)-1]), valid: true}
}

func parseObject(raw string) phrase {
	if m := objectCutRe.FindStringIndex(raw); m != nil {
		raw = raw[:m[0]]
	}
	return parseSubject(raw)
}

func readValue(raw string) typedValue {
	raw = strings.TrimSpace(raw)
	for _, lead := range []string{"on ", "at ", "in "} {
		if len(raw) > 3 && strings.EqualFold(raw[:3], lead) {
			raw = strings.TrimSpace(raw[3:])
			break
		}
	}
	cut := func(class valueClass, end int) typedValue {
		return typedValue{class, cleanValue(raw[:end]), strings.TrimSpace(raw[end:])}
	}
	if m := portValueRe.FindStringSubmatchIndex(raw); m != nil {
		return typedValue{classPort, raw[m[2]:m[3]], strings.TrimSpace(raw[m[1]:])}
	}
	for _, p := range []struct {
		class valueClass
		re    *regexp.Regexp
	}{
		{classURL, urlValueRe}, {classHost, ipValueRe}, {classPath, pathValueRe},
		{classClock, clockValueRe}, {classDay, dayValueRe}, {classVersion, versionValueRe},
	} {
		if p.class == classVersion && decimalUnitRe.MatchString(raw) {
			continue
		}
		if m := p.re.FindStringIndex(raw); m != nil {
			return cut(p.class, m[1])
		}
	}
	if m := monthDayRe.FindStringIndex(raw); m != nil && strings.Contains(strings.ToLower(raw[:m[1]]), " ") {
		if text := strings.ToLower(raw[:m[1]]); strings.Contains(text, "day") || strings.Contains(text, " of ") {
			return cut(classDay, m[1])
		}
	}
	for _, re := range []*regexp.Regexp{fqdnValueRe, hostValueRe} {
		if m := re.FindStringIndex(raw); m != nil && !fileSuffixRe.MatchString(raw[:m[1]]) {
			return cut(classHost, m[1])
		}
	}
	if m := quantValueRe.FindStringIndex(raw); m != nil {
		end := m[1]
		if first := strings.IndexAny(raw[:end], " \t"); first > 0 {
			if stop := valueStopRe.FindStringIndex(raw[first:]); stop != nil && stop[0] == 0 {
				end = first
			}
		}
		rest := raw[end:]
		if stop := valueStopRe.FindStringIndex(rest); stop != nil {
			end += stop[0]
		} else {
			end = len(raw)
		}
		return cut(classQuantity, end)
	}
	return typedValue{}
}

func readWord(raw string) typedValue {
	raw = strings.TrimSpace(raw)
	if len(raw) > 4 && strings.EqualFold(raw[:4], "the ") {
		raw = raw[4:]
	}
	first, _, _ := strings.Cut(raw, " ")
	if inSet(valueLeadReject, strings.ToLower(first)) {
		return typedValue{}
	}
	end := len(raw)
	if m := valueStopRe.FindStringIndex(raw); m != nil {
		end = m[0]
	}
	text := cleanValue(raw[:end])
	words := strings.Fields(strings.ToLower(text))
	if len(words) == 0 || len(words) > 4 || inSet(vagueValues, words[0]) {
		return typedValue{}
	}
	if last := words[len(words)-1]; !inSet(settledValues, last) && codeValueRe.FindString(last) == "" {
		for _, end := range []string{"ed", "ing", "ly", "able", "ful"} {
			if len(last) > 4 && strings.HasSuffix(last, end) {
				return typedValue{}
			}
		}
	}
	return typedValue{classWord, text, strings.TrimSpace(raw[end:])}
}

func numericAttr(subject string) bool {
	tokens := slotTokens(subject)
	last := tokens[len(tokens)-1]
	return inSet(numericAttrs, last) && !inSet(wordAttrs, last)
}

// qualify turns what follows a value into a slot prefix. It fails when the text
// makes the value conditional or lists further values.
func qualify(rest string, class valueClass, c clause) (string, bool) {
	rest = strings.TrimSpace(rest)
	if rejectRestRe.MatchString(rest) || limitedRe.MatchString(rest) || ((class == classClock || class == classDay) && oneOffRe.MatchString(rest)) {
		return "", false
	}
	prefix := c.qualifier
	venue := (class == classClock || class == classDay) && venueRe.MatchString(rest)
	if m := qualifierRe.FindStringSubmatch(rest); !venue && m != nil && !temporalWordRe.MatchString(m[1]) && !strings.Contains(m[1], "@") {
		target := m[1]
		if stop := objectCutRe.FindStringIndex(target); stop != nil {
			target = target[:stop[0]]
		}
		words := strings.Fields(target)
		prefix += " " + strings.Join(words[:min(len(words), 4)], " ")
	}
	var kept []string
	for _, t := range slotTokens(prefix) {
		if !inSet(environments, t) && !inSet(anaphoric, t) && !inSet(qualifierNoise, t) {
			kept = append(kept, t)
		}
	}
	return strings.Join(kept, " "), true
}

func (c clause) build(subject, attr string, v typedValue) (Claim, bool) {
	prefix, ok := qualify(v.rest, v.class, c)
	if !ok || v.text == "" {
		return Claim{}, false
	}
	if ownPartRe.MatchString(strings.TrimSpace(v.rest)) {
		subject, prefix = subject+" "+prefix, ""
	}
	var parts []string
	have := slotTokens(subject)
	for _, t := range slotTokens(c.label) {
		if !contains(have, t) {
			parts = append(parts, t)
		}
	}
	slot := strings.Join(append(parts, prefix, subject, attr), " ")
	if stated := slotEnvironments(slot); len(stated) == 0 {
		if len(c.envs) > 1 {
			return Claim{}, false
		}
		slot = strings.Join(c.envs, " ") + " " + slot
	}
	return Claim{Slot: slot, Value: v.text, Transition: nowRe.MatchString(c.text), Weak: oneOffTime(c, v)}, true
}

func oneOffTime(c clause, v typedValue) bool {
	switch v.class {
	case classClock:
	case classDay:
		if !singleDayRe.MatchString(v.text) {
			return false
		}
	default:
		return false
	}
	return !recurrenceRe.MatchString(c.label+" "+c.text) && !timezoneRe.MatchString(v.text)
}

func (c clause) withoutNamedEnvs(name string) clause {
	named := slotEnvironments(name)
	if len(named) == 0 {
		return c
	}
	others := slotEnvironments(strings.Replace(c.text, name, " ", 1))
	var kept []string
	for _, e := range c.envs {
		if !contains(named, e) || contains(others, e) {
			kept = append(kept, e)
		}
	}
	c.envs = kept
	return c
}

func (c clause) bind(s phrase, raw string) (Claim, bool) {
	if !s.valid {
		return Claim{}, false
	}
	v := readValue(raw)
	if tokens := slotTokens(s.text); tokens[len(tokens)-1] == "port" {
		if n := leadingPortRe.FindString(raw); n != "" {
			v = typedValue{classPort, n, strings.TrimSpace(raw[len(n):])}
			if stop := valueStopRe.FindStringIndex(" " + v.rest); v.rest != "" && (stop == nil || stop[0] > 0) {
				return Claim{}, false
			}
		}
	}
	if s.attr {
		if v.class == classNone && !numericAttr(s.text) {
			v = readWord(raw)
		}
		if v.class == classNone {
			return Claim{}, false
		}
		return c.build(s.text, "", v)
	}
	attr, ok := classAttr[v.class]
	if !ok {
		return Claim{}, false
	}
	return c.build(s.text, attr, v)
}

func clauseClaim(c clause) (Claim, bool) {
	for _, rule := range []func(clause) (Claim, bool){
		roleClaim, keepsClaim, productClaim, changeClaim, thresholdClaim, placeClaim, usesClaim, copulaClaim, identifierClaim,
	} {
		if claim, ok := rule(c); ok {
			return claim, true
		}
	}
	return Claim{}, false
}

func roleClaim(c clause) (Claim, bool) {
	for i, re := range []*regexp.Regexp{roleRe, tookOverRe} {
		m := re.FindStringSubmatch(c.text)
		if m == nil {
			continue
		}
		if article, _, _ := strings.Cut(m[2], " "); article == "a" || article == "an" {
			continue
		}
		role := slotTokens(m[2])
		target, rest := m[3], ""
		if cut := objectCutRe.FindStringIndex(target); cut != nil {
			target, rest = target[:cut[0]], target[cut[0]:]
		}
		object := parseSubject(target)
		if inSet(anaphoric, strings.ToLower(m[1])) {
			continue
		}
		if len(role) == 0 || !inSet(roleWords, role[len(role)-1]) || !object.valid {
			continue
		}
		claim, ok := c.withoutNamedEnvs(m[1]).build(object.text, m[2], typedValue{class: classWord, text: m[1], rest: strings.TrimSpace(rest)})
		claim.Transition = claim.Transition || i == 1
		return claim, ok
	}
	if m := ownsRe.FindStringSubmatch(c.text); m != nil {
		owner, object := parseSubject(m[1]), parseSubject(m[2])
		if owner.valid && object.valid && len(strings.Fields(object.text)) <= 4 {
			return c.withoutNamedEnvs(owner.text).build(object.text, "owner", typedValue{class: classWord, text: owner.text})
		}
	}
	return Claim{}, false
}

func keepsClaim(c clause) (Claim, bool) {
	if m := keptRe.FindStringSubmatch(c.text); m != nil {
		if s := parseSubject(m[1]); s.valid {
			return c.build(s.text, "retention", readValue(m[2]))
		}
	}
	if m := keepsRe.FindStringSubmatch(c.text); m != nil {
		s, object := parseSubject(m[1]), parseSubject(m[2])
		if s.valid && object.valid {
			return c.build(s.text+" "+object.text, "retention", readValue(m[3]))
		}
	}
	return Claim{}, false
}

func productClaim(c clause) (Claim, bool) {
	m := productRe.FindStringSubmatch(c.text)
	if m == nil || isCommon(m[2]) || strings.EqualFold(m[2], "port") {
		return Claim{}, false
	}
	s := parseSubject(m[1])
	if !s.valid || strings.HasPrefix(m[4], ":") {
		return Claim{}, false
	}
	return c.build(s.text, m[2]+" version", typedValue{classVersion, m[3], m[4]})
}

func changeClaim(c clause) (Claim, bool) {
	m := weChangedRe.FindStringSubmatch(c.text)
	if m == nil {
		m = changedRe.FindStringSubmatch(c.text)
	}
	if m == nil {
		return Claim{}, false
	}
	s := parseSubject(m[1])
	if !s.valid {
		return Claim{}, false
	}
	claim, ok := c.bind(s, m[3])
	if !ok {
		v := readValue(m[3])
		if v.class != classQuantity {
			return Claim{}, false
		}
		attr := ""
		if _, bare := numberValue(v.text); bare && strings.HasSuffix(strings.ToLower(s.text), "s") {
			attr = "count"
		} else if m[2] == "" {
			return Claim{}, false
		}
		if claim, ok = c.build(s.text, attr, v); !ok {
			return Claim{}, false
		}
	}
	claim.Transition = true
	claim.PrevValue = previousValue(m[2], claim.Value)
	return claim, true
}

func numberValue(s string) (string, bool) {
	if n, ok := numberWords[strings.ToLower(s)]; ok {
		return n, true
	}
	return s, s != "" && strings.Trim(s, "0123456789,.") == ""
}

func previousValue(prev, value string) string {
	prev = cleanValue(prev)
	if v := readValue(prev); v.class != classNone && v.class != classQuantity {
		prev = v.text
	}
	if _, bare := numberValue(prev); !bare {
		return prev
	}
	if number, rest, ok := strings.Cut(value, " "); ok {
		if _, bare := numberValue(number); bare {
			return cleanValue(prev + " " + rest)
		}
	}
	return prev
}

func thresholdClaim(c clause) (Claim, bool) {
	m := thresholdRe.FindStringSubmatch(c.text)
	if m == nil {
		return Claim{}, false
	}
	s := parseSubject(m[1])
	if !s.valid || len(strings.Fields(s.text)) < 2 {
		return Claim{}, false
	}
	if u := unitOnlyRe.FindStringSubmatch(m[3]); u != nil {
		return c.build(s.text, "after", readValue(m[2]+" "+m[3]))
	}
	noun, rest := m[3], ""
	if stop := valueStopRe.FindStringIndex(noun); stop != nil {
		noun, rest = noun[:stop[0]], noun[stop[0]:]
	}
	if object := parseSubject(noun); !object.valid || len(strings.Fields(noun)) > 4 {
		return Claim{}, false
	}
	return c.build(s.text+" after "+noun, "count", typedValue{classQuantity, m[2], rest})
}

func placeClaim(c clause) (Claim, bool) {
	for _, at := range placeVerbRe.FindAllStringIndex(c.text, -1) {
		m := placeRe.FindStringSubmatch(c.text[at[0]:])
		s := parseSubject(trailingAdverbRe.ReplaceAllString(c.text[:at[0]], ""))
		if m == nil || !s.valid {
			continue
		}
		v := readValue(m[2])
		if strings.Contains(strings.ToLower(m[1]), "listen") && v.class != classPort {
			if n := bareNumberRe.FindString(m[2]); n != "" {
				v = typedValue{classPort, n, strings.TrimSpace(m[2][len(n):])}
			}
		}
		if attr, ok := classAttr[v.class]; ok {
			return c.build(s.text, attr, v)
		}
	}
	return Claim{}, false
}

func usesClaim(c clause) (Claim, bool) {
	if m := usesAsRe.FindStringSubmatch(c.text); m != nil {
		object := parseObject(m[3])
		if v := readWord(m[2]); object.valid && object.attr && v.class != classNone && v.rest == "" {
			if strings.EqualFold(m[1], "we") {
				return c.build(object.text, "", v)
			}
			if s := parseSubject(m[1]); s.valid {
				return c.build(s.text+" "+object.text, "", v)
			}
		}
	}
	if m := usesAttrRe.FindStringSubmatch(c.text); m != nil {
		s, attr := parseSubject(m[1]), parseSubject(m[2])
		if s.valid && attr.valid && attr.attr {
			v := readValue(m[3])
			if code := codeValueRe.FindString(m[3]); v.class == classNone && code != "" {
				v = typedValue{classWord, cleanValue(code), strings.TrimSpace(m[3][len(code):])}
			}
			if v.class != classNone {
				return c.build(s.text+" "+attr.text, "", v)
			}
		}
	}
	if m := weRunCountRe.FindStringSubmatch(c.text); m != nil {
		if s := parseObject(m[2]); s.valid && strings.HasSuffix(strings.ToLower(s.text), "s") {
			return c.build(s.text, "count", typedValue{class: classQuantity, text: m[1]})
		}
	}
	return Claim{}, false
}

func copulaClaim(c clause) (Claim, bool) {
	m := copulaRe.FindStringSubmatch(c.text)
	if m == nil {
		return Claim{}, false
	}
	return c.bind(parseSubject(m[1]), m[2])
}

func identifierClaim(c clause) (Claim, bool) {
	for _, re := range []*regexp.Regexp{copulaRe, configuredRe} {
		m := re.FindStringSubmatch(c.text)
		if m == nil {
			continue
		}
		s := parseSubject(m[1])
		if !s.valid {
			continue
		}
		words := strings.Fields(s.text)
		if last := words[len(words)-1]; !strings.ContainsAny(last, "._") || singleLetterSegments(strings.ReplaceAll(last, "_", ".")) {
			continue
		}
		v := readValue(m[2])
		if v.class == classNone {
			v = readWord(m[2])
		}
		if v.class != classNone {
			return c.build(s.text, "", v)
		}
	}
	return Claim{}, false
}
