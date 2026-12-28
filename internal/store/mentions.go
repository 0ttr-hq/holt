package store

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	handleBodyRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}[A-Za-z0-9_]$`)
	orgRepoPartRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*[A-Za-z0-9]$`)
	asciiLetterRE  = regexp.MustCompile(`[A-Za-z]`)
	allDigitsRE    = regexp.MustCompile(`^[0-9]+$`)
	romanNumeralRE = regexp.MustCompile(`^(?i)M{0,3}(CM|CD|D?C{0,3})(XC|XL|L?X{0,3})(IX|IV|V?I{0,3})$`)
)

var allowedRepoHosts = map[string]bool{
	"github.com":    true,
	"gitlab.com":    true,
	"bitbucket.org": true,
	"codeberg.org":  true,
}

var slashStopwords = map[string]bool{
	"and": true, "or": true, "the": true, "yes": true, "no": true,
	"true": true, "false": true, "on": true, "off": true,
	"in": true, "out": true, "up": true, "down": true, "if": true, "else": true,
	"get": true, "post": true, "put": true, "patch": true, "delete": true,
	"head": true, "options": true, "http": true, "https": true,
	"tcp": true, "udp": true, "utf": true,
	"null": true, "nil": true, "none": true, "all": true, "any": true,
	"both": true, "either": true, "neither": true,
	"before": true, "after": true, "with": true, "without": true,
	"from": true, "into": true, "read": true, "write": true,
	"create": true, "update": true, "start": true, "stop": true,
	"pass": true, "fail": true, "left": true, "right": true,
	"personal": true, "team": true, "text": true, "json": true,
	"xml": true, "html": true, "csv": true, "yaml": true, "yml": true,
	"ttl": true, "expiry": true,
}

var commonFileExts = []string{
	".go", ".py", ".js", ".ts", ".tsx", ".jsx", ".md", ".txt",
	".json", ".yaml", ".yml", ".toml", ".sql", ".db", ".sh", ".env",
	".svg", ".png", ".jpg", ".jpeg", ".gif", ".html", ".css", ".rs",
	".c", ".h", ".cpp", ".java", ".rb", ".php", ".lock", ".log",
	".service", ".mod", ".sum", ".pdf", ".csv", ".xml",
}

var hostTLDSuffixes = []string{
	".com", ".org", ".net", ".io", ".dev", ".ai", ".internal", ".local",
}

var coreStopwords = map[string]bool{
	// Articles, determiners, quantifiers
	"a": true, "an": true, "the": true, "this": true, "that": true,
	"these": true, "those": true, "some": true, "any": true, "all": true,
	"both": true, "each": true, "every": true, "either": true, "neither": true,
	"no": true, "none": true, "other": true, "another": true, "such": true,
	"many": true, "much": true, "more": true, "most": true, "few": true,
	"less": true, "least": true, "several": true,
	// Pronouns
	"i": true, "me": true, "my": true, "myself": true,
	"we": true, "us": true, "our": true, "ours": true, "ourselves": true,
	"you": true, "your": true, "yours": true, "yourself": true,
	"he": true, "him": true, "his": true, "himself": true,
	"she": true, "her": true, "hers": true, "herself": true,
	"it": true, "its": true, "itself": true,
	"they": true, "them": true, "their": true, "theirs": true, "themselves": true,
	"who": true, "whom": true, "whose": true, "which": true, "what": true,
	// Prepositions
	"in": true, "on": true, "at": true, "to": true, "for": true, "of": true,
	"with": true, "by": true, "from": true, "about": true, "against": true,
	"between": true, "into": true, "through": true, "during": true,
	"before": true, "after": true, "above": true, "below": true,
	"up": true, "down": true, "out": true, "off": true, "over": true,
	"under": true, "again": true, "across": true, "around": true,
	"behind": true, "beyond": true, "near": true, "since": true,
	"until": true, "upon": true, "within": true, "without": true,
	"toward": true, "towards": true, "via": true, "per": true, "as": true,
	// Conjunctions
	"and": true, "or": true, "but": true, "nor": true, "yet": true, "so": true,
	"if": true, "else": true, "then": true, "than": true, "because": true,
	"while": true, "when": true, "where": true, "although": true, "though": true,
	"unless": true, "whether": true, "once": true,
	// Auxiliaries and common modals
	"is": true, "am": true, "are": true, "was": true, "were": true,
	"be": true, "been": true, "being": true,
	"have": true, "has": true, "had": true, "having": true,
	"do": true, "does": true, "did": true, "doing": true, "done": true,
	"will": true, "would": true, "shall": true, "should": true,
	"can": true, "could": true, "may": true, "might": true, "must": true,
	// Common adverbs / particles
	"not": true, "now": true, "here": true, "there": true, "just": true,
	"only": true, "also": true, "very": true, "too": true, "still": true,
	"even": true, "well": true, "how": true, "why": true, "however": true,
	"therefore": true, "instead": true, "otherwise": true, "already": true,
	"yes": true, "yeah": true, "okay": true, "ok": true,
	// Days of week
	"monday": true, "tuesday": true, "wednesday": true, "thursday": true,
	"friday": true, "saturday": true, "sunday": true,
	"mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true, "sun": true,
	// Months
	"january": true, "february": true, "march": true, "april": true,
	"june": true, "july": true, "august": true, "september": true,
	"october": true, "november": true, "december": true,
	"jan": true, "feb": true, "mar": true, "apr": true, "jun": true,
	"jul": true, "aug": true, "sep": true, "sept": true, "oct": true, "nov": true, "dec": true,
}

var sentenceStarterStopwords = map[string]bool{
	"deploy": true, "deployment": true, "run": true, "running": true,
	"check": true, "prefer": true, "always": true, "never": true,
	"use": true, "using": true, "used": true,
	"keep": true, "make": true, "take": true, "get": true, "set": true,
	"put": true, "add": true, "remove": true, "delete": true, "drop": true,
	"create": true, "update": true, "updated": true, "build": true,
	"start": true, "stop": true, "restart": true, "enable": true, "disable": true,
	"fix": true, "fixed": true, "test": true, "testing": true, "verify": true,
	"ensure": true, "avoid": true, "allow": true, "ignore": true, "skip": true,
	"retry": true, "wait": true, "call": true, "ping": true, "send": true, "fetch": true,
	"load": true, "save": true, "store": true, "read": true, "write": true,
	"list": true, "search": true, "find": true, "show": true, "see": true,
	"move": true, "moved": true, "copy": true, "sync": true, "push": true, "pull": true,
	"merge": true, "merged": true, "consolidated": true, "commit": true, "ship": true, "release": true,
	"install": true, "configure": true, "configured": true, "config": true,
	"switch": true, "change": true, "changed": true, "replace": true, "replaced": true,
	"review": true, "remember": true, "follow": true, "handle": true, "treat": true,
	"apply": true, "pass": true, "return": true, "returns": true, "select": true,
	"insert": true, "bind": true, "log": true, "track": true, "clean": true,
	"cleanup": true, "clear": true, "reset": true, "refresh": true, "rotate": true,
	"prune": true, "pruned": true, "decay": true, "decayed": true,
	"personal": true, "team": true, "legacy": true, "active": true,
	"expired": true, "initial": true, "migrated": true, "migration": true,
	"memory": true, "memories": true, "detailed": true, "backup": true, "backups": true,
	"checklist": true, "runbook": true, "note": true, "notes": true,
	"summary": true, "warning": true, "important": true, "todo": true, "fixme": true,
	"email": true, "meeting": true, "guide": true, "configurator": true,
	"new": true, "old": true, "open": true, "close": true, "closed": true,
	"high": true, "low": true, "fast": true, "slow": true, "good": true, "bad": true,
	"true": true, "false": true, "null": true, "nil": true, "empty": true,
	"full": true, "short": true, "long": true, "large": true, "small": true,
	"current": true, "previous": true, "next": true, "last": true, "first": true,
	"second": true, "third": true, "local": true, "remote": true, "public": true, "private": true,
	"primary": true, "secondary": true, "default": true, "custom": true, "manual": true,
	"auto": true, "automatic": true, "nightly": true, "daily": true, "weekly": true, "monthly": true,
	"annual": true, "temporary": true, "permanent": true, "valid": true, "invalid": true,
	"recent": true, "stale": true, "fresh": true, "original": true, "revised": true,
	"expanded": true, "final": true, "draft": true, "shared": true, "common": true,
	"general": true, "standard": true, "simple": true, "complex": true, "lightweight": true,
	"hybrid": true, "passive": true, "static": true, "dynamic": true, "async": true,
	"concurrent": true, "parallel": true, "serial": true, "single": true, "double": true, "multiple": true,
	"production": true, "staging": true, "development": true, "testing-env": true,
	"backend": true, "frontend": true, "server": true, "client": true, "service": true,
	"services": true, "system": true, "systems": true, "database": true, "storage": true,
	"cache": true, "queue": true, "worker": true, "workers": true, "gateway": true,
	"endpoint": true, "endpoints": true, "request": true, "requests": true,
	"response": true, "responses": true, "error": true, "errors": true,
	"issue": true, "issues": true, "status": true, "report": true, "metrics": true,
	"analytics": true, "audit": true, "debug": true, "info": true, "warn": true,
	"example": true, "examples": true, "usage": true, "overview": true, "details": true,
	"detail": true, "reference": true, "policy": true, "settings": true, "setting": true,
	"setup": true, "options": true, "option": true, "feature": true, "features": true,
	"section": true, "chapter": true, "step": true, "steps": true, "phase": true,
	"task": true, "tasks": true, "plan": true, "roadmap": true, "decision": true,
	"decisions": true, "context": true, "background": true, "result": true, "results": true,
	"output": true, "input": true, "data": true, "file": true, "files": true,
	"path": true, "mode": true, "type": true, "name": true, "title": true, "content": true,
	"tag": true, "tags": true, "scope": true, "bucket": true, "query": true, "queries": true,
	"index": true, "searcher": true, "ranking": true, "score": true, "scores": true,
	"token": true, "tokens": true, "session": true, "sessions": true, "access": true,
	"count": true, "limit": true, "offset": true, "version": true, "format": true,
	"schema": true, "table": true, "column": true, "row": true, "rows": true,
	"snapshot": true, "checkpoint": true, "webhook": true, "webhooks": true,
	"timeout": true, "interval": true, "threshold": true, "schedule": true,
	"north": true, "south": true, "east": true, "west": true,
	"red": true, "blue": true, "black": true, "white": true, "green": true,
	"golden": true, "big": true, "great": true, "grand": true,
	"central": true, "national": true, "united": true, "royal": true,
	"pacific": true, "atlantic": true, "saint": true, "mount": true, "fort": true,
	"port": true, "lake": true, "project": true, "action": true, "header": true,
	"fallback": true, "shortcut": true, "shortcuts": true, "invoice": true,
	"billing": true, "revenue": true, "budget": true, "language": true,
	"phonics": true, "pronunciation": true, "speech": true, "tone": true, "tones": true,
	"practice": true, "please": true, "thanks": true, "thank": true, "hello": true,
	"hi": true, "hey": true, "today": true, "tomorrow": true, "yesterday": true,
	"operational": true, "separate": true, "distinct": true, "unrelated": true,
	"permanent-note": true, "entry": true, "item": true, "items": true, "record": true,
	"records": true, "value": true, "values": true, "field": true, "fields": true,
	"key": true, "keys": true, "host": true, "hosts": true, "cluster": true,
	"container": true, "containers": true, "network": true, "security": true,
	"auth": true, "login": true, "logout": true, "password": true, "secret": true,
	"branch": true, "branches": true, "tag-filter": true, "code": true, "docs": true,
	"doc": true, "documentation": true, "readme": true, "license": true,
	"keep-alive": true, "health": true, "alert": true, "alerts": true, "maintenance": true,
	"window": true, "support": true, "supports": true, "based": true, "using-old": true,
	"overall": true, "total": true, "average": true, "minimum": true, "maximum": true,
	"zero": true, "one": true, "two": true, "three": true, "four": true, "five": true,
}

var multiWordPrefixAllowed = map[string]bool{
	"new": true, "old": true, "north": true, "south": true, "east": true, "west": true,
	"open": true, "red": true, "blue": true, "black": true, "white": true, "green": true,
	"golden": true, "big": true, "great": true, "grand": true, "central": true,
	"national": true, "united": true, "royal": true, "pacific": true, "atlantic": true,
	"saint": true, "mount": true, "fort": true, "port": true, "lake": true,
	"project": true, "team": true,
}

var multiWordSuffixAllowed = map[string]bool{
	"services": true, "service": true, "systems": true, "system": true,
	"cloud": true, "labs": true, "lab": true, "corp": true, "inc": true,
	"llc": true, "ltd": true, "co": true, "group": true, "studio": true,
	"code": true, "server": true, "platform": true, "engine": true,
	"network": true, "foundation": true, "institute": true, "university": true,
	"college": true, "bank": true, "city": true, "county": true, "state": true,
	"island": true, "bay": true, "valley": true, "park": true, "street": true,
	"avenue": true, "road": true, "bridge": true, "tower": true,
	"center": true, "centre": true, "hub": true, "hq": true,
	"ai": true, "db": true, "os": true, "sdk": true,
}

var allCapsStopwords = map[string]bool{
	"WAL": true, "TTL": true, "UTC": true, "JSON": true, "HTTP": true, "HTTPS": true,
	"SQL": true, "API": true, "CLI": true, "URL": true, "URI": true,
	"TODO": true, "FIXME": true, "NOTE": true, "WARN": true, "INFO": true, "DEBUG": true, "ERROR": true,
	"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true,
	"NULL": true, "NIL": true, "TRUE": true, "FALSE": true,
	"AND": true, "NOT": true, "FOR": true, "WITH": true, "FROM": true, "INTO": true,
	"WHERE": true, "SELECT": true, "INSERT": true, "UPDATE": true, "CREATE": true,
	"DROP": true, "ALTER": true, "TABLE": true, "INDEX": true, "ORDER": true, "LIMIT": true,
	"GROUP": true, "JOIN": true, "ASC": true, "DESC": true,
	"MCP": true, "RRF": true, "RPC": true, "SSH": true, "TLS": true, "SSL": true,
	"DNS": true, "ENV": true, "CRUD": true, "REST": true, "GRPC": true, "EOF": true,
	"ISO": true, "RFC": true, "UUID": true, "CPU": true, "GPU": true, "RAM": true, "SSD": true,
	"HDD": true, "TCP": true, "UDP": true, "HTML": true, "CSS": true, "XML": true,
	"CSV": true, "YAML": true, "YML": true, "SVG": true, "PNG": true, "JPG": true,
	"PDF": true, "UTF": true, "ASCII": true, "CORS": true, "CSRF": true, "JWT": true,
	"OAUTH": true, "RBAC": true, "ACID": true, "FIFO": true, "LIFO": true, "LRU": true,
	"CGO": true, "ANN": true, "HNSW": true, "LOC": true, "SOTA": true, "LLM": true,
	"LLMS": true, "CLA": true, "MIT": true, "BSD": true, "FTS": true, "FTS5": true,
	"BM25": true, "YES": true, "OFF": true, "OUT": true, "ALL": true, "ANY": true,
	"NEW": true, "OLD": true, "MAX": true, "MIN": true, "AVG": true, "SUM": true,
	"STD": true, "DEV": true, "PROD": true, "TST": true, "MSG": true, "REQ": true,
	"RES": true, "CFG": true, "TMP": true, "BIN": true, "DIR": true, "PID": true,
	"ACK": true, "NACK": true, "EOF1": true, "README": true, "LICENSE": true,
	"HOLT": false, // explicitly keep brand names like Holt/HOLT
}

// ExtractMentions deterministically extracts lightweight deduplicated entity
// mentions (proper nouns, @handles, org/repo identifiers, and capitalized
// multi-word names) from one or more texts. Returns nil when none are found.
func ExtractMentions(texts ...string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" {
			return
		}
		key := strings.ToLower(m)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, m)
	}

	for _, text := range texts {
		if text == "" {
			continue
		}
		lines := strings.Split(text, "\n")
		for _, line := range lines {
			extractMentionsFromLine(line, add)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractMentionsFromLine(line string, add func(string)) {
	tokens := strings.Fields(line)
	if len(tokens) == 0 {
		return
	}

	var (
		phrase      []string
		hasCoreWord bool
	)
	flushPhrase := func() {
		if hasCoreWord && len(phrase) > 0 {
			add(strings.Join(phrase, " "))
		}
		phrase = phrase[:0]
		hasCoreWord = false
	}

	for _, rawTok := range tokens {
		lead, body, trail := splitOuterPunct(rawTok)
		if body == "" {
			flushPhrase()
			continue
		}

		// Leading punctuation breaks any previous phrase.
		if lead != "" {
			flushPhrase()
		}

		// Check URLs before generic slash/handle parsing.
		if strings.HasPrefix(body, "http://") || strings.HasPrefix(body, "https://") {
			flushPhrase()
			if repo := extractRepoFromURL(body); repo != "" {
				add(repo)
			}
			continue
		}

		// Strip trailing possessive 's / ’s and note whether it terminates a clause/phrase.
		stripped, hadPossessive := stripPossessive(body)

		// Check @handles: must start with '@' (so emails like alice@acme.com are ignored).
		if strings.HasPrefix(stripped, "@") {
			flushPhrase()
			handleBody := stripped[1:]
			// Ensure no second '@' or trailing punctuation slipped through.
			if isValidHandleBody(handleBody) {
				add("@" + handleBody)
			}
			continue
		}

		// Skip emails or tokens with '@' inside.
		if strings.Contains(stripped, "@") {
			flushPhrase()
			continue
		}

		// Check org/repo identifiers.
		if strings.Contains(stripped, "/") {
			flushPhrase()
			if strings.Count(stripped, "/") == 1 && !strings.ContainsAny(stripped, ":=\\") {
				parts := strings.SplitN(stripped, "/", 2)
				if isValidOrgRepo(parts[0], parts[1]) {
					add(parts[0] + "/" + parts[1])
				}
			}
			continue
		}

		// Skip tokens containing URL/code separators.
		if strings.ContainsAny(stripped, ":=\\") {
			flushPhrase()
			continue
		}

		// Evaluate as proper noun / multi-word name component.
		if isCapitalizedWordToken(stripped) {
			lower := strings.ToLower(stripped)

			if coreStopwords[lower] {
				flushPhrase()
			} else if len(phrase) > 0 && hasCoreWord && multiWordSuffixAllowed[lower] {
				phrase = append(phrase, stripped)
			} else if isCoreEntityWord(stripped, lower) {
				phrase = append(phrase, stripped)
				hasCoreWord = true
			} else if multiWordPrefixAllowed[lower] {
				// Start a candidate prefix only if no phrase is active, or replace an unmatched prefix.
				if !hasCoreWord {
					phrase = append(phrase[:0], stripped)
					hasCoreWord = false
				} else {
					flushPhrase()
					phrase = append(phrase[:0], stripped)
					hasCoreWord = false
				}
			} else {
				flushPhrase()
			}
		} else {
			flushPhrase()
		}

		if hadPossessive || trail != "" {
			flushPhrase()
		}
	}

	flushPhrase()
}

func splitOuterPunct(tok string) (lead, body, trail string) {
	start := 0
	for start < len(tok) {
		r, size := utf8.DecodeRuneInString(tok[start:])
		if r == '@' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			break
		}
		start += size
	}
	end := len(tok)
	for end > start {
		r, size := utf8.DecodeLastRuneInString(tok[start:end])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			break
		}
		end -= size
	}
	return tok[:start], tok[start:end], tok[end:]
}

func stripPossessive(s string) (string, bool) {
	if strings.HasSuffix(s, "'s") || strings.HasSuffix(s, "\u2019s") {
		if strings.HasSuffix(s, "'s") {
			return s[:len(s)-2], true
		}
		return s[:len(s)-len("\u2019s")], true
	}
	return s, false
}

func isValidHandleBody(body string) bool {
	if len(body) < 2 {
		return false
	}
	if strings.Contains(body, "..") {
		return false
	}
	if allDigitsRE.MatchString(body) {
		return false
	}
	return handleBodyRE.MatchString(body)
}

func extractRepoFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !allowedRepoHosts[host] {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 2 {
		return ""
	}
	org := segs[0]
	repo := strings.TrimSuffix(segs[1], ".git")
	if !isValidOrgRepo(org, repo) {
		return ""
	}
	return org + "/" + repo
}

func isValidOrgRepo(org, repo string) bool {
	if len(org) < 2 || len(repo) < 2 {
		return false
	}
	if !orgRepoPartRE.MatchString(org) || !orgRepoPartRE.MatchString(repo) {
		return false
	}
	if !asciiLetterRE.MatchString(org) || !asciiLetterRE.MatchString(repo) {
		return false
	}
	if strings.Contains(org, "..") || strings.Contains(repo, "..") {
		return false
	}
	orgLower := strings.ToLower(org)
	repoLower := strings.ToLower(repo)
	if slashStopwords[orgLower] || slashStopwords[repoLower] {
		return false
	}
	for _, ext := range commonFileExts {
		if strings.HasSuffix(repoLower, ext) {
			return false
		}
	}
	for _, tld := range hostTLDSuffixes {
		if strings.HasSuffix(orgLower, tld) {
			return false
		}
	}
	return true
}

func isCapitalizedWordToken(s string) bool {
	runes := []rune(s)
	if len(runes) < 2 {
		return false
	}
	if !unicode.IsUpper(runes[0]) {
		return false
	}
	for i, r := range runes {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			continue
		case r == '-' || r == '\'' || r == '\u2019':
			if i == 0 || i == len(runes)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isCoreEntityWord(word, lower string) bool {
	if coreStopwords[lower] || sentenceStarterStopwords[lower] {
		return false
	}

	hasLower := false
	letterCount := 0
	for _, r := range word {
		if unicode.IsLetter(r) {
			letterCount++
			if unicode.IsLower(r) {
				hasLower = true
			}
		}
	}
	if hasLower {
		return true
	}

	// All-caps entity: require length >= 3, at least 2 letters, not a stopword, not a Roman numeral.
	if utf8.RuneCountInString(word) < 3 || letterCount < 2 {
		return false
	}
	if allCapsStopwords[strings.ToUpper(word)] {
		return false
	}
	if romanNumeralRE.MatchString(word) {
		return false
	}
	return true
}

func encodeMentions(mentions []string) (string, error) {
	if len(mentions) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(mentions)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func decodeMentions(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var mentions []string
	if err := json.Unmarshal([]byte(trimmed), &mentions); err != nil || len(mentions) == 0 {
		return nil
	}
	return mentions
}
