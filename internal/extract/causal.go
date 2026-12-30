package extract

import (
	"regexp"
	"strings"
	"unicode"
)

// CausalRef links the text to something it names as a cause, fix, dependency,
// or replacement. Relation is causes, fixed_by, depends_on, supersedes when the
// text replaces the named thing, or superseded_by when it is the other way round.
type CausalRef struct{ Relation, Key string }

const maxCausalWords = 6

var (
	causalRe = regexp.MustCompile(`(?i)\b(caused by|triggered by|due to|because of|fixed by|resolved by|mitigated by|prevented by|depends on|requires|replaces|supersedes|replaced by)\s+`)

	causalRelation = map[string]string{
		"caused by": "causes", "triggered by": "causes", "due to": "causes", "because of": "causes",
		"fixed by": "fixed_by", "resolved by": "fixed_by", "mitigated by": "fixed_by", "prevented by": "fixed_by",
		"depends on": "depends_on", "requires": "depends_on",
		"replaces": "supersedes", "supersedes": "supersedes", "replaced by": "superseded_by",
	}
	causalStop    = toSet("and but or which that so then when while because since until if where whereas causing leading resulting")
	causalArticle = toSet("a an the our its their some this that")
)

// CausalRefs returns the causal references in text in order of appearance,
// deduplicated by relation and key.
func CausalRefs(text string) []CausalRef {
	var out []CausalRef
	seen := make(map[CausalRef]struct{})
	for _, m := range causalRe.FindAllStringSubmatchIndex(text, -1) {
		key := causalKey(text[m[1]:])
		if key == "" {
			continue
		}
		ref := CausalRef{Relation: causalRelation[strings.ToLower(text[m[2]:m[3]])], Key: key}
		if _, dup := seen[ref]; dup {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, ref)
	}
	return out
}

func causalKey(rest string) string {
	var words []string
	for scanned := 0; scanned < 4*maxCausalWords; scanned++ {
		rest = strings.TrimLeftFunc(rest, func(r rune) bool { return r != '\n' && r != '\r' && unicode.IsSpace(r) })
		if rest == "" || rest[0] == '\n' || rest[0] == '\r' {
			break
		}
		end := strings.IndexFunc(rest, unicode.IsSpace)
		if end < 0 {
			end = len(rest)
		}
		w := rest[:end]
		rest = rest[end:]
		last := strings.ContainsAny(w[len(w)-1:], ".,;:!?)")
		w = strings.Trim(w, "\"'`(.,;:!?)")
		if w == "" {
			break
		}
		lw := strings.ToLower(w)
		if _, stop := causalStop[lw]; stop {
			break
		}
		if _, art := causalArticle[lw]; art && len(words) == 0 {
			continue
		}
		words = append(words, lw)
		if last || len(words) == maxCausalWords {
			break
		}
	}
	return strings.Join(words, " ")
}
