package store

import (
	"context"
	"errors"
	"testing"
)

type staticEmbedder struct {
	vec []float64
}

func (e staticEmbedder) Embed(_ context.Context, _ string) ([]float64, error) {
	return e.vec, nil
}

func TestAuditLogLifecycleEvents(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 1. Create
	created, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "mem-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Deploy runbook",
		Content:       "Run docker compose up -d.",
		Tags:          []string{"deploy", "ops"},
		SourceHarness: "claude",
		Caller:        "hermes",
	})
	if err != nil || !isNew {
		t.Fatalf("UpsertMemory create: res=%+v created=%v err=%v", created, isNew, err)
	}

	// 2. Update
	updated, isNew, err := st.UpsertMemory(ctx, UpsertInput{
		ID:            "mem-1",
		Bucket:        "team",
		Scope:         "ops",
		Title:         "Deploy runbook v2",
		Content:       "Run terraform apply then docker compose up -d.",
		Tags:          []string{"deploy", "terraform"},
		SourceHarness: "claude",
		Caller:        "athena",
	})
	if err != nil || isNew {
		t.Fatalf("UpsertMemory update: res=%+v created=%v err=%v", updated, isNew, err)
	}
	if updated.BeforeTitle != "Deploy runbook" || updated.BeforeContent != "Run docker compose up -d." {
		t.Fatalf("unexpected before-state on UpsertResult: %+v", updated)
	}

	// 3. Get
	if _, err := st.GetMemory(ctx, "mem-1", "reader-1"); err != nil {
		t.Fatalf("GetMemory: %v", err)
	}

	// 4. BatchGet
	batchRes, err := st.BatchGetMemories(ctx, []string{"mem-1", "missing-id"}, "batch-reader")
	if err != nil || batchRes.Count != 1 {
		t.Fatalf("BatchGetMemories: res=%+v err=%v", batchRes, err)
	}

	// 5. Search (with result)
	searchRes, err := st.Search(ctx, SearchParams{
		Query:  "terraform deploy",
		Bucket: "team",
		Scope:  "ops",
		Limit:  10,
		Caller: "searcher-1",
	})
	if err != nil || searchRes.Count != 1 {
		t.Fatalf("Search: res=%+v err=%v", searchRes, err)
	}

	// 6. Search (zero results)
	emptySearch, err := st.Search(ctx, SearchParams{
		Query:  "nonexistenttokenxyz",
		Bucket: "team",
		Caller: "searcher-2",
	})
	if err != nil || emptySearch.Count != 0 {
		t.Fatalf("Search empty: res=%+v err=%v", emptySearch, err)
	}

	// 7. Distill update
	if _, err := st.UpdateMemoryConsolidated(
		ctx,
		"mem-1",
		"Deploy runbook consolidated",
		"Consolidated terraform + docker deploy.",
		[]string{"deploy"},
		3,
		4,
		nil,
	); err != nil {
		t.Fatalf("UpdateMemoryConsolidated: %v", err)
	}

	// 8. Delete
	deletedMem, deleted, err := st.DeleteMemoryReturning(ctx, "mem-1", "cleaner")
	if err != nil || !deleted || deletedMem.Title != "Deploy runbook consolidated" {
		t.Fatalf("DeleteMemoryReturning: mem=%+v deleted=%v err=%v", deletedMem, deleted, err)
	}

	// Query all audit entries and verify each event type.
	resp, err := st.QueryAuditLog(ctx, AuditQueryParams{Limit: 50})
	if err != nil {
		t.Fatalf("QueryAuditLog: %v", err)
	}
	if resp.Total != 8 || resp.Count != 8 {
		t.Fatalf("expected 8 audit entries, got total=%d count=%d entries=%+v", resp.Total, resp.Count, resp.Entries)
	}

	byType := make(map[string][]AuditEntry)
	for _, e := range resp.Entries {
		byType[e.EventType] = append(byType[e.EventType], e)
		if e.CreatedAt == "" {
			t.Fatalf("expected non-empty created_at on %+v", e)
		}
		if e.ResultIDs == nil {
			t.Fatalf("expected non-nil ResultIDs slice on %+v", e)
		}
		if e.Metadata == nil {
			t.Fatalf("expected non-nil Metadata map on %+v", e)
		}
	}

	// Verify create
	createEvt := byType["create"][0]
	if createEvt.MemoryID != "mem-1" || createEvt.Caller != "hermes" ||
		createEvt.BeforeTitle != "" || createEvt.BeforeContent != "" ||
		createEvt.AfterTitle != "Deploy runbook" || createEvt.AfterContent != "Run docker compose up -d." ||
		createEvt.Bucket != "team" || createEvt.Scope != "ops" {
		t.Fatalf("unexpected create audit entry: %+v", createEvt)
	}

	// Verify update
	updateEvt := byType["update"][0]
	if updateEvt.MemoryID != "mem-1" || updateEvt.Caller != "athena" ||
		updateEvt.BeforeTitle != "Deploy runbook" || updateEvt.BeforeContent != "Run docker compose up -d." ||
		updateEvt.AfterTitle != "Deploy runbook v2" || updateEvt.AfterContent != "Run terraform apply then docker compose up -d." {
		t.Fatalf("unexpected update audit entry: %+v", updateEvt)
	}

	// Verify get
	getEvt := byType["get"][0]
	if getEvt.MemoryID != "mem-1" || getEvt.Caller != "reader-1" || getEvt.Bucket != "team" || getEvt.Scope != "ops" {
		t.Fatalf("unexpected get audit entry: %+v", getEvt)
	}

	// Verify batch_get
	batchEvt := byType["batch_get"][0]
	if batchEvt.Caller != "batch-reader" || batchEvt.ResultCount != 1 ||
		len(batchEvt.ResultIDs) != 1 || batchEvt.ResultIDs[0] != "mem-1" || batchEvt.Bucket != "team" {
		t.Fatalf("unexpected batch_get audit entry: %+v", batchEvt)
	}

	// Verify searches (newest first -> searcher-2 first, searcher-1 second)
	if len(byType["search"]) != 2 {
		t.Fatalf("expected 2 search audit entries, got %d", len(byType["search"]))
	}
	var hitSearch, missSearch AuditEntry
	for _, se := range byType["search"] {
		if se.Caller == "searcher-1" {
			hitSearch = se
		} else if se.Caller == "searcher-2" {
			missSearch = se
		}
	}
	if hitSearch.Query != "terraform deploy" || hitSearch.ResultCount != 1 ||
		len(hitSearch.ResultIDs) != 1 || hitSearch.ResultIDs[0] != "mem-1" ||
		hitSearch.Bucket != "team" || hitSearch.Scope != "ops" {
		t.Fatalf("unexpected hit search audit entry: %+v", hitSearch)
	}
	if missSearch.Query != "nonexistenttokenxyz" || missSearch.ResultCount != 0 || len(missSearch.ResultIDs) != 0 {
		t.Fatalf("unexpected empty search audit entry: %+v", missSearch)
	}

	// Verify distill_update
	distillEvt := byType["distill_update"][0]
	if distillEvt.MemoryID != "mem-1" ||
		distillEvt.BeforeTitle != "Deploy runbook v2" ||
		distillEvt.BeforeContent != "Run terraform apply then docker compose up -d." ||
		distillEvt.AfterTitle != "Deploy runbook consolidated" ||
		distillEvt.AfterContent != "Consolidated terraform + docker deploy." {
		t.Fatalf("unexpected distill_update audit entry: %+v", distillEvt)
	}

	// Verify delete
	deleteEvt := byType["delete"][0]
	if deleteEvt.MemoryID != "mem-1" || deleteEvt.Caller != "cleaner" ||
		deleteEvt.BeforeTitle != "Deploy runbook consolidated" ||
		deleteEvt.BeforeContent != "Consolidated terraform + docker deploy." ||
		deleteEvt.AfterTitle != "" || deleteEvt.AfterContent != "" ||
		deleteEvt.Bucket != "team" || deleteEvt.Scope != "ops" {
		t.Fatalf("unexpected delete audit entry: %+v", deleteEvt)
	}
}

func TestAuditLogDedupMerge(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", staticEmbedder{vec: []float64{1, 0, 0, 0}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	first, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "infra",
		Title:   "Original note",
		Content: "Short note.",
		Tags:    []string{"a"},
		Caller:  "agent-1",
	})
	if err != nil || !created {
		t.Fatalf("first upsert: res=%+v created=%v err=%v", first, created, err)
	}

	merged, created, err := st.UpsertMemory(ctx, UpsertInput{
		Bucket:  "team",
		Scope:   "infra",
		Title:   "Expanded note",
		Content: "Much longer expanded note with extra details.",
		Tags:    []string{"b"},
		Caller:  "agent-2",
	})
	if err != nil || created || !merged.Deduplicated || merged.ID != first.ID {
		t.Fatalf("expected dedup merge, got res=%+v created=%v err=%v", merged, created, err)
	}

	resp, err := st.QueryAuditLog(ctx, AuditQueryParams{EventTypes: []string{"dedup_merge"}})
	if err != nil {
		t.Fatalf("QueryAuditLog: %v", err)
	}
	if resp.Total != 1 || resp.Count != 1 {
		t.Fatalf("expected 1 dedup_merge entry, got %+v", resp)
	}
	e := resp.Entries[0]
	if e.MemoryID != first.ID || e.Caller != "agent-2" ||
		e.BeforeTitle != "Original note" || e.BeforeContent != "Short note." ||
		e.AfterTitle != "Expanded note" || e.AfterContent != "Much longer expanded note with extra details." ||
		e.Metadata["deduplicated"] != true {
		t.Fatalf("unexpected dedup_merge audit entry: %+v", e)
	}
}

func TestAuditLogNoTrackSuppressesReadsOnly(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if _, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "nt-1",
		Bucket:  "personal",
		Scope:   "notes",
		Title:   "Secret note",
		Content: "Alpha beta gamma.",
		Caller:  "writer",
	}); err != nil {
		t.Fatalf("UpsertMemory: %v", err)
	}

	// Reads with NoTrack should NOT create audit entries.
	if _, err := st.GetMemory(ctx, "nt-1", "silent-reader", WithNoTrack(true)); err != nil {
		t.Fatalf("GetMemory noTrack: %v", err)
	}
	if _, err := st.BatchGetMemories(ctx, []string{"nt-1"}, "silent-batch", WithNoTrack(true)); err != nil {
		t.Fatalf("BatchGetMemories noTrack: %v", err)
	}
	if _, err := st.Search(ctx, SearchParams{
		Query:   "alpha beta",
		Caller:  "silent-search",
		NoTrack: true,
	}); err != nil {
		t.Fatalf("Search noTrack: %v", err)
	}

	resp, err := st.QueryAuditLog(ctx, AuditQueryParams{})
	if err != nil {
		t.Fatalf("QueryAuditLog: %v", err)
	}
	if resp.Total != 1 || resp.Entries[0].EventType != "create" {
		t.Fatalf("expected only create audit entry when reads use NoTrack, got %+v", resp.Entries)
	}
}

func TestQueryAuditLogFiltersAndPagination(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Insert deterministic audit rows with explicit timestamps.
	entries := []AuditEntry{
		{EventType: "create", MemoryID: "m1", Caller: "hermes", Bucket: "team", Scope: "ops", AfterTitle: "T1", CreatedAt: "2026-01-01T10:00:00Z"},
		{EventType: "get", MemoryID: "m1", Caller: "hermes", Bucket: "team", Scope: "ops", CreatedAt: "2026-01-02T10:00:00Z"},
		{EventType: "update", MemoryID: "m1", Caller: "athena", Bucket: "team", Scope: "ops", BeforeTitle: "T1", AfterTitle: "T1v2", CreatedAt: "2026-01-03T10:00:00Z"},
		{EventType: "create", MemoryID: "m2", Caller: "athena", Bucket: "personal", Scope: "notes", AfterTitle: "T2", CreatedAt: "2026-01-04T10:00:00Z"},
		{EventType: "search", Caller: "hermes", Query: "ops", ResultIDs: []string{"m1"}, ResultCount: 1, Bucket: "team", CreatedAt: "2026-01-05T10:00:00Z"},
		{EventType: "delete", MemoryID: "m2", Caller: "hermes", Bucket: "personal", Scope: "notes", BeforeTitle: "T2", CreatedAt: "2026-01-06T10:00:00Z"},
	}
	for _, e := range entries {
		st.logAudit(ctx, e)
	}

	// Filter by caller
	res, err := st.QueryAuditLog(ctx, AuditQueryParams{Caller: "athena"})
	if err != nil || res.Total != 2 || res.Count != 2 {
		t.Fatalf("caller filter: res=%+v err=%v", res, err)
	}

	// Filter by multiple event types
	res, err = st.QueryAuditLog(ctx, AuditQueryParams{EventTypes: []string{"create", "delete"}})
	if err != nil || res.Total != 3 || res.Count != 3 {
		t.Fatalf("event_types filter: res=%+v err=%v", res, err)
	}

	// Filter by memory_id (matches memory_id column AND result_ids JSON array)
	res, err = st.QueryAuditLog(ctx, AuditQueryParams{MemoryID: "m1"})
	if err != nil || res.Total != 4 || res.Count != 4 {
		t.Fatalf("memory_id filter: res=%+v err=%v", res, err)
	}

	// Filter by bucket (team vs personal scoping)
	res, err = st.QueryAuditLog(ctx, AuditQueryParams{Bucket: "personal"})
	if err != nil || res.Total != 2 {
		t.Fatalf("bucket=personal filter: res=%+v err=%v", res, err)
	}
	for _, e := range res.Entries {
		if e.Bucket != "personal" {
			t.Fatalf("expected only personal entries, got %+v", e)
		}
	}

	// Filter by time range (since & until)
	res, err = st.QueryAuditLog(ctx, AuditQueryParams{
		Since: "2026-01-02T00:00:00Z",
		Until: "2026-01-04T23:59:59Z",
	})
	if err != nil || res.Total != 3 || res.Count != 3 {
		t.Fatalf("time range filter: res=%+v err=%v", res, err)
	}
	// Newest first ordering
	if res.Entries[0].CreatedAt != "2026-01-04T10:00:00Z" || res.Entries[2].CreatedAt != "2026-01-02T10:00:00Z" {
		t.Fatalf("unexpected ordering: %+v", res.Entries)
	}

	// Pagination (limit + offset)
	page1, err := st.QueryAuditLog(ctx, AuditQueryParams{Limit: 2, Offset: 0})
	if err != nil || page1.Total != 6 || page1.Count != 2 || page1.Limit != 2 || page1.Offset != 0 {
		t.Fatalf("page1: res=%+v err=%v", page1, err)
	}
	page2, err := st.QueryAuditLog(ctx, AuditQueryParams{Limit: 2, Offset: 2})
	if err != nil || page2.Total != 6 || page2.Count != 2 || page2.Entries[0].ID == page1.Entries[0].ID {
		t.Fatalf("page2: res=%+v err=%v", page2, err)
	}

	// Limit clamping to max 500
	clamped, err := st.QueryAuditLog(ctx, AuditQueryParams{Limit: 9999})
	if err != nil || clamped.Limit != 500 {
		t.Fatalf("expected limit clamped to 500, got %+v err=%v", clamped, err)
	}

	// Validation errors
	var valErr *ValidationError
	if _, err := st.QueryAuditLog(ctx, AuditQueryParams{Bucket: "invalid"}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid bucket, got %v", err)
	}
	if _, err := st.QueryAuditLog(ctx, AuditQueryParams{Since: "not-a-time"}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid since, got %v", err)
	}
	if _, err := st.QueryAuditLog(ctx, AuditQueryParams{Until: "not-a-time"}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for invalid until, got %v", err)
	}
	if _, err := st.QueryAuditLog(ctx, AuditQueryParams{Offset: -1}); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for negative offset, got %v", err)
	}
}

func TestAccessFrequencyAndTopAccessedMemories(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	rows := []AuditEntry{
		{EventType: "create", MemoryID: "m1", Bucket: "team", CreatedAt: "2026-01-01T10:00:00Z"},
		{EventType: "get", MemoryID: "m1", Bucket: "team", CreatedAt: "2026-01-02T10:00:00Z"},
		{EventType: "get", MemoryID: "m1", Bucket: "team", CreatedAt: "2026-01-05T10:00:00Z"},
		{EventType: "create", MemoryID: "m2", Bucket: "team", CreatedAt: "2026-01-04T10:00:00Z"},
		{EventType: "get", MemoryID: "m2", Bucket: "team", CreatedAt: "2026-01-06T10:00:00Z"},
		{EventType: "create", MemoryID: "m3", Bucket: "personal", CreatedAt: "2026-01-03T10:00:00Z"},
		{EventType: "get", MemoryID: "m3", Bucket: "personal", CreatedAt: "2026-01-03T11:00:00Z"},
		{EventType: "get", MemoryID: "m3", Bucket: "personal", CreatedAt: "2026-01-03T12:00:00Z"},
		{EventType: "get", MemoryID: "m3", Bucket: "personal", CreatedAt: "2026-01-03T13:00:00Z"},
		// Search event with result_ids — counts toward m1 and m2 via json_each unpacking.
		{EventType: "search", MemoryID: "", Bucket: "team", Query: "test", ResultIDs: []string{"m1", "m2"}, ResultCount: 2, CreatedAt: "2026-01-07T10:00:00Z"},
		// Search event with no results — should not add any counts.
		{EventType: "search", MemoryID: "", Bucket: "team", Query: "nothing", ResultIDs: []string{}, ResultCount: 0, CreatedAt: "2026-01-07T11:00:00Z"},
		// batch_get event with result_ids — counts toward m1 and m3.
		{EventType: "batch_get", MemoryID: "", Bucket: "team", ResultIDs: []string{"m1", "m3"}, ResultCount: 2, CreatedAt: "2026-01-08T10:00:00Z"},
	}
	for _, r := range rows {
		st.logAudit(ctx, r)
	}

	// AccessFrequency counts get, search (via result_ids), and batch_get (via result_ids), not creates.
	// m1: 2 gets + 1 search result + 1 batch_get result = 4
	freq1, err := st.AccessFrequency(ctx, "m1")
	if err != nil || freq1 != 4 {
		t.Fatalf("AccessFrequency(m1) = %d, err=%v; want 4", freq1, err)
	}
	// m2: 1 get + 1 search result = 2
	freq2, err := st.AccessFrequency(ctx, "m2")
	if err != nil || freq2 != 2 {
		t.Fatalf("AccessFrequency(m2) = %d, err=%v; want 2", freq2, err)
	}
	// m3: 3 gets + 1 batch_get result = 4
	freq3, err := st.AccessFrequency(ctx, "m3")
	if err != nil || freq3 != 4 {
		t.Fatalf("AccessFrequency(m3) = %d, err=%v; want 4", freq3, err)
	}
	freqMissing, err := st.AccessFrequency(ctx, "does-not-exist")
	if err != nil || freqMissing != 0 {
		t.Fatalf("AccessFrequency(missing) = %d, err=%v; want 0", freqMissing, err)
	}

	// All buckets: m1=4, m3=4, m2=2 (gets + search/batch_get result_ids)
	topAll, err := st.TopAccessedMemories(ctx, "", 10, "")
	if err != nil {
		t.Fatalf("TopAccessedMemories all: %v", err)
	}
	if len(topAll) != 3 {
		t.Fatalf("expected 3 memories, got %+v", topAll)
	}
	// m1 and m3 both have 4 accesses; m1 last_access is 2026-01-08 (batch_get), m3 last_access is 2026-01-08 (batch_get)
	// but m3 last_access from get is 2026-01-03T13:00, while m1 also appears in the 2026-01-08 batch_get.
	// Both have last_access 2026-01-08T10:00:00Z, so ASC mid breaks the tie: m1 < m3.
	if topAll[0].MemoryID != "m1" || topAll[0].AccessCount != 4 ||
		topAll[1].MemoryID != "m3" || topAll[1].AccessCount != 4 ||
		topAll[2].MemoryID != "m2" || topAll[2].AccessCount != 2 {
		t.Fatalf("unexpected topAll ranking: %+v", topAll)
	}

	// Team bucket only with limit: m1 has 4 (2 get + 1 search + 1 batch_get)
	topTeam, err := st.TopAccessedMemories(ctx, "team", 1, "")
	if err != nil {
		t.Fatalf("TopAccessedMemories team: %v", err)
	}
	if len(topTeam) != 1 || topTeam[0].MemoryID != "m1" || topTeam[0].AccessCount != 4 {
		t.Fatalf("unexpected topTeam: %+v", topTeam)
	}

	// With since filter (only events >= 2026-01-04)
	// m1: 1 get(Jan5) + 1 search(Jan7) + 1 batch_get(Jan8) = 3
	// m2: 1 get(Jan6) + 1 search(Jan7) = 2
	// m3: 1 batch_get(Jan8) = 1
	topRecent, err := st.TopAccessedMemories(ctx, "", 10, "2026-01-04T00:00:00Z")
	if err != nil {
		t.Fatalf("TopAccessedMemories since: %v", err)
	}
	if len(topRecent) != 3 {
		t.Fatalf("unexpected topRecent count: %+v", topRecent)
	}
	if topRecent[0].MemoryID != "m1" || topRecent[0].AccessCount != 3 ||
		topRecent[1].MemoryID != "m2" || topRecent[1].AccessCount != 2 ||
		topRecent[2].MemoryID != "m3" || topRecent[2].AccessCount != 1 {
		t.Fatalf("unexpected topRecent: %+v", topRecent)
	}

	// Validation errors
	var valErr *ValidationError
	if _, err := st.TopAccessedMemories(ctx, "bogus", 10, ""); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for bogus bucket, got %v", err)
	}
	if _, err := st.TopAccessedMemories(ctx, "", 10, "bad-ts"); !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError for bad since, got %v", err)
	}
}

func TestAuditInsertFailureDoesNotFailPrimaryOperation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Drop audit_log to force every audit insert to fail.
	if _, err := st.DB().Exec("DROP TABLE audit_log"); err != nil {
		t.Fatalf("drop audit_log: %v", err)
	}

	res, created, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "resilient-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Still works",
		Content: "Audit failure must not break writes.",
		Caller:  "tester",
	})
	if err != nil || !created || res.ID != "resilient-1" {
		t.Fatalf("UpsertMemory should succeed despite audit failure: res=%+v created=%v err=%v", res, created, err)
	}

	if _, err := st.GetMemory(ctx, "resilient-1", "tester"); err != nil {
		t.Fatalf("GetMemory should succeed despite audit failure: %v", err)
	}
	if _, err := st.BatchGetMemories(ctx, []string{"resilient-1"}, "tester"); err != nil {
		t.Fatalf("BatchGetMemories should succeed despite audit failure: %v", err)
	}
	if _, err := st.Search(ctx, SearchParams{Query: "works", Caller: "tester"}); err != nil {
		t.Fatalf("Search should succeed despite audit failure: %v", err)
	}
	if _, err := st.UpdateMemoryConsolidated(ctx, "resilient-1", "Updated", "Consolidated content", []string{"a"}, 2, 3, nil); err != nil {
		t.Fatalf("UpdateMemoryConsolidated should succeed despite audit failure: %v", err)
	}
	if _, deleted, err := st.DeleteMemoryReturning(ctx, "resilient-1", "tester"); err != nil || !deleted {
		t.Fatalf("DeleteMemoryReturning should succeed despite audit failure: deleted=%v err=%v", deleted, err)
	}
}
