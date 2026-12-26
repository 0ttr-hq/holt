package extract

import (
	"strings"
	"testing"
	"time"
)

func TestRevertedChangesMakeNoClaim(t *testing.T) {
	for _, text := range []string{
		"The atlas timeout was raised to 60s but reverted.",
		"The atlas timeout was raised to 60s and then rolled back.",
		"We bumped the atlas timeout to 60s, then reverted it.",
		"The atlas timeout was raised to 60s; it was reverted an hour later.",
		"The atlas timeout was raised to 60s. It was rolled back an hour later.",
		"We moved the atlas port from 8443 to 9443, then rolled back.",
		"The atlas port moved to 9443 but the change did not stick.",
		"atlas.timeout = 60s, reverted after the incident.",
		"The atlas timeout was raised to 60s, but we backed it out.",
	} {
		if got := Claims("", text); len(got) != 0 {
			t.Errorf("%q: got %+v, want no claim", text, got)
		}
	}
	if got := strongClaims("", "The atlas timeout was raised to 60s. We reverted the cache change."); got["atlas.timeout"] != "60s" {
		t.Errorf("an unrelated revert in another sentence should not matter here: %v", got)
	}
	if got := strongClaims("", "The atlas timeout was raised to 60s. The dashboard shows the new value."); got["atlas.timeout"] != "60s" {
		t.Errorf("a plain change was lost: %v", got)
	}
}

func TestAssignmentContextAndLabels(t *testing.T) {
	for _, text := range []string{
		"TODO: atlas.timeout=60s", "Idea: atlas.timeout=60s", "Draft: atlas.port = 9090", "Old: atlas.port = 8443",
		"Avoid atlas.timeout=5s", "We reverted atlas.timeout = 5s.", "Rolled back: atlas.timeout = 5s",
		"Tried atlas.timeout = 5s, it broke everything.", "Apparently atlas.port = 9090",
		"With atlas.timeout = 5s, the tests fail.",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
	for _, text := range []string{"With atlas.timeout = 5s the tests fail.", "atlas.timeout = 5s caused the outage."} {
		if got := Claims("", text); len(got) != 0 {
			t.Errorf("%q: got %+v, want no claim", text, got)
		}
	}
	for text, want := range map[string]string{
		"atlas.timeout = 5s":                      "5s",
		"atlas.timeout = 30 seconds":              "30 seconds",
		"atlas.timeout = 5s # tuned for the load": "5s",
		"New: atlas.port = 9443":                  "9443",
	} {
		got := strongClaims("", text)
		if v := got["atlas.timeout"] + got["atlas.port"]; v != want {
			t.Errorf("%q: got %v, want %s", text, got, want)
		}
	}
}

func TestSeveralValuesForOneSlot(t *testing.T) {
	tests := []struct{ content, value, prev string }{
		{"atlas.port = 8443 (old)\natlas.port = 9443 (current)", "9443", "8443"},
		{"atlas.port = 9443 (current)\natlas.port = 8443 (old)", "9443", "8443"},
		{"Was: atlas.port=8443. Is: atlas.port=9443.", "9443", "8443"},
		{"- atlas.timeout=30s\n+ atlas.timeout=60s", "60s", "30s"},
		{"atlas.port = 9443\nThe atlas port is 9443.", "9443", ""},
	}
	for _, tt := range tests {
		var strong []Claim
		for _, c := range Claims("", tt.content) {
			if !c.Weak {
				strong = append(strong, c)
			}
		}
		if len(strong) != 1 || strong[0].Value != tt.value || strong[0].PrevValue != tt.prev {
			t.Errorf("%q: got %+v, want %s (previously %q)", tt.content, strong, tt.value, tt.prev)
		}
	}
	for _, content := range []string{
		"atlas.port = 8443\natlas.port = 9443",
		"The atlas port is 8443.\natlas.port = 9443",
		"- atlas.timeout=30s\n- atlas.timeout=60s",
	} {
		if got := strongClaims("", content); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", content, got)
		}
	}
}

func TestDecimalQuantityKeepsItsUnit(t *testing.T) {
	got := strongClaims("", "atlas timeout is 1.5 minutes.")
	if got["atlas.timeout"] != "1.5 minutes" {
		t.Fatalf("got %v", got)
	}
	if ValuesConflict("1.5 minutes", "90 seconds") || NormalizeValue("1.5 minutes") != NormalizeValue("90 seconds") {
		t.Errorf("1.5 minutes and 90 seconds should agree")
	}
	if !ValuesConflict("1.5 minutes", "1.5 hours") {
		t.Errorf("1.5 minutes and 1.5 hours should conflict")
	}
	if got := strongClaims("", "Atlas runs version 1.5.2 now."); len(got) != 0 && got["atlas.version"] != "1.5.2" {
		t.Errorf("version read wrongly: %v", got)
	}
}

func TestRoleQualifiersKeepSlotsApart(t *testing.T) {
	a := strongClaims("", "Alice is the manager for billing in Europe.")
	b := strongClaims("", "Bob is the manager for billing in Asia.")
	for slot := range a {
		if _, shared := b[slot]; shared {
			t.Errorf("both land on %q: %v and %v", slot, a, b)
		}
	}
	if got := strongClaims("", "Nadia is the lead for quill."); got["quill.lead"] != "Nadia" {
		t.Errorf("plain role lost: %v", got)
	}
}

func TestOneOffEventTimesAreWeak(t *testing.T) {
	for _, text := range []string{
		"The concert starts at 8pm.", "The concert starts at 7pm.", "The dinner is at 7pm.",
		"Breakfast is at 8am.", "Swimming starts at 6pm.", "The party is on Friday.",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
	for text, slot := range map[string]string{
		"The weekly sync starts at 3pm.":      "weekly sync.time",
		"Swimming is every Tuesday at 6pm.":   "swimming.day",
		"The atlas backup runs at 02:00 UTC.": "atlas backup.time",
		"Standup is at 9:30 on weekdays.":     "weekday standup.time",
	} {
		if got := strongClaims("", text); got[slot] == "" {
			t.Errorf("%q: got %v, want a claim on %s", text, got, slot)
		}
	}
}

func TestSmallValueAndSlotFixes(t *testing.T) {
	if ValuesConflict("heap 512m", "heap 512 MB") {
		t.Errorf("512m may be a size; it must not conflict with 512 MB")
	}
	if ValuesConflict("wait 10m", "wait 10 minutes") {
		t.Errorf("10m may be minutes; it must not conflict with 10 minutes")
	}
	if ValuesConflict("1,000 users", "1000 users") {
		t.Errorf("1,000 and 1000 are the same number")
	}
	if !ValuesConflict("1,000 users", "2,000 users") {
		t.Errorf("1,000 and 2,000 differ")
	}
	if got := strongClaims("", "Apparently atlas port is 9090."); len(got) != 0 {
		t.Errorf("hedged sentence made a claim: %v", got)
	}
	if CanonicalSlot("news port") == CanonicalSlot("new port") {
		t.Errorf("news and new share a slot")
	}
	if got := strongClaims("", "Dev is the owner of atlas."); got["atlas.owner"] != "Dev" {
		t.Errorf("a person named Dev became an environment: %v", got)
	}
}

func TestLongSingleLineStaysFast(t *testing.T) {
	if raceDetector {
		t.Skip("the time limits assume no race detector")
	}
	for _, unit := range []string{
		"caused by a stale lease ", "due to ", "fixed by x ", "replaces ", "requires the the the ",
	} {
		text := strings.Repeat(unit, 1<<20/len(unit))
		start := time.Now()
		CausalRefs(text)
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("CausalRefs on %q repeated to 1 MB took %v", unit, took)
		}
	}
	for _, unit := range []string{
		"a.b ", "x_y ", "192.0.2.1 ", "a/b/c ", "org/repo ", "blue-green-x ", "Maple Leaf ", "see Atlas and Redis. ",
	} {
		text := strings.Repeat(unit, 1<<20/len(unit))
		start := time.Now()
		Entities(text, nil)
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("Entities on %q repeated to 1 MB took %v", unit, took)
		}
	}
}

func TestReversalWordings(t *testing.T) {
	const change = "The kiln firing time was raised to 9 hours."
	for _, text := range []string{
		change + " Reverted.",
		change + " Update: reverted.",
		change + " The change was reverted.",
		change + " The increase was rolled back.",
		change + " Two days later, it was reverted.",
		change + "\nReverted the next day.",
		"The kiln firing time was raised to 9 hours, but we went back to 7 hours.",
		"The kiln firing time was raised to 9 hours, then it went back to 7 hours.",
		"The kiln firing time was raised to 9 hours, then the firing time went back to 7 hours.",
		"The kiln firing time was raised to 9 hours, then we went back.",
		"The kiln firing time was raised to 9 hours, then lowered back down.",
		"The kiln firing time was raised to 9 hours, but Sam reset it.",
		change + " We restored the old value the next day.",
	} {
		if got := strongClaims("", text); got["kiln firing.time"] == "9 hours" {
			t.Errorf("%q: reversed change kept as %v", text, got)
		}
	}
	for text, slot := range map[string]string{
		"The billing retry limit is 5. Later we reverted the logging tweak.":          "billing retry.limit",
		"The billing retry limit is 5. Then the UI team rolled back their redesign.":  "billing retry.limit",
		"The billing retry limit is 5. However, the irrigation revert was unrelated.": "billing retry.limit",
		"The atlas timeout is 60s; the cache change was reverted.":                    "atlas.timeout",
		"The atlas timeout is 60s and the reverted build is green.":                   "atlas.timeout",
		"We bumped the kiln firing time to 9 hours, never rolled it back.":            "kiln firing.time",
		"We bumped the kiln firing time to 9 hours and we did not revert it.":         "kiln firing.time",
		"We bumped the kiln firing time to 9 hours and nobody undid it.":              "kiln firing.time",
		"The kiln firing time was raised to 9 hours.\nThe glaze change was reverted.": "kiln firing.time",
		"The relay limit is 40.\nThe old dashboard went back to the vendor.":          "relay.limit",
		"The relay limit is 40. The intern went back to school.":                      "relay.limit",
		"The gateway port is 8443. We moved back to the office afterwards.":           "gateway.port",
	} {
		if got := strongClaims("", text); got[slot] == "" {
			t.Errorf("%q: got %v, want a claim on %s", text, got, slot)
		}
	}
}

func TestOldLabelsMakeNoCurrentClaim(t *testing.T) {
	for _, text := range []string{
		"Old setting: bakery.oven_timeout = 40m",
		"Previous value: bakery.oven_timeout = 40m",
		"Original: bakery.oven_timeout = 40m",
		"Legacy: bakery.oven_timeout = 40m",
		"Old - bakery.oven_timeout = 40m",
		"Was (2024): bakery.oven_timeout = 40m",
		"Old value: the bakery oven timeout is 40 minutes.",
		"Plan B: bakery.oven_timeout = 40m",
		"Option 2: bakery.oven_timeout = 40m",
		"Fallback plan: bakery.oven_timeout = 40m",
		"Alternative: the bakery oven timeout is 40 minutes.",
		"Hypothesis: the bakery oven timeout is 40 minutes.",
		"Old runbook: the bakery oven timeout is 40 minutes.",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
	if got := strongClaims("", "Fix: the bakery oven timeout is 40 minutes."); got["bakery oven.timeout"] != "40 minutes" {
		t.Errorf("a fix label changed the slot: %v", got)
	}
	got := Claims("", "Old setting: bakery.oven_timeout = 40m\nbakery.oven_timeout = 50m")
	var strong []Claim
	for _, c := range got {
		if !c.Weak {
			strong = append(strong, c)
		}
	}
	if len(strong) != 1 || strong[0].Value != "50m" || strong[0].PrevValue != "40m" {
		t.Errorf("old label with a current value: %+v", got)
	}
}

func TestAssignedListsKeepEveryValue(t *testing.T) {
	for text, want := range map[string]string{
		"ATLAS_PORTS=8443,9443":      "8443, 9443",
		"relay.port = 25, 587":       "25, 587",
		"atlas.hosts = web-1, web-2": "web-1, web-2",
		"atlas.max_rows = 1,000":     "1,000",
		"atlas.ports = 80,443":       "80, 443",
	} {
		var got []Claim
		for _, c := range Claims("", text) {
			if !c.Weak {
				got = append(got, c)
			}
		}
		if len(got) != 1 || got[0].Value != want {
			t.Errorf("%q: got %+v, want one claim of %q", text, got, want)
		}
	}
	if NormalizeValue("25, 587") != NormalizeValue("587,25") {
		t.Errorf("the same list in another order normalized differently")
	}
	if NormalizeValue("1,000") != "1000" {
		t.Errorf("thousands separator: %q", NormalizeValue("1,000"))
	}
	if got := strongClaims("", "atlas.timeout = 30s, reverted after the incident."); len(got) != 0 {
		t.Errorf("a trailing word became a list item: %v", got)
	}
	if got := strongClaims("", "atlas.port = 9443, atlas.timeout = 30s"); got["atlas.port"] != "9443" || got["atlas.timeout"] != "30s" {
		t.Errorf("two assignments read as a list: %v", got)
	}
}

func TestDecimalPercentages(t *testing.T) {
	for text, want := range map[string][2]string{
		"The tax rate is 7.25% for groceries.": {"grocery tax.rate", "7.25%"},
		"The billing error budget is 0.5%.":    {"billing error.budget", "0.5%"},
		"billing.error_budget = 0.5%":          {"billing error.budget", "0.5%"},
	} {
		if got := strongClaims("", text); got[want[0]] != want[1] {
			t.Errorf("%q: got %v, want %s=%s", text, got, want[0], want[1])
		}
	}
}

func TestSentenceLevelHedges(t *testing.T) {
	for _, text := range []string{
		"The bakery oven timeout is 40 minutes, I think.",
		"The bakery oven timeout is 40 minutes, or so I heard.",
		"Not sure, but the bakery oven timeout is 40 minutes.",
		"The bakery oven timeout is 40 minutes (unverified).",
		"The bakery oven timeout is 40 minutes (TBC).",
		"The bakery oven timeout is 40 minutes, to be confirmed.",
		"atlas.timeout = 30s (temporary)",
		"Is atlas.timeout = 30s?",
		"Bakery oven timeout: 40 minutes (TBC)",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
	if got := strongClaims("", "The bakery oven timeout is 40 minutes per the old manual."); got["bakery oven.timeout"] != "40 minutes" {
		t.Errorf("attribution became part of the value: %v", got)
	}
	if got := strongClaims("", "Temporary files are kept for 7 days."); len(got) != 1 {
		t.Errorf("the word temporary in a subject hedged the claim: %v", got)
	}
}

func TestConditionalAndFutureWordings(t *testing.T) {
	for _, text := range []string{
		"The gym guest limit is 2 as long as the front desk is staffed.",
		"The gym guest limit is 2, but only during peak hours.",
		"The gym guest limit is 2 once the renovation finishes.",
		"The gym guest limit is 2 provided the member is present.",
		"Starting March 1, the gym guest limit is 2.",
	} {
		if got := strongClaims("", text); len(got) != 0 {
			t.Errorf("%q: got %v, want no matchable claim", text, got)
		}
	}
	if got := strongClaims("", "The backup runs once a week."); len(got) != 0 && got["backup.time"] != "" {
		t.Errorf("unexpected: %v", got)
	}
}

func TestBulletListIsNotADiff(t *testing.T) {
	got := strongClaims("", "Settings:\n- atlas.port = 9443\n- atlas.timeout = 30s\n+1 to this approach from Sam")
	if got["atlas.port"] != "9443" || got["atlas.timeout"] != "30s" {
		t.Errorf("bullets read as removed diff lines: %v", got)
	}
}

func TestAmbiguousMegabytesFollowTheSlot(t *testing.T) {
	size := Claims("", "kiln.heap_size = 512m")
	if len(size) != 1 || NormalizeValue(size[0].Value) != NormalizeValue("512 MB") {
		t.Errorf("heap size 512m: %+v", size)
	}
	wait := Claims("", "atlas.timeout = 10m")
	if len(wait) != 1 || NormalizeValue(wait[0].Value) != NormalizeValue("10 minutes") {
		t.Errorf("timeout 10m: %+v", wait)
	}
}

func TestClaimsReadABoundedPrefix(t *testing.T) {
	filler := strings.Repeat("Lorem ipsum dolor sit amet. ", maxClaimTextBytes/28+1)
	if got := strongClaims("", "atlas.port = 9443\n"+filler+"\nrelay.limit = 40"); got["atlas.port"] != "9443" || got["relay.limit"] != "" {
		t.Errorf("got %v, want only the claim within the bound", got)
	}
	cut := strings.Repeat("x", maxClaimTextBytes-len("atlas.timeout = 1")) + "\natlas.timeout = 1.5 minutes"
	if got := Claims("", cut); len(got) != 0 {
		t.Errorf("a value cut by the bound became a claim: %+v", got)
	}
	if n := Uncovered("", "atlas.port = 9443\n"+filler); n == 0 {
		t.Errorf("text beyond the bound must count as uncovered")
	}
}

func TestClaimsOnLargeTextStayFast(t *testing.T) {
	if raceDetector {
		t.Skip("the time limits assume no race detector")
	}
	prose := "The relay limit is 40 and the atlas timeout was raised to 60s, but it was reverted. Bob owns quill. "
	for name, text := range map[string]string{
		"lines":   strings.Repeat(prose+"\n", 2<<20/(len(prose)+1)),
		"line":    strings.Repeat(prose, 2<<20/len(prose)),
		"assign":  strings.Repeat("atlas.port = 9443, relay.limit = 40; ", 2<<20/37),
		"diff":    strings.Repeat("- atlas.timeout=30s\n+ atlas.timeout=60s\n", 2<<20/40),
		"lists":   strings.Repeat("a.b = 1,", 2<<20/8),
		"returns": strings.Repeat("\n", 2<<20),
	} {
		start := time.Now()
		Claims("", text)
		Uncovered("", text)
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s: Claims and Uncovered on 2 MiB took %v", name, took)
		}
	}
}

func TestClockLeadingZeroIsTheSameTime(t *testing.T) {
	if ValuesConflict("03:00", "3:00") {
		t.Errorf("03:00 and 3:00 are the same time")
	}
	if !ValuesConflict("03:00", "4:00") {
		t.Errorf("03:00 and 4:00 differ")
	}
}
