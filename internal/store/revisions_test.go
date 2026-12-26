package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestDedupKeepsChangedValueAsNewMemory(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, constantVector)
	write := func(content string) UpsertResult {
		return put(t, st, UpsertInput{Title: "Atlas listener", Content: content})
	}
	first := write("Atlas listens on port 8080.")
	second := write("Atlas listens on port 9090.")
	if second.Deduplicated || second.ID == first.ID {
		t.Fatalf("changed value merged into %q", second.ID)
	}
	if again := write("Atlas listens on port 9090."); again.ID != second.ID || !again.Deduplicated {
		t.Fatalf("restated value created %q instead of merging into %q", again.ID, second.ID)
	}
	if n, err := st.Count(ctx); err != nil || n != 2 {
		t.Fatalf("count = %d, %v, want 2", n, err)
	}
}

func TestDedupConflictDoesNotFallThroughToWeakerMatch(t *testing.T) {
	st := openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "a1", Title: "Gateway", Content: "The gateway listens on 5432."})
	put(t, st, UpsertInput{ID: "a2", Title: "Gateway", Content: "The gateway sits behind the shared office proxy."})
	res := put(t, st, UpsertInput{Title: "Gateway", Content: "The gateway listens on 5433."})
	if res.Deduplicated {
		t.Fatalf("changed value was absorbed by %q", res.ID)
	}
	if found := search(t, st, SearchParams{Query: "gateway 5433"}); result(t, found, res.ID).Content != "The gateway listens on 5433." {
		t.Fatal("changed value is not searchable")
	}
}

func TestMergeDoesNotInheritAbsorbedSupersession(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "x", Content: "Old rollback steps."})
	put(t, st, UpsertInput{ID: "y", Content: "New rollback steps.", Supersedes: []string{"x"}})
	put(t, st, UpsertInput{ID: "s", Content: "Rollback runbook."})
	if _, err := st.MergeMemories(context.Background(), "s", "s", "Rollback runbook, merged.", nil, 1, 0, nil,
		[]string{"x"}, ReasonNearDupMerge); err != nil {
		t.Fatal(err)
	}
	if got := supersededBy(t, st, "s"); got != "" {
		t.Fatalf("survivor superseded by %q", got)
	}
}

func TestRewriteDropsEdgesFromOldText(t *testing.T) {
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "cause", Title: "Cache stampede", Content: "Every key expired at once."})
	put(t, st, UpsertInput{ID: "incident", Title: "Checkout", Content: "Outage caused by the cache stampede."})
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges"); n != 1 {
		t.Fatalf("setup: %d edges", n)
	}
	if _, err := st.UpdateMemoryConsolidated(context.Background(), "incident", "Checkout", "Checkout was slow.", nil, 1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges"); n != 0 {
		t.Fatalf("%d edges outlived the text that stated them", n)
	}
}

func TestDedupDoesNotAbsorbIntoStaleOrExpiredMemory(t *testing.T) {
	st := openTest(t, constantVector)
	jan := put(t, st, UpsertInput{Title: "Mode", Content: "atlas.mode = safe", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "feb", Title: "Mode", Content: "atlas.mode = fast", OccurredAt: strPtr("2026-02-01")})
	mar := put(t, st, UpsertInput{Title: "Mode", Content: "atlas.mode = safe", OccurredAt: strPtr("2026-03-01")})
	if mar.ID == jan.ID {
		t.Fatal("a restated value was absorbed by the superseded memory")
	}
	if got := supersededBy(t, st, "feb"); got != mar.ID {
		t.Fatalf("feb superseded_by = %q, want %q", got, mar.ID)
	}

	st = openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "gone", Content: "Drain the relay first.", ExpiresAt: strPtr("2020-01-01T00:00:00Z")})
	if res := put(t, st, UpsertInput{Title: "gone", Content: "Drain the relay first."}); res.ID == "gone" {
		t.Fatal("a new write was absorbed by an expired memory")
	}
}

func TestDedupMergeArchivesLosingText(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, constantVector)
	first := put(t, st, UpsertInput{Title: "Relay drain", Content: "Drain the relay before any restart, then wait."})
	put(t, st, UpsertInput{Title: "Drain note", Content: "Always drain first."})
	put(t, st, UpsertInput{Title: "Drain note", Content: "Always drain first."})
	put(t, st, UpsertInput{Title: "Relay drain, long", Content: "Drain the relay before any restart, then wait for the queue to empty."})

	revs, err := st.ListRevisions(ctx, first.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, r := range revs {
		if r.Reason != ReasonDedupMerge || r.SupersededBy != first.ID {
			t.Fatalf("unexpected revision %+v", r)
		}
		contents = append(contents, r.Content)
	}
	want := []string{"Drain the relay before any restart, then wait.", "Always drain first."}
	if !slices.Equal(contents, want) {
		t.Fatalf("archived texts = %q, want %q", contents, want)
	}

	if _, err := st.DeleteMemory(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memory_revisions"); n != 0 {
		t.Fatalf("%d revisions left after delete", n)
	}
}

func TestDedupMergeKeepsLongestExpiry(t *testing.T) {
	st := openTest(t, constantVector)
	expiry := "2099-01-01T00:00:00Z"
	put(t, st, UpsertInput{ID: "lease", Content: "Relay lease is active.", ExpiresAt: &expiry})
	later := "2099-06-01T00:00:00Z"
	if merged := put(t, st, UpsertInput{Title: "lease", Content: "Relay lease is active.", ExpiresAt: &later}); *merged.ExpiresAt != later {
		t.Fatalf("incoming expiry ignored: %+v", merged)
	}
	if merged := put(t, st, UpsertInput{Title: "lease", Content: "Relay lease is active.", ExpiresAt: &expiry}); *merged.ExpiresAt != later {
		t.Fatalf("an earlier incoming expiry shortened the memory's life: %+v", merged)
	}
	merged := put(t, st, UpsertInput{Title: "lease", Content: "Relay lease is active."})
	if merged.ID != "lease" || !merged.Deduplicated || merged.ExpiresAt != nil {
		t.Fatalf("a permanent incoming write did not make the memory permanent: %+v", merged)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'lease' AND expires_at IS NULL"); n != 1 {
		t.Fatal("stored row still expires")
	}
}

func TestDedupMergeNeverAddsExpiryToPermanentMemory(t *testing.T) {
	st := openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "runbook", Content: "Drain the relay before a restart."})
	soon := "2099-01-01T00:00:00Z"
	merged := put(t, st, UpsertInput{Title: "runbook", Content: "Drain the relay before a restart.", ExpiresAt: &soon})
	if merged.ID != "runbook" || !merged.Deduplicated || merged.ExpiresAt != nil {
		t.Fatalf("merge gave a permanent memory an expiry: %+v", merged)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'runbook' AND expires_at IS NULL"); n != 1 {
		t.Fatal("stored row acquired an expiry")
	}
	updated := put(t, st, UpsertInput{ID: "runbook", Content: "Drain the relay before a restart.", ExpiresAt: &soon})
	if updated.ExpiresAt == nil || *updated.ExpiresAt != soon {
		t.Fatalf("an explicit update by ID no longer sets the expiry: %+v", updated)
	}
}

func TestOverwriteAndRewriteArchivePreviousVersion(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "doc", Title: "Guide", Content: "One."})
	put(t, st, UpsertInput{ID: "doc", Title: "Guide", Content: "One."})
	put(t, st, UpsertInput{ID: "doc", Title: "Guide", Content: "Two."})
	if _, err := st.UpdateMemoryConsolidated(ctx, "doc", "Guide", "Three.", nil, 1, 0, nil); err != nil {
		t.Fatal(err)
	}
	revs, err := st.ListRevisions(ctx, "doc", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 || revs[0].Content != "Two." || revs[0].Reason != ReasonRewrite ||
		revs[1].Content != "One." || revs[1].Reason != ReasonOverwrite {
		t.Fatalf("revisions = %+v", revs)
	}
	if revs, err := st.ListRevisions(ctx, "doc", 1); err != nil || len(revs) != 1 {
		t.Fatalf("limit ignored: %d revisions, %v", len(revs), err)
	}
}

func TestTagOrExpiryUpdateArchivesPreviousVersion(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "doc", Content: "One.", Tags: []string{"a"}})
	put(t, st, UpsertInput{ID: "doc", Content: "One.", Tags: []string{"a"}})
	put(t, st, UpsertInput{ID: "doc", Content: "One.", Tags: []string{"b"}})
	put(t, st, UpsertInput{ID: "doc", Content: "One.", Tags: []string{"b"}, ExpiresAt: strPtr("2099-01-01T00:00:00Z")})
	revs, err := st.ListRevisions(ctx, "doc", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 || !slices.Equal(revs[0].Tags, []string{"b"}) || revs[0].ExpiresAt != nil ||
		!slices.Equal(revs[1].Tags, []string{"a"}) || revs[1].Reason != ReasonOverwrite {
		t.Fatalf("revisions = %+v", revs)
	}
}

func TestDeletePurgesArchivedAndReplacedRevisions(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "pruned", Content: "Old relay notes."})
	put(t, st, UpsertInput{ID: "loser", Content: "The relay runs on spare hardware."})
	put(t, st, UpsertInput{ID: "winner", Content: "The relay runs on dedicated hardware."})
	put(t, st, UpsertInput{ID: "bystander", Content: "Unrelated."})
	for id, by := range map[string]string{"pruned": "", "loser": "winner", "bystander": "ghost"} {
		reason := ReasonContradiction
		if by == "" {
			reason = ReasonPrune
		}
		if ok, err := st.ArchiveMemory(ctx, id, reason, by); err != nil || !ok {
			t.Fatalf("ArchiveMemory(%s) = %v, %v", id, ok, err)
		}
	}
	revisions := func(id string) int {
		revs, err := st.ListRevisions(ctx, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(revs)
	}

	mem, ok, err := st.DeleteMemoryReturning(ctx, "pruned")
	if err != nil || !ok || mem.ID != "pruned" || mem.Content != "Old relay notes." {
		t.Fatalf("DeleteMemoryReturning(archived) = %+v, %v, %v", mem, ok, err)
	}
	if n := revisions("pruned"); n != 0 {
		t.Fatalf("%d revisions of a deleted archived memory remain", n)
	}
	if ok, err := st.DeleteMemory(ctx, "pruned"); err != nil || ok {
		t.Fatalf("second delete = %v, %v, want false", ok, err)
	}

	if ok, err := st.DeleteMemory(ctx, "winner"); err != nil || !ok {
		t.Fatalf("DeleteMemory(winner) = %v, %v", ok, err)
	}
	if n := revisions("loser"); n != 0 {
		t.Fatalf("%d revisions of the memory the deleted one replaced remain", n)
	}

	mem, ok, err = st.DeleteMemoryReturning(ctx, "ghost")
	if err != nil || !ok || mem.ID != "ghost" || mem.Bucket != "team" || mem.Scope != "ops" {
		t.Fatalf("DeleteMemoryReturning(revision-only replacer) = %+v, %v, %v", mem, ok, err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memory_revisions"); n != 0 {
		t.Fatalf("%d revisions left", n)
	}
	if ok, err := st.DeleteMemory(ctx, "never-existed"); err != nil || ok {
		t.Fatalf("DeleteMemory(unknown) = %v, %v, want false", ok, err)
	}
}

func TestArchiveMemoryKeepsText(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "stale", Content: "The relay used to run on spare hardware.", Tags: []string{"relay"}})
	if ok, err := st.ArchiveMemory(ctx, "stale", ReasonContradiction, "winner"); err != nil || !ok {
		t.Fatalf("ArchiveMemory = %v, %v", ok, err)
	}
	if ok, err := st.ArchiveMemory(ctx, "stale", ReasonPrune, ""); err != nil || ok {
		t.Fatalf("second ArchiveMemory = %v, %v, want false", ok, err)
	}
	if res := search(t, st, SearchParams{Query: "relay hardware"}); res.Count != 0 {
		t.Fatalf("archived memory still searchable: %v", resultIDs(res))
	}
	for _, id := range []string{"stale", "winner"} {
		revs, err := st.ListRevisions(ctx, id, 10)
		if err != nil || len(revs) != 1 || revs[0].Tags[0] != "relay" || revs[0].Reason != ReasonContradiction {
			t.Fatalf("ListRevisions(%s) = %+v, %v", id, revs, err)
		}
	}
	var invalid *ValidationError
	if _, err := st.ArchiveMemory(ctx, "stale", "whim", ""); !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want ValidationError", err)
	}
}

func TestMergeMemories(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "outage", Title: "Checkout outage", Content: "Orders failed for an hour."})
	put(t, st, UpsertInput{ID: "a", Title: "Relay queue", Content: "The relay queue is bounded.", Tags: []string{"relay"}})
	put(t, st, UpsertInput{ID: "b", Title: "Relay backlog", Content: "relay.depth = 50", OccurredAt: strPtr("2026-02-01")})
	put(t, st, UpsertInput{ID: "c", Title: "Depth", Content: "relay.depth = 40", OccurredAt: strPtr("2026-01-01")})
	put(t, st, UpsertInput{ID: "retired", Content: "Old relay notes."})
	put(t, st, UpsertInput{ID: "b", Title: "Relay backlog", Content: "relay.depth = 50", Supersedes: []string{"retired"}})
	if err := st.AddCausalEdge(ctx, "outage", "b", "causes", "relay backlog"); err != nil {
		t.Fatal(err)
	}

	last := "2026-03-01T00:00:00Z"
	m, err := st.MergeMemories(ctx, "a", "Relay queue", "The relay queue is bounded. relay.depth = 50", []string{"relay"},
		4, 7, &last, []string{"b", "b", "a", "missing"}, ReasonTopicMerge)
	if err != nil {
		t.Fatalf("MergeMemories: %v", err)
	}
	if m.OccurrenceCount != 4 || m.AccessCount != 7 || m.LastAccessedAt == nil || *m.LastAccessedAt != last {
		t.Fatalf("merged counters = %+v", m)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'b'") + count(t, st, "SELECT COUNT(*) FROM memories_fts WHERE memory_id = 'b'"); n != 0 {
		t.Fatal("absorbed memory still stored")
	}
	if n := count(t, st, "SELECT COUNT(*) FROM causal_edges WHERE src_memory_id = 'outage' AND dst_memory_id = 'a'"); n != 1 {
		t.Fatal("causal edge did not move to the survivor")
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'a' AND valid_from = '2026-02-01T00:00:00Z'"); n != 1 {
		t.Fatal("claim lost its original date in the merge")
	}
	for _, id := range []string{"c", "retired"} {
		if got := supersededBy(t, st, id); got != "a" {
			t.Fatalf("%s superseded_by = %q, want a", id, got)
		}
	}
	revs, err := st.ListRevisions(ctx, "a", 10)
	if err != nil || len(revs) != 2 {
		t.Fatalf("ListRevisions = %+v, %v, want both prior texts", revs, err)
	}

	put(t, st, UpsertInput{ID: "mine", Bucket: "personal", Content: "Private."})
	var invalid *ValidationError
	if _, err := st.MergeMemories(ctx, "a", "x", "y", nil, 1, 0, nil, []string{"mine"}, ReasonTopicMerge); !errors.As(err, &invalid) {
		t.Fatalf("cross-bucket merge err = %v, want ValidationError", err)
	}
	if got, err := st.GetMemory(ctx, "a", "", WithNoTrack(true)); err != nil || got.Title != "Relay queue" {
		t.Fatalf("rejected merge changed the survivor: %+v, %v", got, err)
	}
}

func TestDedupMergeNeverChangesAuthority(t *testing.T) {
	st := openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "policy", Title: "Atlas", Content: "atlas.replicas = 3", Authority: "system", OccurredAt: strPtr("2026-01-05")})
	note := put(t, st, UpsertInput{Title: "Atlas", Content: "atlas.replicas = 3\nThe pool is shared with batch jobs.", Authority: "inferred"})
	if note.ID == "policy" {
		t.Fatal("an inferred write merged into a system memory")
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'policy' AND authority = ? AND content = 'atlas.replicas = 3'", authoritySystem); n != 1 {
		t.Fatal("system memory changed")
	}
	if n := count(t, st, "SELECT COUNT(*) FROM claims WHERE memory_id = 'policy' AND authority = ?", authoritySystem); n != 1 {
		t.Fatal("system claim lost its authority")
	}
	put(t, st, UpsertInput{ID: "later", Title: "Atlas later", Content: "atlas.replicas = 5", Authority: "inferred", OccurredAt: strPtr("2026-03-05")})
	if got := supersededBy(t, st, "policy"); got != "" {
		t.Fatalf("system memory superseded by %q", got)
	}

	st = openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "guess", Title: "Atlas", Content: "atlas.replicas = 3\nThe pool is shared with batch jobs.", Authority: "inferred"})
	if res := put(t, st, UpsertInput{Title: "Atlas", Content: "atlas.replicas = 3", Authority: "system"}); res.ID == "guess" {
		t.Fatal("a system write merged into a longer inferred memory")
	}

	st = openTest(t, constantVector)
	put(t, st, UpsertInput{ID: "same", Title: "Atlas", Content: "atlas.replicas = 3", Authority: "inferred"})
	if res := put(t, st, UpsertInput{Title: "Atlas", Content: "atlas.replicas = 3", Authority: "system"}); res.ID != "same" {
		t.Fatalf("identical text created %q", res.ID)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memories WHERE id = 'same' AND authority = ?", authoritySystem); n != 1 {
		t.Fatal("identical text did not keep the higher authority")
	}
}

func TestDeleteSurvivorRemovesAbsorbedHistory(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "Secret v1."})
	put(t, st, UpsertInput{ID: "a", Content: "Secret v2."})
	put(t, st, UpsertInput{ID: "x", Content: "Survivor."})
	if _, err := st.MergeMemories(ctx, "x", "x", "Survivor, merged.", nil, 1, 0, nil, []string{"a"}, ReasonNearDupMerge); err != nil {
		t.Fatal(err)
	}
	put(t, st, UpsertInput{ID: "y", Content: "Second survivor."})
	if _, err := st.MergeMemories(ctx, "y", "y", "Second survivor, merged.", nil, 1, 0, nil, []string{"x"}, ReasonNearDupMerge); err != nil {
		t.Fatal(err)
	}
	revs, err := st.ListRevisions(ctx, "y", 0)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, r := range revs {
		contents = append(contents, r.Content)
	}
	if !slices.Contains(contents, "Secret v1.") {
		t.Fatalf("history of y = %q, missing the absorbed memory's earlier version", contents)
	}
	if ok, err := st.DeleteMemory(ctx, "y"); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if n := count(t, st, "SELECT COUNT(*) FROM memory_revisions"); n != 0 {
		t.Fatalf("%d revisions left after deleting the survivor", n)
	}
}

func TestDeleteKeepsHistoryOfRecreatedMemory(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "Relay limit is 40."})
	put(t, st, UpsertInput{ID: "b", Content: "Relay limit is 60."})
	if ok, err := st.ArchiveMemory(ctx, "a", ReasonContradiction, "b"); err != nil || !ok {
		t.Fatalf("archive: %v %v", ok, err)
	}
	put(t, st, UpsertInput{ID: "a", Content: "Relay limit is 50."})
	if _, err := st.DeleteMemory(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	revs, err := st.ListRevisions(ctx, "a", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 1 || revs[0].Content != "Relay limit is 40." {
		t.Fatalf("live memory's history = %+v", revs)
	}
}

func TestSurvivorKeepsAbsorbedHistoryWhenTheIDIsReused(t *testing.T) {
	ctx := context.Background()
	st := openTest(t, nil)
	put(t, st, UpsertInput{ID: "a", Content: "Relay limit is 40."})
	put(t, st, UpsertInput{ID: "b", Content: "Relay limit is 60."})
	if ok, err := st.ArchiveMemory(ctx, "a", ReasonContradiction, "b"); err != nil || !ok {
		t.Fatalf("archive: %v %v", ok, err)
	}
	put(t, st, UpsertInput{ID: "a", Content: "The garden gate sticks."})
	revs, err := st.ListRevisions(ctx, "b", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 1 || revs[0].Content != "Relay limit is 40." {
		t.Fatalf("survivor's history = %+v", revs)
	}
}
