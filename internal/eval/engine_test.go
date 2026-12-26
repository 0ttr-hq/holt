package eval

import (
	"context"
	"strings"
	"testing"

	"github.com/0ttr-hq/holt/internal/store"
)

func TestStrictScoringDoesNotExcuseAnOutdatedMark(t *testing.T) {
	ctx := context.Background()
	note := func(id, title, content, date string) Memory {
		return Memory{ID: id, Title: title, Content: content, Bucket: "team", Scope: "probe", OccurredAt: date, Authority: "user"}
	}
	eng, err := OpenEngine(ctx, []Memory{
		note("old", "Pottery", "Pottery class meets in the annex on Wednesdays. Bring your own apron.", "2026-01-10T00:00:00Z"),
		note("new", "Pottery room", "The pottery class now meets in the main hall.", "2026-02-10T00:00:00Z"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	e := eng.(*storeEngine)
	if out, err := e.st.AddStatementLink(ctx, store.LinkInput{EarlierID: "old", LaterID: "new",
		EarlierQuote: "Pottery class meets in the annex", LaterQuote: "pottery class now meets in the main hall"}); err != nil || out.Link.State != store.LinkActive {
		t.Fatalf("link = %+v, %v", out, err)
	}
	qs := []Query{{ID: "q", Dimension: "superseding", Expect: "answer", Query: "where does the pottery class meet",
		GoldIDs: []string{"new"}, ForbiddenIDs: []string{"old"}, RequiredFacts: []string{"main hall"}}}
	lenient, err := RunWith(ctx, eng, "probe", qs, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	strict := e.strict(lenient)
	if !lenient.Results[0].Pass || strict.Results[0].Pass || !strict.Results[0].Leak {
		t.Fatalf("lenient pass %v, strict pass %v leak %v; want only the lenient scoring to excuse the mark",
			lenient.Results[0].Pass, strict.Results[0].Pass, strict.Results[0].Leak)
	}
	if m := e.marks["q"]; len(m) != 1 || m[0] != (outdatedHit{id: "old", scope: store.OutdatedForQuestion, replacedBy: "new"}) {
		t.Fatalf("recorded marks = %+v", m)
	}
	tables := ScoringTables(lenient, strict)
	if strings.Count(tables, "OVERALL") != 2 || !strings.Contains(tables, "scoring=lenient") || !strings.Contains(tables, "scoring=strict") {
		t.Fatalf("tables do not show both scorings:\n%s", tables)
	}
}
