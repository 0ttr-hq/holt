package extract

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Entity is a named thing found in text. Name is lowercased.
type Entity struct{ Name, Kind string }

const pathSeg = `[A-Za-z0-9_.@+-]+`

var (
	ipRe       = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	pathRe     = regexp.MustCompile(`(?:^|[\s"'(=:,\x60\[])((?:(?:~|\.{1,2})?(?:/` + pathSeg + `){2,}|` + pathSeg + `(?:/` + pathSeg + `){2,}))`)
	repoRe     = regexp.MustCompile(`(?:^|[\s"'(=,\x60\[])([A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*)`)
	dottedRe   = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*)+\b`)
	snakeRe    = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+\b`)
	slugRe     = regexp.MustCompile(`\b[A-Za-z0-9]+(?:-[A-Za-z0-9]+){2,}\b`)
	properWord = regexp.MustCompile(`\b[A-Z][a-z][A-Za-z0-9]*\b`)
	hasLetter  = regexp.MustCompile(`[A-Za-z]`)
	allDigits  = regexp.MustCompile(`^[0-9]+$`)
)

// Entities returns the deduplicated entities in text and tags, sorted by Name.
// When one name matches several kinds, the first of ip, path, repo,
// identifier, slug, name, tag wins.
func Entities(text string, tags []string) []Entity {
	seen := make(map[string]string)
	add := func(name, kind string) {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return
		}
		if _, ok := seen[name]; !ok {
			seen[name] = kind
		}
	}

	work := []byte(text)
	mask := func(start, end int) {
		for i := start; i < end; i++ {
			work[i] = '_'
		}
	}
	for _, m := range ipRe.FindAllStringIndex(text, -1) {
		if validIP(text[m[0]:m[1]]) {
			add(text[m[0]:m[1]], "ip")
			mask(m[0], m[1])
		}
	}

	for _, m := range pathRe.FindAllSubmatchIndex(work, -1) {
		s, e := m[2], m[3]
		for e > s && strings.ContainsRune(".-+@", rune(work[e-1])) {
			e--
		}
		add(string(work[s:e]), "path")
		mask(s, e)
	}

	for _, m := range repoRe.FindAllSubmatchIndex(work, -1) {
		s, e := m[2], m[3]
		for e > s && strings.ContainsRune(".-", rune(work[e-1])) {
			e--
		}
		if e < len(work) && work[e] == '/' {
			continue
		}
		owner, repo, _ := strings.Cut(string(work[s:e]), "/")
		if !validRepo(owner, repo) {
			continue
		}
		add(string(work[s:e]), "repo")
		mask(s, e)
	}

	for _, re := range []*regexp.Regexp{dottedRe, snakeRe} {
		for _, m := range re.FindAllIndex(work, -1) {
			tok := strings.TrimRight(string(work[m[0]:m[1]]), "-")
			if re == dottedRe && singleLetterSegments(tok) {
				continue
			}
			add(tok, "identifier")
			mask(m[0], m[1])
		}
	}

	for _, m := range slugRe.FindAllIndex(work, -1) {
		tok := string(work[m[0]:m[1]])
		if !hasLetter.MatchString(tok) {
			continue
		}
		add(tok, "slug")
		mask(m[0], m[1])
	}

	for _, name := range properNames(string(work)) {
		add(name, "name")
	}

	for _, tag := range tags {
		add(tag, "tag")
	}

	out := make([]Entity, 0, len(seen))
	for name, kind := range seen {
		out = append(out, Entity{Name: name, Kind: kind})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func validIP(s string) bool {
	host, port, hasPort := strings.Cut(s, ":")
	for _, part := range strings.Split(host, ".") {
		n, err := strconv.Atoi(part)
		if err != nil || n > 255 {
			return false
		}
	}
	if hasPort {
		n, err := strconv.Atoi(port)
		if err != nil || n > 65535 {
			return false
		}
	}
	return true
}

func validRepo(owner, repo string) bool {
	if owner == "" || repo == "" || allDigits.MatchString(owner) || allDigits.MatchString(repo) {
		return false
	}
	return !isCommon(owner) && !isCommon(repo)
}

func singleLetterSegments(tok string) bool {
	for _, seg := range strings.Split(tok, ".") {
		if len(seg) > 1 {
			return false
		}
	}
	return true
}

func properNames(text string) []string {
	words := properWord.FindAllStringIndex(text, -1)
	var names []string
	for i := 0; i < len(words); {
		run := []int{i}
		j := i + 1
		for j < len(words) && words[j][0]-words[j-1][1] == 1 && text[words[j-1][1]] == ' ' {
			run = append(run, j)
			j++
		}
		i = j

		var kept []string
		for n, idx := range run {
			w := text[words[idx][0]:words[idx][1]]
			if isCommon(w) || (n == 0 && sentenceInitial(text, words[idx][0])) {
				names = flushName(names, kept)
				kept = nil
				continue
			}
			kept = append(kept, w)
			if len(kept) == 2 {
				names = flushName(names, kept)
				kept = nil
			}
		}
		names = flushName(names, kept)
	}
	return names
}

func flushName(names, words []string) []string {
	if len(words) == 0 {
		return names
	}
	return append(names, strings.Join(words, " "))
}
