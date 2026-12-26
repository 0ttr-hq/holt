package extract

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type unit struct {
	base  string
	scale float64
}

var units = func() map[string]unit {
	out := make(map[string]unit)
	for _, u := range []struct {
		names string
		unit  unit
	}{
		{"ms msec millisecond milliseconds", unit{"s", 0.001}},
		{"s sec secs second seconds", unit{"s", 1}},
		{"m min mins minute minutes", unit{"s", 60}},
		{"h hr hrs hour hours", unit{"s", 3600}},
		{"d day days", unit{"s", 86400}},
		{"w wk wks week weeks", unit{"s", 604800}},
		{"month months", unit{"month", 1}},
		{"y yr yrs year years", unit{"month", 12}},
		{"b byte bytes", unit{"byte", 1}},
		{"kb kib", unit{"byte", 1 << 10}},
		{"mb mib", unit{"byte", 1 << 20}},
		{"gb gib", unit{"byte", 1 << 30}},
		{"tb tib", unit{"byte", 1 << 40}},
		{"% percent", unit{"%", 1}},
	} {
		for _, name := range strings.Fields(u.names) {
			out[name] = u.unit
		}
	}
	return out
}()

var (
	numberWords = map[string]string{
		"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6",
		"seven": "7", "eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12",
	}
	quantityRe   = regexp.MustCompile(`(?i)^(\d+(?:,\d{3})+|\d+(?:\.\d+)?)(?:(\s*)(%|[a-z]+))?(?:\s+(.*))?$`)
	numberUnitRe = regexp.MustCompile(`(\d+(?:[.\-:/]\d+)*)(?:(\s*)(%|[A-Za-z]+))?`)
	valueLeadRe  = regexp.MustCompile(`^(?:(?:the|every|each|on|at)\s+)+`)
	shortClockRe = regexp.MustCompile(`^\d:\d{2}\b`)
	weekdayRe    = regexp.MustCompile(`\b((?:mon|tues|wednes|thurs|fri|satur|sun)day)s\b`)
	thousandsRe  = regexp.MustCompile(`\b\d{1,3}(?:,\d{3})+\b`)
)

func lookupUnit(space, name string) (unit, bool) {
	if space != "" && len(name) == 1 && name != "%" {
		return unit{}, false
	}
	u, ok := units[strings.ToLower(name)]
	return u, ok
}

func scaled(number string, u unit) (string, bool) {
	n, err := strconv.ParseFloat(strings.ReplaceAll(number, ",", ""), 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatFloat(n*u.scale, 'g', 12, 64) + " " + u.base, true
}

// NormalizeValue returns a comparison key for a claim value: case, spacing,
// quoting, and equivalent units ("60s" and "1 minute") do not matter.
func NormalizeValue(v string) string {
	v = strings.ToLower(strings.Join(strings.Fields(v), " "))
	v = strings.Trim(v, "\"'` ")
	v = valueLeadRe.ReplaceAllString(v, "")
	if strings.Contains(v, ",") && quantityRe.FindStringSubmatch(v) == nil {
		items := strings.Split(v, ",")
		for i, item := range items {
			items[i] = NormalizeValue(item)
		}
		sort.Strings(items)
		return strings.Join(items, ", ")
	}
	v = weekdayRe.ReplaceAllString(v, "$1")
	if first, rest, _ := strings.Cut(v, " "); numberWords[first] != "" {
		v = strings.TrimSpace(numberWords[first] + " " + rest)
	}
	if shortClockRe.MatchString(v) {
		v = "0" + v
	}
	m := quantityRe.FindStringSubmatch(v)
	if m == nil {
		return v
	}
	u, ok := lookupUnit(m[2], m[3])
	if !ok {
		if strings.Contains(m[1], ",") {
			return strings.ReplaceAll(m[1], ",", "") + v[len(m[1]):]
		}
		return v
	}
	key, ok := scaled(m[1], u)
	if !ok {
		return v
	}
	return strings.TrimSpace(key + " " + m[4])
}

type quantity struct {
	number  string
	keys    []string
	hasUnit bool
}

func (q quantity) matches(o quantity) bool {
	if q.number == o.number && (!q.hasUnit || !o.hasUnit) {
		return true
	}
	for _, a := range q.keys {
		for _, b := range o.keys {
			if a == b {
				return true
			}
		}
	}
	return false
}

func quantities(s string) []quantity {
	s = thousandsRe.ReplaceAllStringFunc(s, func(n string) string { return strings.ReplaceAll(n, ",", "") })
	var out []quantity
	for _, m := range numberUnitRe.FindAllStringSubmatch(s, -1) {
		if shortClockRe.MatchString(m[1]) {
			m[1] = "0" + m[1]
		}
		q := quantity{number: m[1], keys: []string{m[1]}}
		if u, ok := lookupUnit(m[2], m[3]); ok {
			if key, ok := scaled(m[1], u); ok {
				q.keys, q.hasUnit = []string{key}, true
				if m[2] == "" && strings.EqualFold(m[3], "m") {
					if size, ok := scaled(m[1], units["mb"]); ok {
						q.keys = append(q.keys, size)
					}
				}
			}
		}
		out = append(out, q)
	}
	return out
}

// ValuesConflict reports whether two values disagree on numbers: each side must
// hold a number, version, port, date, or quantity that the other lacks. Units
// are compared when both sides state one, so "30s" and "30m" disagree while
// "60s" and "1 minute" do not. An "m" right after a number may mean minutes or
// megabytes, and matches either. A pure addition is not a conflict.
func ValuesConflict(existing, incoming string) bool {
	a, b := quantities(existing), quantities(incoming)
	return lacksAny(a, b) && lacksAny(b, a)
}

func lacksAny(from, in []quantity) bool {
	for _, q := range from {
		found := false
		for _, o := range in {
			if q.matches(o) {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}
