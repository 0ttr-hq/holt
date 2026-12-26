package extract

import (
	"regexp"
	"strings"
)

var capitalizedRe = regexp.MustCompile(`^[A-Z][A-Za-z]+$`)

// DistinctiveTerms returns the lowercased, deduplicated terms of the query
// that make good exact-match probes, in query order: identifier-like tokens
// (a digit, hyphen, underscore, dot, or slash, three or more characters) and
// capitalized words that do not start a sentence and are not common words.
func DistinctiveTerms(query string) []string {
	var out []string
	seen := make(map[string]struct{})
	afterBreak := true
	for _, raw := range strings.Fields(query) {
		initial := afterBreak
		afterBreak = strings.ContainsAny(raw[len(raw)-1:], ".!?")

		tok := strings.Trim(raw, "\"'()[]{},;:!?`")
		tok = strings.TrimRight(tok, ".")
		tok = strings.TrimSuffix(strings.TrimSuffix(tok, "'s"), "’s")
		if tok == "" {
			continue
		}
		var term string
		switch {
		case len(tok) >= 3 && strings.ContainsAny(tok, "0123456789-_./") && hasAlnum(tok) && !singleLetterSegments(tok):
			term = strings.ToLower(tok)
		case capitalizedRe.MatchString(tok) && !initial && !isCommon(tok):
			term = strings.ToLower(tok)
		default:
			continue
		}
		if _, dup := seen[term]; dup {
			continue
		}
		seen[term] = struct{}{}
		out = append(out, term)
	}
	return out
}

func hasAlnum(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return true
		}
	}
	return false
}

// EstimateTokens approximates the token count of a memory as one token per
// four bytes of title and content, never less than one.
func EstimateTokens(title, content string) int {
	return max(1, (len(title)+len(content))/4)
}
