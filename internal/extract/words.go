// Package extract holds pure text-analysis helpers: entities, claims, causal
// references, salience, query intent, temporal windows, and value comparison.
package extract

import "strings"

var commonWords = toSet(`the this that these those there then than when where what which who whom whose why how and but or nor if it its he she we they you i a an in on at for with from to of by as is are was were be been being not no yes also however note see after before since because while during today yesterday tomorrow please some all any each every other another both once still now just only our my your their his her here so thus therefore instead otherwise according ok todo warning important do does did can could should would will shall may might must have has had get got let tell show list find give explain describe summarize summary monday tuesday wednesday thursday friday saturday sunday january february march april june july august september october november december`)

func toSet(words string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, w := range strings.Fields(words) {
		set[w] = struct{}{}
	}
	return set
}

func isCommon(word string) bool {
	_, ok := commonWords[strings.ToLower(word)]
	return ok
}

func sentenceInitial(text string, pos int) bool {
	i := pos
	for i > 0 {
		switch text[i-1] {
		case ' ', '\t', '"', '\'', '(', '[', '*', '#', '>', '-':
			i--
			continue
		}
		break
	}
	if i == 0 {
		return true
	}
	switch text[i-1] {
	case '\n', '\r', '.', '!', '?':
		return true
	}
	return false
}
