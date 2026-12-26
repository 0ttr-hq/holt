package eval

import "testing"

func TestForbiddenHitFlaggedByStaleClaim(t *testing.T) {
	answer := Query{Expect: "answer", GoldIDs: []string{"new"}, ForbiddenIDs: []string{"old"}}
	partly := answer
	partly.NotStaleIDs = []string{"old"}
	for _, tc := range []struct {
		name                     string
		q                        Query
		old                      Hit
		pass, leak, claimFlagged bool
	}{
		{"unmarked", answer, Hit{ID: "old"}, false, true, false},
		{"whole note superseded", answer, Hit{ID: "old", Superseded: true}, true, false, false},
		{"stale claim on a wholly outdated note", answer, Hit{ID: "old", CorrectedBy: []string{"new"}}, false, true, false},
		{"stale claim on a partly current note, corrected by the gold note", partly, Hit{ID: "old", CorrectedBy: []string{"new"}}, true, false, true},
		{"stale claim on a partly current note, corrected by some other note", partly, Hit{ID: "old", CorrectedBy: []string{"elsewhere"}}, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qr := Score(tc.q, Reply{Status: "ok", Hits: []Hit{{ID: "new"}, tc.old}})
			if qr.Pass != tc.pass || qr.Leak != tc.leak || qr.ClaimFlagged != tc.claimFlagged || !qr.StrictLeak {
				t.Fatalf("pass %v, leak %v, claim flagged %v, strict leak %v", qr.Pass, qr.Leak, qr.ClaimFlagged, qr.StrictLeak)
			}
		})
	}
}
