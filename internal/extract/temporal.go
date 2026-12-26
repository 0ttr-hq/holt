package extract

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Window is an inclusive UTC time range.
type Window struct{ Start, End time.Time }

const monthNames = `january|february|march|april|may|june|july|august|september|october|november|december`
const monthAbbrevs = `jan|feb|mar|apr|jun|jul|aug|sept|sep|oct|nov|dec`

var (
	fullDateRe  = regexp.MustCompile(`(?:^|[^\d-])(\d{4})-(\d{2})-(\d{2})(?:$|[^\d-])`)
	yearMonthRe = regexp.MustCompile(`(?:^|[^\d-])(\d{4})-(\d{2})(?:$|[^\d-])`)
	monthYearRe = regexp.MustCompile(`(?i)\b(` + monthNames + `|` + monthAbbrevs + `)\.?,?\s+(\d{4})\b`)
	bareMonthRe = regexp.MustCompile(`\b(?i:(` + monthNames + `))\b`)
	lastNDaysRe = regexp.MustCompile(`(?i)\blast\s+(\d{1,4})\s+days?\b`)
	todayRe     = regexp.MustCompile(`(?i)\btoday\b`)
	yesterdayRe = regexp.MustCompile(`(?i)\byesterday\b`)
	thisWeekRe  = regexp.MustCompile(`(?i)\bthis\s+week\b`)
	lastWeekRe  = regexp.MustCompile(`(?i)\blast\s+week\b`)
	thisMonthRe = regexp.MustCompile(`(?i)\bthis\s+month\b`)
	lastMonthRe = regexp.MustCompile(`(?i)\blast\s+month\b`)
)

// TemporalWindow extracts a time range from the query, relative to now. Weeks
// start on Monday. A month name alone means its most recent occurrence, not
// after the current month. Day-granular windows end at 23:59:59.999999999.
func TemporalWindow(query string, now time.Time) (Window, bool) {
	now = now.UTC()
	today := dayStart(now)

	if m := fullDateRe.FindStringSubmatch(query); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		start := time.Date(y, time.Month(mo), d, 0, 0, 0, 0, time.UTC)
		if mo >= 1 && mo <= 12 && start.Day() == d {
			return dayWindow(start, start), true
		}
	}
	if m := yearMonthRe.FindStringSubmatch(query); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		if mo >= 1 && mo <= 12 {
			return monthWindow(y, time.Month(mo)), true
		}
	}
	if m := monthYearRe.FindStringSubmatch(query); m != nil {
		y, _ := strconv.Atoi(m[2])
		return monthWindow(y, monthOf(m[1])), true
	}
	if m := lastNDaysRe.FindStringSubmatch(query); m != nil {
		n, _ := strconv.Atoi(m[1])
		return dayWindow(today.AddDate(0, 0, -n), today), true
	}
	switch {
	case todayRe.MatchString(query):
		return dayWindow(today, today), true
	case yesterdayRe.MatchString(query):
		y := today.AddDate(0, 0, -1)
		return dayWindow(y, y), true
	case thisWeekRe.MatchString(query):
		monday := weekStart(today)
		return dayWindow(monday, monday.AddDate(0, 0, 6)), true
	case lastWeekRe.MatchString(query):
		monday := weekStart(today).AddDate(0, 0, -7)
		return dayWindow(monday, monday.AddDate(0, 0, 6)), true
	case thisMonthRe.MatchString(query):
		return monthWindow(now.Year(), now.Month()), true
	case lastMonthRe.MatchString(query):
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
		return monthWindow(first.Year(), first.Month()), true
	}
	for _, loc := range bareMonthRe.FindAllStringSubmatchIndex(query, -1) {
		word := query[loc[2]:loc[3]]
		if strings.EqualFold(word, "may") && word != "May" {
			continue
		}
		month := monthOf(word)
		year := now.Year()
		if month > now.Month() {
			year--
		}
		return monthWindow(year, month), true
	}
	return Window{}, false
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func weekStart(day time.Time) time.Time {
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

func dayWindow(first, last time.Time) Window {
	return Window{Start: first, End: last.AddDate(0, 0, 1).Add(-time.Nanosecond)}
}

func monthWindow(year int, month time.Month) Window {
	start := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	return Window{Start: start, End: start.AddDate(0, 1, 0).Add(-time.Nanosecond)}
}

func monthOf(name string) time.Month {
	prefix := strings.ToLower(name)[:3]
	for m := time.January; m <= time.December; m++ {
		if strings.ToLower(m.String())[:3] == prefix {
			return m
		}
	}
	return time.January
}
