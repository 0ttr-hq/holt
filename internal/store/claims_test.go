package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
)

func TestLaterClaimSupersedesEarlier(t *testing.T) {
	for _, order := range [][]string{{"old", "new"}, {"new", "old"}} {
		st := openTest(t, nil)
		inputs := map[string]UpsertInput{
			"old": {ID: "old", Content: "atlas.replicas = 3", OccurredAt: strPtr("2026-01-05")},
			"new": {ID: "new", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-02-05T09:00:00Z")},
		}
		for _, id := range order {
			put(t, st, inputs[id])
		}
		if got := supersededBy(t, st, "old"); got != "new" {
			t.Fatalf("write order %v: old superseded_by = %q, want new", order, got)
		}
		if got := supersededBy(t, st, "new"); got != "" {
			t.Fatalf("write order %v: new superseded_by = %q, want none", order, got)
		}
		if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'old' AND valid_to = '2026-02-05T09:00:00Z'"); n != 1 {
			t.Fatalf("write order %v: old claim valid_to not closed at the new claim's date", order)
		}
	}
}

func TestTransitionSupersedesPreviousValue(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "before", Content: "atlas.timeout is 30s"})
	put(t, st, UpsertInput{ID: "after", Content: "atlas.timeout was raised from 30s to 90s"})
	if got := supersededBy(t, st, "before"); got != "after" {
		t.Fatalf("superseded_by = %q, want after", got)
	}
}

func TestInferredClaimDoesNotSupersedeVerified(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "checked", Content: "atlas.replicas = 3", Authority: "verified", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "guess", Content: "atlas.replicas = 5", Authority: "inferred", OccurredAt: strPtr("2026-02-05")})
	if got := supersededBy(t, st, "checked"); got != "" {
		t.Fatalf("verified claim superseded by %q", got)
	}
	res := search(t, st, SearchParams{Query: "atlas.replicas"})
	if res.Status != "conflict" {
		t.Fatalf("status = %q, want conflict", res.Status)
	}
	if got := result(t, res, "guess").Authority; got != "inferred" {
		t.Fatalf("authority = %q, want inferred", got)
	}
}

func TestHigherAuthorityWinsAtEqualDates(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "policy", Content: "atlas.replicas = 3", Authority: "system", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "note", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-01-05")})
	if got := supersededBy(t, st, "note"); got != "policy" {
		t.Fatalf("superseded_by = %q, want policy", got)
	}
}

func TestLowerAuthorityNeverSupersedesHigher(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "policy", Title: "Atlas replicas", Content: "atlas.replicas = 3", Authority: "system", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "note", Title: "Atlas replicas", Content: "atlas.replicas = 5", Authority: "user", OccurredAt: strPtr("2026-02-05")})
	if a, b := supersededBy(t, st, "policy"), supersededBy(t, st, "note"); a != "" || b != "" {
		t.Fatalf("superseded_by policy = %q, note = %q, want both current", a, b)
	}
	put(t, st, UpsertInput{ID: "shift", Title: "Atlas replicas", Content: "atlas.replicas changed from 3 to 7", Authority: "verified", OccurredAt: strPtr("2026-03-05")})
	for id, want := range map[string]string{"policy": "", "note": "shift", "shift": ""} {
		if got := supersededBy(t, st, id); got != want {
			t.Fatalf("%s superseded_by = %q, want %q", id, got, want)
		}
	}
	res := search(t, st, SearchParams{Query: "atlas replicas"})
	want := []ConflictValue{{"3", "policy"}, {"7", "shift"}}
	if res.Status != "conflict" || len(res.Conflicts) != 1 || !slices.Equal(res.Conflicts[0].Values, want) {
		t.Fatalf("status = %q conflicts = %+v, want %+v", res.Status, res.Conflicts, want)
	}

	put(t, st, UpsertInput{ID: "order", Title: "Atlas replicas", Content: "atlas.replicas = 9", Authority: "system", OccurredAt: strPtr("2026-04-05")})
	for _, id := range []string{"policy", "shift"} {
		if got := supersededBy(t, st, id); got != "order" {
			t.Fatalf("%s superseded_by = %q, want order", id, got)
		}
	}
}

func TestEqualAuthorityNewerWins(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Content: "atlas.replicas = 3", Authority: "verified", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "new", Content: "atlas.replicas = 5", Authority: "user", OccurredAt: strPtr("2026-02-05")})
	if got := supersededBy(t, st, "old"); got != "new" {
		t.Fatalf("old superseded_by = %q, want new", got)
	}
}

func TestAuthorityIsKeptWhenTextIsUnchanged(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "policy", Content: "atlas.replicas = 3", Authority: "system", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "note", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "policy", Content: "atlas.replicas = 3", Tags: []string{"scaling"}})
	if got := supersededBy(t, st, "note"); got != "policy" {
		t.Fatalf("after a tag-only update, note superseded_by = %q, want policy", got)
	}
}

func TestEqualClaimsConflict(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "east", Title: "Relay capacity", Content: "relay.limit = 40", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "west", Title: "Budget sheet", Content: "relay.limit = 60", OccurredAt: strPtr("2026-01-05")})

	res := search(t, st, SearchParams{Query: "capacity", Limit: 1})
	if res.Status != "conflict" {
		t.Fatalf("status = %q, want conflict", res.Status)
	}
	wantIDs(t, res, "east", "west")
	want := []ConflictValue{{"40", "east"}, {"60", "west"}}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Slot != "relay.limit" || !slices.Equal(res.Conflicts[0].Values, want) {
		t.Fatalf("conflicts = %+v, want relay.limit %+v", res.Conflicts, want)
	}

	put(t, st, UpsertInput{ID: "ruling", Content: "relay.limit = 50", OccurredAt: strPtr("2026-02-01")})
	if res := search(t, st, SearchParams{Query: "capacity"}); res.Status != "ok" || len(res.Conflicts) != 0 {
		t.Fatalf("later claim should settle the conflict, got status %q conflicts %+v", res.Status, res.Conflicts)
	}
}

func TestAgreeingClaimsAreNeitherStaleNorConflicting(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "jan", Content: "atlas.mode = Safe", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "feb", Content: "atlas.mode = fast", OccurredAt: strPtr("2026-02-01")})
	put(t, st, UpsertInput{ID: "mar", Content: "atlas.mode = safe", OccurredAt: strPtr("2026-03-01")})
	for id, want := range map[string]string{"jan": "", "feb": "mar", "mar": ""} {
		if got := supersededBy(t, st, id); got != want {
			t.Fatalf("%s superseded_by = %q, want %q", id, got, want)
		}
	}
}

func TestResolveSlotBreaksCycles(t *testing.T) {
	claims := []slotClaim{
		{id: 1, value: "20", prevValue: "10", transition: true, validFrom: "2026-01-01T00:00:00Z", authority: 3},
		{id: 2, value: "15", validFrom: "2026-02-01T00:00:00Z", authority: 3},
		{id: 3, value: "10", validFrom: "2026-03-01T00:00:00Z", authority: 3},
	}
	winner, contested := resolveSlot(claims)
	if !slices.Equal(winner, []int{2, 2, -1}) {
		t.Fatalf("winner = %v, want the latest claim to stay current", winner)
	}
	if slices.Contains(contested, true) {
		t.Fatalf("contested = %v, want none", contested)
	}
}

func TestResolveSlotMatchesPairwiseRules(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	dates := []string{"", "2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z"}
	for range 2000 {
		claims := make([]slotClaim, 1+rng.IntN(7))
		for i := range claims {
			claims[i] = slotClaim{
				id: int64(i + 1), value: strconv.Itoa(rng.IntN(4)), validFrom: dates[rng.IntN(len(dates))],
				authority: []int{authorityInferred, authorityUser, authoritySystem}[rng.IntN(3)],
			}
			if rng.IntN(3) == 0 {
				claims[i].transition, claims[i].prevValue = true, strconv.Itoa(rng.IntN(4))
			}
		}
		winner, _ := resolveSlot(claims)
		current := 0
		for i, c := range claims {
			beaten := slices.ContainsFunc(claims, func(a slotClaim) bool { return a.beats(c) })
			if !beaten && winner[i] != -1 {
				t.Fatalf("unbeaten claim %d marked superseded in %+v", i, claims)
			}
			if winner[i] == -1 {
				current++
			} else if winner[winner[i]] != -1 || claims[winner[i]].value == c.value {
				t.Fatalf("claim %d points at a claim that is not a current, different value: %+v", i, claims)
			}
		}
		if current == 0 {
			t.Fatalf("no current claim in %+v", claims)
		}
	}
}

func TestLargeConflictIsClipped(t *testing.T) {
	st := openTest(t, nil)
	for i := range 25 {
		put(t, st, UpsertInput{ID: fmt.Sprintf("m%02d", i), Title: fmt.Sprintf("Entry e%02d", i),
			Content: fmt.Sprintf("relay.limit = %d", i), OccurredAt: strPtr("2026-01-01")})
	}
	res := search(t, st, SearchParams{Query: "e20", Limit: 1})
	if len(res.Conflicts) != 1 || len(res.Conflicts[0].Values) != maxConflictValues || res.Conflicts[0].Values[0].MemoryID != "m20" {
		t.Fatalf("conflicts = %+v", res.Conflicts)
	}
	if res.Count != 1+maxConflictPeers {
		t.Fatalf("count = %d, want the hit and %d peers", res.Count, maxConflictPeers)
	}
}

func TestClaimsStayWithinBucketAndScope(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "team-ops", Content: "atlas.replicas = 3", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "team-dev", Scope: "dev", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-02-01")})
	put(t, st, UpsertInput{ID: "mine", Bucket: "personal", Content: "atlas.replicas = 7", OccurredAt: strPtr("2026-03-01"),
		Supersedes: []string{"team-ops"}})
	for _, id := range []string{"team-ops", "team-dev", "mine"} {
		if got := supersededBy(t, st, id); got != "" {
			t.Fatalf("%s superseded across a boundary by %q", id, got)
		}
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE conflict_group IS NOT NULL"); n != 0 {
		t.Fatalf("%d claims conflict across a boundary", n)
	}
}

func TestDeletingWinnerRevivesSuperseded(t *testing.T) {
	ctx := context.Background()
	remove := map[string]func(*Store) error{
		"delete": func(st *Store) error { _, err := st.DeleteMemory(ctx, "new"); return err },
		"archive": func(st *Store) error {
			ok, err := st.ArchiveMemory(ctx, "new", ReasonPrune, "")
			if err == nil && !ok {
				return errors.New("not archived")
			}
			return err
		},
		"expire": func(st *Store) error {
			if _, err := st.DB().Exec("UPDATE memories SET expires_at = '2020-01-01T00:00:00Z' WHERE id = 'new'"); err != nil {
				return err
			}
			_, err := st.DeleteExpired(ctx)
			return err
		},
	}
	for name, fn := range remove {
		t.Run(name, func(t *testing.T) {
			st := openTest(t, nil)
			put(t, st, UpsertInput{ID: "old", Content: "atlas.replicas = 3", OccurredAt: strPtr("2026-01-01")})
			put(t, st, UpsertInput{ID: "retired", Content: "The legacy runbook lives on the wiki."})
			put(t, st, UpsertInput{ID: "new", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-02-01"), Supersedes: []string{"retired"}})
			if supersededBy(t, st, "old") != "new" || supersededBy(t, st, "retired") != "new" {
				t.Fatal("setup: both memories should be superseded")
			}
			if err := fn(st); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"old", "retired"} {
				if got := supersededBy(t, st, id); got != "" {
					t.Fatalf("%s still superseded by %q", id, got)
				}
			}
			for _, table := range []string{"claims", "memory_entities", "causal_edges"} {
				col := "memory_id"
				if table == "causal_edges" {
					col = "src_memory_id"
				}
				if n := count(t, st, "SELECT COUNT(*) FROM "+table+" WHERE "+col+" = 'new'"); n != 0 {
					t.Fatalf("%d rows left in %s", n, table)
				}
			}
			if n := count(t, st, "SELECT COUNT(*) FROM entities WHERE id NOT IN (SELECT entity_id FROM memory_entities)"); n != 0 {
				t.Fatalf("%d entities outlived their last memory", n)
			}
		})
	}
}

func TestCallerSupersedesSurvivesUpdatesAndRetiresClaims(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "plan-a", Content: "atlas.region = north"})
	put(t, st, UpsertInput{ID: "plan-b", Content: "atlas.region = south", Supersedes: []string{"plan-a", "missing"}})
	put(t, st, UpsertInput{ID: "plan-b", Content: "atlas.region = south, confirmed"})
	if got := supersededBy(t, st, "plan-a"); got != "plan-b" {
		t.Fatalf("superseded_by = %q, want plan-b", got)
	}
	if res := search(t, st, SearchParams{Query: "region south"}); res.Status != "ok" {
		t.Fatalf("a caller-retired memory must not conflict, got %+v", res.Conflicts)
	}
	put(t, st, UpsertInput{ID: "plan-a", Content: "atlas.region = north", Supersedes: []string{"plan-b"}})
	if a, b := supersededBy(t, st, "plan-a"), supersededBy(t, st, "plan-b"); a != "" || b != "plan-a" {
		t.Fatalf("reversal: plan-a by %q, plan-b by %q", a, b)
	}
}

func TestInPlaceUpdateDatesChangedClaimFromTheWrite(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "config", Content: "atlas.replicas = 3"})
	if _, err := st.DB().Exec("UPDATE memories SET created_at = '2026-01-01T00:00:00Z'; UPDATE claims SET valid_from = '2026-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "other", Content: "atlas.replicas = 5", OccurredAt: strPtr("2026-02-01")})
	if got := supersededBy(t, st, "config"); got != "other" {
		t.Fatalf("config superseded_by = %q, want other", got)
	}
	put(t, st, UpsertInput{ID: "config", Content: "atlas.replicas = 9"})
	if c, o := supersededBy(t, st, "config"), supersededBy(t, st, "other"); c != "" || o != "config" {
		t.Fatalf("after update: config by %q, other by %q", c, o)
	}
}

func TestAddClaims(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "prose", Content: "We settled on forty workers for the relay.", OccurredAt: strPtr("2026-02-01")})
	put(t, st, UpsertInput{ID: "config", Content: "relay.workers = 20", OccurredAt: strPtr("2026-01-01")})
	if err := st.AddClaims(ctx, "prose", []ClaimInput{{Slot: " Relay.Workers ", Value: "40"}}, "llm"); err != nil {
		t.Fatalf("AddClaims: %v", err)
	}
	if got := supersededBy(t, st, "config"); got != "" {
		t.Fatalf("an llm claim superseded a stated one: superseded_by = %q", got)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE slot_key = 'relay.workers' AND conflict_group IS NOT NULL"); n != 2 {
		t.Fatalf("%d claims in conflict, want both sides", n)
	}
	for _, source := range []string{"llm", "rule", "caller"} {
		if err := st.AddClaims(ctx, "prose", []ClaimInput{{Slot: "status", Value: "done"}}, source); err != nil {
			t.Fatalf("AddClaims: %v", err)
		}
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE slot_key = 'status'"); n != 0 {
		t.Fatal("stored a claim that names no subject")
	}
	if err := st.AddClaims(ctx, "config", []ClaimInput{{Slot: "relay.workers", Value: "99", ValidFrom: "2026-03-01"}}, "llm"); err != nil {
		t.Fatalf("AddClaims: %v", err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'config' AND value = '20'"); n != 1 {
		t.Fatal("an llm claim replaced a rule claim")
	}

	put(t, st, UpsertInput{ID: "prose", Content: "We settled on forty workers for the relay.", OccurredAt: strPtr("2026-02-01")})
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'prose' AND authority = 1"); n != 1 {
		t.Fatal("rewriting identical text dropped the llm claim or raised its authority")
	}
	put(t, st, UpsertInput{ID: "prose", Content: "The relay is retired."})
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'prose'"); n != 0 {
		t.Fatal("a claim outlived the text it described")
	}

	if err := st.AddClaims(ctx, "missing", []ClaimInput{{Slot: "a", Value: "b"}}, "llm"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	var invalid *ValidationError
	if err := st.AddClaims(ctx, "prose", []ClaimInput{{Slot: "a"}}, "llm"); !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want ValidationError", err)
	}
}

func TestDerivationFailureNeverFailsWrites(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "first", Content: "atlas.replicas = 3"})
	if _, err := st.DB().Exec("ALTER TABLE claims RENAME COLUMN value TO broken"); err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "second", Content: "atlas.replicas = 5"})
	put(t, st, UpsertInput{ID: "first", Content: "atlas.replicas = 4"})
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE derived_version = 0"); n != 2 {
		t.Fatalf("%d memories queued for a later backfill, want 2", n)
	}
	put(t, st, UpsertInput{ID: "third", Content: "Replacement.", Supersedes: []string{"second"}})
	if got := supersededBy(t, st, "second"); got != "third" {
		t.Fatalf("caller's supersedes was lost with the failed derivation, got %q", got)
	}
	if _, err := st.UpdateMemoryConsolidated(ctx, "first", "First", "atlas.replicas = 6", nil, 1, 0, nil); err != nil {
		t.Fatalf("UpdateMemoryConsolidated: %v", err)
	}
	if ok, err := st.DeleteMemory(ctx, "first"); err != nil || !ok {
		t.Fatalf("DeleteMemory = %v, %v", ok, err)
	}
}

func TestUpsertRejectsInvalidProvenance(t *testing.T) {
	st := openTest(t, nil)
	for _, in := range []UpsertInput{
		{Bucket: "team", Title: "a", Content: "b", OccurredAt: strPtr("last tuesday")},
		{Bucket: "team", Title: "a", Content: "b", Authority: "root"},
	} {
		var invalid *ValidationError
		if _, _, err := st.UpsertMemory(context.Background(), in); !errors.As(err, &invalid) {
			t.Fatalf("err = %v, want ValidationError", err)
		}
	}
}

func TestEnrichmentQueue(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	m := put(t, st, UpsertInput{ID: "note", Content: "The relay restarts nightly."})
	pending := func() int {
		list, err := st.ListUnenriched(ctx, "team", 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if ok, err := st.MarkEnriched(ctx, "note", "2001-01-01T00:00:00Z"); err != nil || ok {
		t.Fatalf("stale MarkEnriched = %v, %v, want false", ok, err)
	}
	if pending() != 1 {
		t.Fatal("new memory should be pending")
	}
	if ok, err := st.MarkEnriched(ctx, "note", m.UpdatedAt); err != nil || !ok {
		t.Fatalf("MarkEnriched = %v, %v", ok, err)
	}
	if pending() != 0 {
		t.Fatal("marked memory should not be pending")
	}
	put(t, st, UpsertInput{ID: "note", Content: "The relay restarts weekly."})
	if pending() != 1 {
		t.Fatal("changed memory should be pending again")
	}
}

func TestUpdatesInOrdinaryPhrasingSupersede(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", Content: "The quill API runs on port 9100.", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "new", Content: "Quill API now listens on 9200.", OccurredAt: strPtr("2026-02-01")})
	if got := supersededBy(t, st, "old"); got != "new" {
		t.Fatalf("superseded_by = %q, want new", got)
	}
}

func TestPartlyStaleMemoryIsNotSuperseded(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "old", OccurredAt: strPtr("2026-01-01"),
		Content: "The quill API runs on port 9100. Nadia rotates the admin login every month."})
	put(t, st, UpsertInput{ID: "new", Content: "The quill API runs on port 9200.", OccurredAt: strPtr("2026-02-01")})
	if got := supersededBy(t, st, "old"); got != "" {
		t.Fatalf("superseded_by = %q, want none while the memory still holds another fact", got)
	}
	stale := result(t, search(t, st, SearchParams{Query: "quill admin login"}), "old").StaleClaims
	if len(stale) != 1 || stale[0].CurrentValue != "9200" {
		t.Fatalf("stale claims = %+v, want the old port", stale)
	}
}

func TestClaimsWithoutASubjectNeverInteract(t *testing.T) {
	st := openTest(t, nil)
	for i, content := range []string{"Status: done", "Status: blocked", "timeout = 5", "timeout = 9", "The port is 80.", "The port is 81."} {
		put(t, st, UpsertInput{ID: fmt.Sprintf("m%d", i), Title: fmt.Sprintf("Item %d", i), Content: content,
			OccurredAt: strPtr(fmt.Sprintf("2026-01-%02d", i/2+1))})
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE superseded_by IS NOT NULL OR conflict_group IS NOT NULL"); n != 0 {
		t.Fatalf("%d subjectless claims superseded or conflicted", n)
	}
}

func TestEqualQuantitiesDoNotConflict(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "The quill gateway timeout is 60s.", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "b", Content: "The quill gateway timeout is 1 minute.", OccurredAt: strPtr("2026-01-01")})
	if res := search(t, st, SearchParams{Query: "quill gateway timeout"}); res.Status != "ok" {
		t.Fatalf("equal quantities reported as %q", res.Status)
	}
	put(t, st, UpsertInput{ID: "c", Content: "The quill gateway timeout is 60m.", OccurredAt: strPtr("2026-01-01")})
	if res := search(t, st, SearchParams{Query: "quill gateway timeout"}); res.Status != "conflict" {
		t.Fatalf("status = %q, want conflict for a different unit", res.Status)
	}
}

func TestInferredTransitionDoesNotRetireVerified(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "checked", Content: "quill.replicas = 3", Authority: "verified", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "guess", Content: "quill.replicas changed from 3 to 5", Authority: "inferred", OccurredAt: strPtr("2026-02-05")})
	if got := supersededBy(t, st, "checked"); got != "" {
		t.Fatalf("superseded_by = %q, want a conflict instead", got)
	}
	if res := search(t, st, SearchParams{Query: "quill.replicas"}); res.Status != "conflict" {
		t.Fatalf("status = %q, want conflict", res.Status)
	}
}

func TestReplacedByPointsFromTheReplacement(t *testing.T) {
	for _, order := range [][]string{{"old", "new"}, {"new", "old"}} {
		st := openTest(t, nil)
		inputs := map[string]UpsertInput{
			"old": {ID: "old", Title: "Cron runner", Content: "Replaced by the quill scheduler."},
			"new": {ID: "new", Title: "Quill scheduler", Content: "Runs the nightly work."},
		}
		for _, id := range order {
			put(t, st, inputs[id])
		}
		if n := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'new' AND dst_memory_id = 'old' AND relation = 'supersedes'"); n != 1 {
			t.Fatalf("write order %v: %d edges from the replacement, want 1", order, n)
		}
		put(t, st, UpsertInput{ID: "old", Title: "Cron runner", Content: "Still in use."})
		if n := count(t, st, "SELECT COUNT(*) FROM causal_edges"); n != 0 {
			t.Fatalf("write order %v: %d edges outlived the text that stated them", order, n)
		}
	}
}

func TestSecondResultConflictMustConcernTheQuery(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "top", Title: "Harbor badge office", Content: "Harbor badge office hours are posted at the door."})
	put(t, st, UpsertInput{ID: "a", Title: "Office note", Content: "The quill gateway timeout is 10 seconds.", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "b", Title: "Lobby note", Content: "The quill gateway timeout is 30 seconds.", OccurredAt: strPtr("2026-01-01")})
	res := search(t, st, SearchParams{Query: "harbor badge office", Limit: 2})
	if len(res.Results) < 2 || res.Results[0].ID != "top" || res.Results[1].ID != "a" {
		t.Fatalf("setup: results = %+v", res.Results)
	}
	if res.Status != "ok" {
		t.Fatalf("status = %q for a conflict the query does not mention", res.Status)
	}

	put(t, st, UpsertInput{ID: "own", Title: "Quill gateway owner", Content: "Nadia owns the quill gateway."})
	res = search(t, st, SearchParams{Query: "quill gateway owner", Limit: 2})
	if len(res.Results) < 2 || res.Results[0].ID != "own" || res.Status != "ok" {
		t.Fatalf("status = %q for a query on another attribute of the same subject, results = %+v", res.Status, res.Results)
	}
}

func TestEditKeepsClaimDates(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "The quill build stages timeout is 30m."})
	if _, err := st.DB().Exec("UPDATE memories SET created_at = '2026-01-01T00:00:00Z'; UPDATE claims SET valid_from = '2026-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "b", Content: "The quill build stages timeout is 45m.", OccurredAt: strPtr("2026-02-01")})
	put(t, st, UpsertInput{ID: "a", Content: "The quill build stages timeout is 30m. Reviewed by Nadia."})
	if got := supersededBy(t, st, "b"); got != "" {
		t.Fatalf("editing an old memory retired the newer one: superseded_by = %q", got)
	}
}

func TestCallerSupersedesAppliesRegardlessOfAuthority(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "policy", Content: "atlas.replicas = 3", Authority: "system", OccurredAt: strPtr("2026-01-05")})
	put(t, st, UpsertInput{ID: "guess", Content: "atlas.replicas = 5", Authority: "inferred", OccurredAt: strPtr("2026-02-05"),
		Supersedes: []string{"policy"}})
	if got := supersededBy(t, st, "policy"); got != "guess" {
		t.Fatalf("policy superseded_by = %q, want guess", got)
	}
}

func TestSameDayRestatementNeverDependsOnWriteOrder(t *testing.T) {
	ctx := context.Background()
	type note struct {
		id, content, at, llmValue string
		change                    bool
	}
	write := func(t *testing.T, st *Store, n note) {
		t.Helper()
		put(t, st, UpsertInput{ID: n.id, Content: n.content, OccurredAt: strPtr(n.at)})
		if n.llmValue != "" {
			if err := st.AddClaims(ctx, n.id, []ClaimInput{{Slot: "relay.workers", Value: n.llmValue, Transition: n.change}}, "llm"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name          string
		first, second note
		stale         string
	}{
		{
			name:   "a stated change in the morning and a restatement in the evening",
			first:  note{"morning", "From now on the relay runs 20 workers.", "2026-12-10T09:00:00Z", "20", true},
			second: note{"evening", "Reminder: the relay runs 40 workers.", "2026-12-10T18:00:00Z", "40", false},
		},
		{
			name:   "a rule claim in the morning and a restatement in the evening",
			first:  note{"morning", "relay.workers = 20", "2026-12-10T09:00:00Z", "", false},
			second: note{"evening", "Reminder: the relay runs 40 workers again.", "2026-12-10T18:00:00Z", "40", false},
		},
		{
			name:   "a restatement in the morning and a rule claim in the evening",
			first:  note{"morning", "The relay runs 40 workers.", "2026-12-10T09:00:00Z", "40", false},
			second: note{"evening", "relay.workers = 20", "2026-12-10T18:00:00Z", "", false},
			stale:  "morning",
		},
		{
			name:   "a restatement on a later day",
			first:  note{"morning", "relay.workers = 20", "2026-12-09T09:00:00Z", "", false},
			second: note{"evening", "Reminder: the relay runs 40 workers.", "2026-12-10T08:00:00Z", "40", false},
			stale:  "morning",
		},
	} {
		for _, secondFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, written in reverse %v", tc.name, secondFirst), func(t *testing.T) {
				st := openTest(t, nil)
				if secondFirst {
					write(t, st, tc.second)
					write(t, st, tc.first)
				} else {
					write(t, st, tc.first)
					write(t, st, tc.second)
				}
				m, e := supersededBy(t, st, "morning"), supersededBy(t, st, "evening")
				conflicts := count(t, st, "SELECT COUNT(*) FROM claims WHERE slot_key = 'relay.workers' AND conflict_group IS NOT NULL")
				if tc.stale == "" {
					if m != "" || e != "" || conflicts != 2 {
						t.Fatalf("morning by %q, evening by %q, %d claims in conflict; want a conflict", m, e, conflicts)
					}
					return
				}
				if m != "evening" || e != "" || conflicts != 0 {
					t.Fatalf("morning by %q, evening by %q, %d claims in conflict; want morning outdated", m, e, conflicts)
				}
			})
		}
	}
}
