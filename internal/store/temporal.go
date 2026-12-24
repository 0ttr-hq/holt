package store

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	isoDateRE      = regexp.MustCompile(`\b(\d{4})-(\d{2})-(\d{2})\b`)
	isoYearMonthRE = regexp.MustCompile(`\b(\d{4})-(\d{2})\b`)
	inYearRE       = regexp.MustCompile(`(?i)\bin\s+(19\d{2}|20\d{2}|21\d{2})\b`)

	relYesterdayRE  = regexp.MustCompile(`(?i)\byesterday\b`)
	relLastWeekRE   = regexp.MustCompile(`(?i)\blast\s+week\b`)
	relLastMonthRE  = regexp.MustCompile(`(?i)\blast\s+month\b`)
	relLastYearRE   = regexp.MustCompile(`(?i)\blast\s+year\b`)
	relLastSpringRE = regexp.MustCompile(`(?i)\blast\s+spring\b`)
	relLastSummerRE = regexp.MustCompile(`(?i)\blast\s+summer\b`)
	relLastFallRE   = regexp.MustCompile(`(?i)\blast\s+(?:fall|autumn)\b`)
	relLastWinterRE = regexp.MustCompile(`(?i)\blast\s+winter\b`)
)

// NormalizeTimestamp parses an RFC3339, RFC3339Nano, or YYYY-MM-DD date string
// and returns a normalized RFC3339 UTC timestamp string. When endOfDay is true,
// YYYY-MM-DD dates normalize to 23:59:59Z; otherwise they normalize to 00:00:00Z.
func NormalizeTimestamp(raw string, endOfDay bool) (time.Time, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, "", nil
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		u := t.UTC()
		return u, u.Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		u := t.UTC()
		return u, u.Format(time.RFC3339), nil
	}
	if t, err := time.Parse("2006-01-02", trimmed); err == nil {
		u := t.UTC()
		if endOfDay {
			u = time.Date(u.Year(), u.Month(), u.Day(), 23, 59, 59, 0, time.UTC)
		}
		return u, u.Format(time.RFC3339), nil
	}
	return time.Time{}, "", validationErr("timestamp must be RFC3339 or YYYY-MM-DD")
}

// ParseTemporalWindow extracts an implicit UTC time window [start, end] from a
// natural-language or ISO-dated search query relative to now.
func ParseTemporalWindow(query string, now time.Time) (start, end time.Time, ok bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return time.Time{}, time.Time{}, false
	}
	ref := now.UTC()

	// 1. Exact ISO date: YYYY-MM-DD
	if m := isoDateRE.FindStringSubmatch(q); len(m) == 4 {
		if t, err := time.Parse("2006-01-02", m[0]); err == nil {
			s := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			e := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 0, time.UTC)
			return s, e, true
		}
	}

	// 2. ISO year-month: YYYY-MM
	if m := isoYearMonthRE.FindStringSubmatch(q); len(m) == 3 {
		year, errY := strconv.Atoi(m[1])
		month, errM := strconv.Atoi(m[2])
		if errY == nil && errM == nil && month >= 1 && month <= 12 {
			s := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
			e := s.AddDate(0, 1, 0).Add(-time.Second)
			return s, e, true
		}
	}

	// 3. Explicit year phrase: "in YYYY"
	if m := inYearRE.FindStringSubmatch(q); len(m) == 2 {
		if year, err := strconv.Atoi(m[1]); err == nil {
			s := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
			e := time.Date(year, time.December, 31, 23, 59, 59, 0, time.UTC)
			return s, e, true
		}
	}

	// 4. Relative phrases
	if relYesterdayRE.MatchString(q) {
		y := ref.AddDate(0, 0, -1)
		s := time.Date(y.Year(), y.Month(), y.Day(), 0, 0, 0, 0, time.UTC)
		e := time.Date(y.Year(), y.Month(), y.Day(), 23, 59, 59, 0, time.UTC)
		return s, e, true
	}

	if relLastWeekRE.MatchString(q) {
		w := ref.AddDate(0, 0, -7)
		s := time.Date(w.Year(), w.Month(), w.Day(), 0, 0, 0, 0, time.UTC)
		e := time.Date(ref.Year(), ref.Month(), ref.Day(), 23, 59, 59, 0, time.UTC)
		return s, e, true
	}

	if relLastMonthRE.MatchString(q) {
		firstThisMonth := time.Date(ref.Year(), ref.Month(), 1, 0, 0, 0, 0, time.UTC)
		s := firstThisMonth.AddDate(0, -1, 0)
		e := firstThisMonth.Add(-time.Second)
		return s, e, true
	}

	if relLastYearRE.MatchString(q) {
		year := ref.Year() - 1
		s := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
		e := time.Date(year, time.December, 31, 23, 59, 59, 0, time.UTC)
		return s, e, true
	}

	if relLastSpringRE.MatchString(q) {
		s, e := lastCompletedSeason(ref, time.March, time.May)
		return s, e, true
	}
	if relLastSummerRE.MatchString(q) {
		s, e := lastCompletedSeason(ref, time.June, time.August)
		return s, e, true
	}
	if relLastFallRE.MatchString(q) {
		s, e := lastCompletedSeason(ref, time.September, time.November)
		return s, e, true
	}
	if relLastWinterRE.MatchString(q) {
		s, e := lastCompletedWinter(ref)
		return s, e, true
	}

	return time.Time{}, time.Time{}, false
}

// lastCompletedSeason returns the most recent [startMonth 1, endMonth last-day]
// season window whose end date is strictly before ref.
func lastCompletedSeason(ref time.Time, startMonth, endMonth time.Month) (time.Time, time.Time) {
	year := ref.Year()
	s := time.Date(year, startMonth, 1, 0, 0, 0, 0, time.UTC)
	e := time.Date(year, endMonth+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	if !e.Before(ref) {
		year--
		s = time.Date(year, startMonth, 1, 0, 0, 0, 0, time.UTC)
		e = time.Date(year, endMonth+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	}
	return s, e
}

// lastCompletedWinter returns the most recent [Dec 1 (Y-1), Feb last-day (Y)]
// winter window whose end date is strictly before ref.
func lastCompletedWinter(ref time.Time) (time.Time, time.Time) {
	endYear := ref.Year()
	s := time.Date(endYear-1, time.December, 1, 0, 0, 0, 0, time.UTC)
	e := time.Date(endYear, time.March, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	if !e.Before(ref) {
		endYear--
		s = time.Date(endYear-1, time.December, 1, 0, 0, 0, 0, time.UTC)
		e = time.Date(endYear, time.March, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	}
	return s, e
}

type temporalWindow struct {
	start    time.Time
	end      time.Time
	hasStart bool
	hasEnd   bool
}

func resolveTemporalWindow(query, afterRaw, beforeRaw string, now time.Time) (temporalWindow, error) {
	var w temporalWindow

	if pStart, pEnd, ok := ParseTemporalWindow(query, now); ok {
		w.start = pStart
		w.end = pEnd
		w.hasStart = true
		w.hasEnd = true
	}

	var (
		afterTime  time.Time
		beforeTime time.Time
		hasAfter   bool
		hasBefore  bool
	)
	if strings.TrimSpace(afterRaw) != "" {
		t, _, err := NormalizeTimestamp(afterRaw, false)
		if err != nil {
			return temporalWindow{}, validationErr("after must be RFC3339 or YYYY-MM-DD")
		}
		afterTime = t
		hasAfter = true
	}
	if strings.TrimSpace(beforeRaw) != "" {
		t, _, err := NormalizeTimestamp(beforeRaw, true)
		if err != nil {
			return temporalWindow{}, validationErr("before must be RFC3339 or YYYY-MM-DD")
		}
		beforeTime = t
		hasBefore = true
	}
	if hasAfter && hasBefore && beforeTime.Before(afterTime) {
		return temporalWindow{}, validationErr("before must not be earlier than after")
	}

	if hasAfter && hasBefore {
		// Explicit pair overrides any parsed window.
		w.start = afterTime
		w.end = beforeTime
		w.hasStart = true
		w.hasEnd = true
		return w, nil
	}
	if hasAfter {
		w.start = afterTime
		w.hasStart = true
		if w.hasEnd && w.end.Before(w.start) {
			w.hasEnd = false
			w.end = time.Time{}
		}
	}
	if hasBefore {
		w.end = beforeTime
		w.hasEnd = true
		if w.hasStart && w.start.After(w.end) {
			w.hasStart = false
			w.start = time.Time{}
		}
	}

	return w, nil
}

func (w temporalWindow) active() bool {
	return w.hasStart || w.hasEnd
}

// temporalCloseness scores an in-window memory by closeness to the window
// center (or boundary for open-ended windows) rather than raw recency.
func temporalCloseness(m Memory, w temporalWindow) float64 {
	startStr := m.CreatedAt
	if m.OccurredStart != nil && *m.OccurredStart != "" {
		startStr = *m.OccurredStart
	}
	endStr := startStr
	if m.OccurredEnd != nil && *m.OccurredEnd != "" {
		endStr = *m.OccurredEnd
	}

	mStart, _, errS := NormalizeTimestamp(startStr, false)
	mEnd, _, errE := NormalizeTimestamp(endStr, false)
	if errS != nil && errE != nil {
		return 0.1
	}
	if errS != nil {
		mStart = mEnd
	}
	if errE != nil {
		mEnd = mStart
	}
	memMid := mStart.Add(mEnd.Sub(mStart) / 2)

	var anchor time.Time
	switch {
	case w.hasStart && w.hasEnd:
		anchor = w.start.Add(w.end.Sub(w.start) / 2)
	case w.hasStart:
		anchor = w.start
	case w.hasEnd:
		anchor = w.end
	default:
		return 0.1
	}

	diffDays := memMid.Sub(anchor).Hours() / 24.0
	if diffDays < 0 {
		diffDays = -diffDays
	}
	return 1.0 / (1.0 + diffDays)
}
