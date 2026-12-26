package extract

import (
	"strings"
	"testing"
	"time"
)

func strongClaims(title, content string) map[string]string {
	out := make(map[string]string)
	for _, c := range Claims(title, content) {
		if !c.Weak {
			out[c.Slot] = c.Value
		}
	}
	return out
}

func TestProseClaims(t *testing.T) {
	tests := []struct{ text, slot, value string }{
		{"The quill gateway timeout is 30 seconds.", "quill gateway.timeout", "30 seconds"},
		{"Quill's upload limit is 10 MB.", "quill upload.limit", "10 MB"},
		{"The port of the quill API is 9000.", "quill api.port", "9000"},
		{"Quill API port is 9000 per Nadia.", "quill api.port", "9000"},
		{"quill API port: 9000 # changed", "quill api.port", "9000"},
		{"Quill API: port 9000", "quill api.port", "9000"},
		{"quill worker_count = 8 in the config", "quill worker.count", "8"},
		{"ZEPHYR_MAX_CONNS=50", "zephyr max.conns", "50"},
		{"We moved the quill database over to pg-02.example.net last week.", "quill database.host", "pg-02.example.net"},
		{"Quill staging runs on node-4.", "staging quill.host", "node-4"},
		{"In production, quill log level is warn.", "production quill log.level", "warn"},
		{"Quill exports now live in /srv/quill/out.", "quill export.path", "/srv/quill/out"},
		{"The quill backup kicks off at 04:30 UTC.", "quill backup.time", "04:30 UTC"},
		{"The design review moved to Fridays.", "design review.day", "Fridays"},
		{"Quill payroll run happens on the 2nd business day.", "quill payroll run.day", "the 2nd business day"},
		{"We bumped quill runners up to 12.", "quill runner.count", "12"},
		{"Quill keeps audit events for 90 days.", "quill audit event.retention", "90 days"},
		{"Quill runs MySQL 8 on its replica.", "quill replica mysql.version", "8"},
		{"Quill order numbers use the prefix ORD- and a counter.", "quill order number.prefix", "ORD-"},
		{"Quill retries after 5 seconds.", "quill retry.after", "5 seconds"},
		{"Quill gives up after 4 failed logins.", "quill give up after failed login.count", "4"},
		{"Nadia is the lead for quill.", "quill.lead", "Nadia"},
		{"Omar took over as the lead for quill from Nadia.", "quill.lead", "Omar"},
		{"The platform team owns quill.", "quill.owner", "platform team"},
	}
	for _, tt := range tests {
		got := strongClaims("", tt.text)
		if got[tt.slot] != tt.value || len(got) != 1 {
			t.Errorf("%q: got %v, want %s = %s", tt.text, got, tt.slot, tt.value)
		}
	}
}

func TestNoClaimWithoutASettledSubjectAndValue(t *testing.T) {
	for _, text := range []string{
		"Status: done", "Status is green.", "status = open", "The timeout is 30 seconds.", "Region: eu-west-9",
		"retry_limit = 5", "MAX_CONNS=50", "Its payload limit is 5 MB.", "Every quill worker timeout is 5s.",
		"Quill port is not 9000.", "Quill port should be 9000.", "The quill port was 9000.", "Is the quill port 9000?",
		"We might move the quill database to pg-02.", "The quill timeout will be raised to 30s.",
		"If the proxy is off, the quill port is 9000.", "Quill timeout is 30 seconds when the cache is cold.",
		"Quill port is 9000 or 9001.", "Quill listens on 9000 and 9001.", "Quill runs on node-1, node-2, and node-3.",
		"Nadia thinks the quill timeout is 5 seconds.", "TODO: quill port is 9000.",
		"Quill is slow.", "Quill region is wrong.", "Quill now uses Kafka.", "Quill switched from Python to Go.",
		"We use Slack for alerts.", "Quill uses the library left-pad-2.", "Nadia is an owner of quill.",
		"The quill sync moved to Tuesday this week only.", "The quill sync is on Tuesday next week.", "The quill standup is at 11:00 today.",
		"Quill port is 9000 temporarily.", "Quill port is 9000 locally.", "Quill API port is 9090 during the migration.",
		"Ports vary per service, e.g. quill API port is 9090.", "Nobody owns quill.", "Nobody is the owner of quill.",
		"Nadia moved to Lisbon.", "The quill build failed after 3 retries.", "run quill --max-conns=50 --mode=fast",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
}

func TestQualifiedValuesGetTheirOwnSlots(t *testing.T) {
	for _, pair := range [][2]string{
		{"Quill timeout is 10s in staging.", "Quill timeout is 30s in production."},
		{"Quill limit is 5 for free users.", "Quill limit is 50 for paid users."},
		{"The weekly quill backup runs at 02:00.", "The daily quill backup runs at 03:00."},
		{"In staging, the quill deploy timeout is 10m.", "The quill deploy stage timeout is 30m."},
		{"For uploads, the quill timeout is 90s.", "The quill timeout is 30s."},
	} {
		a, b := strongClaims("", pair[0]), strongClaims("", pair[1])
		if len(a) != 1 || len(b) != 1 {
			t.Fatalf("%q: got %v and %v, want one claim each", pair, a, b)
		}
		for slot := range a {
			if _, shared := b[slot]; shared {
				t.Errorf("%q share slot %q", pair, slot)
			}
		}
	}
	if got := strongClaims("Quill staging notes", "Quill port is 9000."); got["staging quill.port"] != "9000" {
		t.Errorf("the title's environment was ignored: %v", got)
	}
}

func TestCanonicalSlot(t *testing.T) {
	for _, same := range [][]string{
		{"quill.api.port", "Quill API port", "quill:api_port", "the quill API's port"},
		{"quill.prod.database.host", "production quill db hostname"},
		{"quill on-call", "quill oncall"},
	} {
		for _, s := range same[1:] {
			if CanonicalSlot(s) != CanonicalSlot(same[0]) {
				t.Errorf("%q -> %q, but %q -> %q", s, CanonicalSlot(s), same[0], CanonicalSlot(same[0]))
			}
		}
	}
	for _, s := range []string{"quill replicas", "quill:api_port", "staging quill db.host", "quill build stages timeout",
		"quill devs port", "prods quill port", "ours quill port", "hostnames quill port", "on calls quill lead", "0!.", "dungeon call port"} {
		if once := CanonicalSlot(s); CanonicalSlot(once) != once {
			t.Errorf("%q is not stable: %q then %q", s, once, CanonicalSlot(once))
		}
	}
}

func TestNormalizeValue(t *testing.T) {
	for _, pair := range [][2]string{
		{"60s", "1 minute"}, {"1024 MB", "1 GB"}, {"Fridays", "every Friday"}, {"seven years", "7 years"},
		{"9:45 UTC", "09:45 utc"}, {"1,200 requests", "1200 requests"},
	} {
		if NormalizeValue(pair[0]) != NormalizeValue(pair[1]) {
			t.Errorf("%q and %q differ: %q, %q", pair[0], pair[1], NormalizeValue(pair[0]), NormalizeValue(pair[1]))
		}
	}
	for _, pair := range [][2]string{{"30s", "30m"}, {"5 MB", "5 GB"}, {"Friday", "every second Friday"}} {
		if NormalizeValue(pair[0]) == NormalizeValue(pair[1]) {
			t.Errorf("%q and %q compare equal", pair[0], pair[1])
		}
	}
}

func TestUncovered(t *testing.T) {
	for text, want := range map[string]int{
		"Quill port is 9000.": 0,
		"Quill port is 9000. Never change it. Caused by a proxy rule.": 0,
		"Quill port is 9000. The admin login rotates every month.":     1,
	} {
		if got := Uncovered("", text); got != want {
			t.Errorf("%q: got %d, want %d", text, got, want)
		}
	}
}

func TestLongLinesStayFast(t *testing.T) {
	for _, unit := range []string{"lives ", "x runs ", "ab=1 ", "a, b is c, ", "quill port is 9000 and "} {
		text := strings.Repeat(unit, 100_000/len(unit))
		start := time.Now()
		Claims("", text)
		Uncovered("", text)
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%q repeated to 100 KB took %v", unit, took)
		}
	}
}

func FuzzCanonicalSlot(f *testing.F) {
	for _, s := range []string{"quill build stages timeout", "on calls", "0!.", "x's.y", "the"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if once := CanonicalSlot(s); CanonicalSlot(once) != once {
			t.Errorf("%q: %q then %q", s, once, CanonicalSlot(once))
		}
		Claims(s, s)
	})
}
