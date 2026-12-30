package extract

import (
	"regexp"
	"strings"
)

var (
	salienceRe = regexp.MustCompile(`(?i)\b(?:never|must not|do not|forbidden|prohibited|critical|warning|always|stop)\b|\bdon['’]t\b`)
	frictionRe = regexp.MustCompile(`(?i)\b(?:avoid|forbid|never|must not|annoy|frustrat|hate|dangerous|broken|prohibit)`)
	causalQRe  = regexp.MustCompile(`(?i)\b(?:why|root cause|caused|because|trace|how was (?:it|this|that) fixed|how do we fix|prevent)`)

	salientTags = toSet("critical safety policy preference")
)

const (
	salienceMarkerWeight = 0.2
	salienceTagWeight    = 0.3
)

// Salience scores how strongly text states a rule, prohibition, or warning,
// from 0 to 1. Prohibition and urgency markers and tags such as critical,
// safety, policy, and preference each add to the score, which saturates at 1.
func Salience(text string, tags []string) float64 {
	score := salienceMarkerWeight * float64(len(salienceRe.FindAllStringIndex(text, -1)))
	for _, tag := range tags {
		if _, ok := salientTags[strings.ToLower(strings.TrimSpace(tag))]; ok {
			score += salienceTagWeight
		}
	}
	if score > 1 {
		return 1
	}
	return score
}

// HasFrictionIntent reports whether the query asks about things to avoid,
// prohibitions, or pain points.
func HasFrictionIntent(query string) bool {
	return frictionRe.MatchString(query)
}

// HasCausalIntent reports whether the query asks why something happened or
// how it was fixed or prevented.
func HasCausalIntent(query string) bool {
	return causalQRe.MatchString(query)
}
