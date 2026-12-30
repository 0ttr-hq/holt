package extract

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	numericAttrs = toSet(`port timeout ttl limit threshold retention interval size count capacity quota concurrency
		replicas depth length width weight version budget price cost rate ratio percentage delay backoff retries attempts
		window duration period deadline date time day schedule cadence frequency memory`)
	wordAttrs = toSet(`host url address path directory region zone level mode branch prefix suffix format timezone
		currency language backend provider engine driver protocol runtime owner lead maintainer contact approver manager
		admin coordinator oncall primary secondary name namespace channel profile tier strategy policy
		window deadline date time day schedule cadence frequency version`)
	roleWords = toSet("owner lead maintainer contact approver manager admin coordinator oncall primary secondary")

	genericWords = toSet(`a an the of for in on at to and or by with after is
		default max maximum min minimum current new old total main global base initial final overall average soft hard
		api app application service server client system database cache queue job task worker process thread pool
		connection request response retry session user key token log file config configuration setting option env environment
		variable param parameter arg self this cfg opt value data storage network web http https tcp udp tls ssl dns sql
		build test deploy deployment release rollout backup update upgrade change migration maintenance poll batch grace
		conn connect read write idle open acquire buffer chunk page heap cpu disk ram gc lock health check root
		repository project team meeting call sync review note status state type kind id number item entry record result
		staging production development qa sandbox canary preview
		ms sec second minute hour week month year byte kb mb gb`)

	environments = toSet("staging production development qa sandbox canary preview")

	tokenAliases = map[string]string{
		"prod": "production", "stg": "staging", "dev": "development",
		"db": "database", "hostname": "host", "repo": "repository",
	}
	articles   = toSet("the a an our")
	keepPlural = toSet("https kubernetes postgres redis news series species")
)

func inSet(set map[string]struct{}, word string) bool {
	_, ok := set[word]
	return ok
}

func singular(w string) string {
	if len(w) <= 3 || !strings.HasSuffix(w, "s") || inSet(keepPlural, w) {
		return w
	}
	if r, _ := utf8.DecodeLastRuneInString(w[:len(w)-1]); !unicode.IsLetter(r) {
		return w
	}
	for _, end := range []string{"ss", "us", "is", "as", "os"} {
		if strings.HasSuffix(w, end) {
			return w
		}
	}
	if strings.HasSuffix(w, "ies") && len(w) > 4 {
		return w[:len(w)-3] + "y"
	}
	return w[:len(w)-1]
}

func trimToken(t string) string {
	for {
		next := strings.TrimSuffix(strings.TrimSuffix(strings.Trim(t, "\"'()[]*,;:!?"), "'s"), "'")
		if next == t {
			return t
		}
		t = next
	}
}

func slotTokens(s string) []string {
	s = strings.ReplaceAll(strings.ToLower(s), "’", "'")
	var out []string
	dropped := ""
	for _, t := range strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("._-:/", r) }) {
		t = trimToken(t)
		if alias, ok := tokenAliases[t]; ok {
			t = alias
		}
		switch {
		case t == "" || inSet(articles, t):
			dropped = t
		case (t == "call" || t == "calls") && len(out) > 0 && out[len(out)-1] == "on":
			out[len(out)-1] = "oncall"
		default:
			out = append(out, t)
		}
	}
	if len(out) == 0 && dropped != "" {
		out = []string{dropped}
	}
	return out
}

func normalToken(t string) string {
	one := singular(t)
	if alias, ok := tokenAliases[one]; ok {
		return alias
	}
	if inSet(articles, one) {
		return t
	}
	return one
}

// CanonicalSlot rewrites a slot so that different spellings of the same subject
// and attribute compare equal. Environment names come first and a dot separates
// the attribute. Applying it twice changes nothing.
func CanonicalSlot(s string) string {
	var envs, rest []string
	for _, t := range slotTokens(s) {
		env := normalToken(t)
		switch {
		case !inSet(environments, env):
			rest = append(rest, t)
		case !contains(envs, env):
			envs = append(envs, env)
		}
	}
	tokens := append(envs, rest...)
	if len(tokens) == 0 {
		return ""
	}
	last := len(tokens) - 1
	for i := range tokens[:last] {
		tokens[i] = normalToken(tokens[i])
	}
	if last == 0 {
		return tokens[0]
	}
	return strings.Join(tokens[:last], " ") + "." + tokens[last]
}

// HasSubject reports whether a slot names what its attribute belongs to. Slots
// built only from generic words, such as "status" or "retry limit", do not.
func HasSubject(slot string) bool {
	tokens := slotTokens(slot)
	if len(tokens) < 2 {
		return false
	}
	for _, t := range tokens {
		one := singular(t)
		if isAttr(t) || isAttr(one) || inSet(genericWords, one) || strings.Trim(t, "0123456789") == "" {
			continue
		}
		return true
	}
	return false
}

// SlotTerms returns the normalized words of a slot or of free text.
func SlotTerms(s string) []string {
	tokens := slotTokens(s)
	for i := range tokens {
		tokens[i] = normalToken(tokens[i])
	}
	return tokens
}

func isAttr(t string) bool { return inSet(numericAttrs, t) || inSet(wordAttrs, t) }

func slotEnvironments(s string) []string {
	var out []string
	for _, t := range slotTokens(s) {
		if env := normalToken(t); inSet(environments, env) && !contains(out, env) {
			out = append(out, env)
		}
	}
	return out
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
