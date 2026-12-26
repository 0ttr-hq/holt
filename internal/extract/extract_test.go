package extract

import (
	"reflect"
	"testing"
	"time"
)

func TestEntities(t *testing.T) {
	tests := []struct {
		name string
		text string
		tags []string
		want []Entity
	}{
		{"empty", "", nil, []Entity{}},
		{"ip with port", "Connect to 192.0.2.10:5432 now.", nil, []Entity{{"192.0.2.10:5432", "ip"}}},
		{"invalid octet ignored", "version 999.1.1.1 shipped", nil, []Entity{}},
		{"absolute path", "Edit /etc/atlas/atlas.conf before restart", nil, []Entity{{"/etc/atlas/atlas.conf", "path"}}},
		{"single segment is not a path", "see /tmp today", nil, []Entity{}},
		{"snake and dotted", "Set retry_limit and atlas.cache.ttl first", nil, []Entity{
			{"atlas.cache.ttl", "identifier"}, {"retry_limit", "identifier"},
		}},
		{"host name is identifier", "ssh to db-01.example.internal", nil, []Entity{{"db-01.example.internal", "identifier"}}},
		{"slug", "deploy the blue-green-rollout plan", nil, []Entity{{"blue-green-rollout", "slug"}}},
		{"date is not a slug", "on 2024-01-15 we met", nil, []Entity{}},
		{"repo", "clone example-org/atlas-core today", nil, []Entity{{"example-org/atlas-core", "repo"}}},
		{"and/or is not a repo", "read and/or write", nil, []Entity{}},
		{"proper nouns skip sentence start", "Yesterday Atlas talked to Redis. Ledger Service is slow.", nil, []Entity{
			{"atlas", "name"}, {"redis", "name"}, {"service", "name"},
		}},
		{"two word name", "We asked Maple Leaf about it", nil, []Entity{{"maple leaf", "name"}}},
		{"stoplist words skipped", "Then However this works", nil, []Entity{}},
		{"tags and dedupe", "uses retry_limit", []string{"Ops", "ops", "retry_limit"}, []Entity{
			{"ops", "tag"}, {"retry_limit", "identifier"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Entities(tt.text, tt.tags)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestEntitiesDeterministic(t *testing.T) {
	text := "Atlas uses /var/lib/atlas/data and cache_size at 192.0.2.10 via Redis; see example-org/atlas-core and fast-path-mode."
	first := Entities(text, []string{"zeta", "alpha"})
	for i := 0; i < 20; i++ {
		if got := Entities(text, []string{"zeta", "alpha"}); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs", i)
		}
	}
	for i := 1; i < len(first); i++ {
		if first[i-1].Name >= first[i].Name {
			t.Fatalf("not sorted by name: %v", first)
		}
	}
	if got := Entities(text, []string{"alpha", "zeta"}); !reflect.DeepEqual(got, first) {
		t.Fatalf("tag order changed output")
	}
}

func TestClaims(t *testing.T) {
	tests := []struct {
		name           string
		title, content string
		want           []Claim
	}{
		{"none", "Meeting notes", "We talked about lunch.", nil},
		{"spaced equals", "", "retry_limit = 5", []Claim{{Slot: "retry.limit", Value: "5", Weak: true}}},
		{"compact equals", "", "run with timeout=30 and mode=fast", []Claim{
			{Slot: "timeout", Value: "30", Weak: true}, {Slot: "mode", Value: "fast", Weak: true},
		}},
		{"colon form", "", "Region: eu-west-9", []Claim{{Slot: "region", Value: "eu-west-9", Weak: true}}},
		{"label words skipped", "", "Note: remember the milk", nil},
		{"dotted is", "", "atlas.cache.ttl is 300 seconds.", []Claim{{Slot: "atlas cache.ttl", Value: "300 seconds"}}},
		{"configured to", "", "queue_depth configured to 64, per the plan", []Claim{{Slot: "queue.depth", Value: "64", Weak: true}}},
		{"from to", "", "The retry limit was raised from 3 to 5 because of load.", []Claim{
			{Slot: "retry.limit", Value: "5", PrevValue: "3", Transition: true, Weak: true},
		}},
		{"now uses", "", "Atlas now uses PostgreSQL.", []Claim{{Slot: "atlas", Value: "PostgreSQL", Transition: true, Weak: true}}},
		{"is now", "", "The cache backend is now memcached.", []Claim{{Slot: "cache.backend", Value: "memcached", Transition: true, Weak: true}}},
		{"possessive", "", "Atlas's retention period is 14 days.", []Claim{{Slot: "atlas retention.period", Value: "14 days"}}},
		{"port", "", "atlas listens on port 8080.", []Claim{{Slot: "atlas.port", Value: "8080"}}},
		{"port transition", "", "atlas now runs on port 9090", []Claim{{Slot: "atlas.port", Value: "9090", Transition: true}}},
		{"first claim per slot wins", "", "mode = fast\nmode = slow", []Claim{{Slot: "mode", Value: "fast", Weak: true}}},
		{"title is scanned first", "owner: platform", "owner = infra", []Claim{{Slot: "owner", Value: "platform", Weak: true}}},
		{"bullets and backticks", "", "- `log_level` = debug", []Claim{{Slot: "log.level", Value: "debug", Weak: true}}},
		{"slot is lowercased and collapsed", "", "Retry   Limit: 7", []Claim{{Slot: "retry.limit", Value: "7", Weak: true}}},
		{"pronoun subject rejected", "", "It now uses a new cache.", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Claims(tt.title, tt.content)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v want %+v", got, tt.want)
			}
		})
	}
}

func TestClaimsValueCap(t *testing.T) {
	long := ""
	for i := 0; i < 30; i++ {
		long += "abcd "
	}
	got := Claims("", "summary_text = "+long)
	if len(got) != 1 || len([]rune(got[0].Value)) > 80 {
		t.Fatalf("value not capped: %+v", got)
	}
}

func TestClaimsDeterministic(t *testing.T) {
	content := "mode = fast\nAtlas now uses PostgreSQL.\nretries=3 timeout=5\nThe limit was raised from 3 to 5."
	first := Claims("t", content)
	for i := 0; i < 20; i++ {
		if got := Claims("t", content); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs", i)
		}
	}
	slots := map[string]bool{}
	for _, c := range first {
		if slots[c.Slot] {
			t.Fatalf("duplicate slot %q", c.Slot)
		}
		slots[c.Slot] = true
	}
}

func TestCausalRefs(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []CausalRef
	}{
		{"none", "Nothing to see here.", nil},
		{"caused by", "The outage was caused by a stale lease.", []CausalRef{{"causes", "stale lease"}}},
		{"due to", "Failures happened due to disk_pressure, again.", []CausalRef{{"causes", "disk_pressure"}}},
		{"fixed by", "It was fixed by increasing the pool size and restarting.", []CausalRef{{"fixed_by", "increasing the pool size"}}},
		{"depends on", "atlas depends on queue_service.", []CausalRef{{"depends_on", "queue_service"}}},
		{"requires", "This requires a working clock", []CausalRef{{"depends_on", "working clock"}}},
		{"supersedes", "This supersedes the old rollout plan.", []CausalRef{{"supersedes", "old rollout plan"}}},
		{"replaced by", "The scheduler was replaced by planner_next.", []CausalRef{{"superseded_by", "planner_next"}}},
		{"max six words", "caused by one two three four five six seven eight", []CausalRef{{"causes", "one two three four five six"}}},
		{"dedupe and order", "due to load. Later, caused by load. Also fixed by a rollback.", []CausalRef{
			{"causes", "load"}, {"fixed_by", "rollback"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CausalRefs(tt.text)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestSalience(t *testing.T) {
	tests := []struct {
		name string
		text string
		tags []string
		want float64
	}{
		{"plain", "The deploy finished.", nil, 0},
		{"one marker", "Never push on Fridays.", nil, 0.2},
		{"contraction", "Don't restart the node.", nil, 0.2},
		{"multi word marker", "You must not edit this.", nil, 0.2},
		{"tag", "Release notes", []string{"Safety"}, 0.3},
		{"marker and tag", "Always check first", []string{"policy"}, 0.5},
		{"saturates", "never always stop critical warning forbidden prohibited", []string{"critical"}, 1},
		{"word boundary", "neverland and stoppage", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Salience(tt.text, tt.tags)
			if d := got - tt.want; d > 1e-9 || d < -1e-9 {
				t.Fatalf("got %v want %v", got, tt.want)
			}
			if got < 0 || got > 1 {
				t.Fatalf("out of range: %v", got)
			}
		})
	}
}

func TestIntents(t *testing.T) {
	friction := map[string]bool{
		"what should we avoid when deploying": true,
		"anything forbidden on the hosts":     true,
		"what frustrated the team":            true,
		"which settings are dangerous":        true,
		"what is the retry limit":             false,
		"where does atlas run":                false,
	}
	for q, want := range friction {
		if got := HasFrictionIntent(q); got != want {
			t.Errorf("friction %q: got %v want %v", q, got, want)
		}
	}
	causal := map[string]bool{
		"why did the queue stall":    true,
		"what was the root cause":    true,
		"how was it fixed":           true,
		"how do we fix the stall":    true,
		"how do we prevent a repeat": true,
		"what port does atlas use":   false,
		"list the hosts":             false,
	}
	for q, want := range causal {
		if got := HasCausalIntent(q); got != want {
			t.Errorf("causal %q: got %v want %v", q, got, want)
		}
	}
}

func TestTemporalWindow(t *testing.T) {
	now := time.Date(2025, time.March, 12, 15, 30, 0, 0, time.UTC)
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	endOf := func(t time.Time) time.Time { return t.AddDate(0, 0, 1).Add(-time.Nanosecond) }
	endMonth := func(y int, m time.Month) time.Time {
		return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0).Add(-time.Nanosecond)
	}

	tests := []struct {
		name  string
		query string
		want  Window
		ok    bool
	}{
		{"no time", "what is the retry limit", Window{}, false},
		{"iso date", "changes on 2024-02-29", Window{day(2024, 2, 29), endOf(day(2024, 2, 29))}, true},
		{"invalid date falls through", "on 2023-02-30", Window{}, false},
		{"iso month", "notes from 2024-11", Window{day(2024, 11, 1), endMonth(2024, 11)}, true},
		{"month year", "what happened in November 2024", Window{day(2024, 11, 1), endMonth(2024, 11)}, true},
		{"abbrev month year", "events in Sep 2023", Window{day(2023, 9, 1), endMonth(2023, 9)}, true},
		{"bare month past", "what changed in January", Window{day(2025, 1, 1), endMonth(2025, 1)}, true},
		{"bare month current", "what changed in March", Window{day(2025, 3, 1), endMonth(2025, 3)}, true},
		{"bare month rolls back a year", "what changed in November", Window{day(2024, 11, 1), endMonth(2024, 11)}, true},
		{"lowercase may is a verb", "what may change", Window{}, false},
		{"capital May", "what shipped in May", Window{day(2024, 5, 1), endMonth(2024, 5)}, true},
		{"today", "anything today", Window{day(2025, 3, 12), endOf(day(2025, 3, 12))}, true},
		{"yesterday", "what broke yesterday", Window{day(2025, 3, 11), endOf(day(2025, 3, 11))}, true},
		{"this week", "this week", Window{day(2025, 3, 10), endOf(day(2025, 3, 16))}, true},
		{"last week", "last week", Window{day(2025, 3, 3), endOf(day(2025, 3, 9))}, true},
		{"this month", "this month", Window{day(2025, 3, 1), endMonth(2025, 3)}, true},
		{"last month", "last month", Window{day(2025, 2, 1), endMonth(2025, 2)}, true},
		{"last n days", "last 7 days", Window{day(2025, 3, 5), endOf(day(2025, 3, 12))}, true},
		{"explicit date wins", "what changed last week versus 2024-06-01", Window{day(2024, 6, 1), endOf(day(2024, 6, 1))}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := TemporalWindow(tt.query, now)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("got %v %v want %v %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestTemporalWindowLastMonthJanuary(t *testing.T) {
	now := time.Date(2025, time.January, 5, 0, 0, 0, 0, time.UTC)
	got, ok := TemporalWindow("last month", now)
	if !ok || got.Start != time.Date(2024, 12, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("got %v %v", got, ok)
	}
}

func TestTemporalWindowNonUTCNow(t *testing.T) {
	zone := time.FixedZone("test", 10*3600)
	now := time.Date(2025, time.March, 13, 3, 0, 0, 0, zone)
	got, ok := TemporalWindow("today", now)
	if !ok || got.Start != time.Date(2025, 3, 12, 0, 0, 0, 0, time.UTC) || got.Start.Location() != time.UTC {
		t.Fatalf("got %v %v", got, ok)
	}
}

func TestDistinctiveTerms(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"empty", "", nil},
		{"sentence initial ignored", "Which service owns this?", nil},
		{"mid sentence capital", "Which service does Atlas call", []string{"atlas"}},
		{"after sentence end ignored", "We use Redis. Tell me about Atlas", []string{"redis", "atlas"}},
		{"question words", "tell me What Why Where", nil},
		{"identifiers", "what is retry_limit in db-01.example.internal", []string{"retry_limit", "db-01.example.internal"}},
		{"digit token", "port 8080 or ab stuff", []string{"8080"}},
		{"slash and dot", "look at /etc/atlas and config.yaml", []string{"/etc/atlas", "config.yaml"}},
		{"possessive stripped", "what is Atlas's limit", []string{"atlas"}},
		{"dedupe in query order", "see Atlas then retry_limit then Atlas again then RETRY_LIMIT", []string{"atlas", "retry_limit"}},
		{"abbreviation ignored", "e.g. something", nil},
		{"trailing punctuation", "check (retry_limit), please.", []string{"retry_limit"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DistinctiveTerms(tt.query)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestValuesConflict(t *testing.T) {
	tests := []struct {
		name               string
		existing, incoming string
		want               bool
	}{
		{"identical", "port 8080", "port 8080", false},
		{"changed number", "retry limit 3", "retry limit 5", true},
		{"pure addition", "port 80", "port 80 and 443", false},
		{"pure removal", "port 80 and 443", "port 80", false},
		{"changed version", "v1.2.3", "v1.3.0", true},
		{"changed date", "2024-01-15", "2024-02-01", true},
		{"changed unit", "timeout 30s", "timeout 30m", true},
		{"same quantity in another unit", "wait 60s", "wait 1 minute", false},
		{"unit left out", "timeout 30", "timeout 30 seconds", false},
		{"no numbers", "blue", "green", false},
		{"number appears only on one side", "enabled", "enabled for 30 days", false},
		{"swap among several", "ports 80 and 443", "ports 80 and 8443", true},
		{"ip address change", "192.0.2.10", "192.0.2.11", true},
		{"empty", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ValuesConflict(tt.existing, tt.incoming); got != tt.want {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestEstimateTokens(t *testing.T) {
	tests := []struct {
		title, content string
		want           int
	}{
		{"", "", 1},
		{"abc", "", 1},
		{"abcd", "", 1},
		{"abcd", "efgh", 2},
		{"ab", "cdefghijklmnopqrstu", 5},
	}
	for _, tt := range tests {
		if got := EstimateTokens(tt.title, tt.content); got != tt.want {
			t.Errorf("EstimateTokens(%q,%q)=%d want %d", tt.title, tt.content, got, tt.want)
		}
	}
}
