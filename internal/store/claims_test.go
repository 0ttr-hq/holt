package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestClaimsQuickstartStaleAndConflict(t *testing.T) {
	ctx := context.Background()

	t.Run("later_write_supersedes_with_stale_claims", func(t *testing.T) {
		st, err := Open(":memory:", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		st.SetNowFunc(func() time.Time { return now })

		first, created, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port",
			Content: "The ledger API port is 9100.",
		})
		if err != nil || !created {
			t.Fatalf("first upsert: created=%v err=%v", created, err)
		}

		// Advance clock by 2 seconds for the second write.
		now = now.Add(2 * time.Second)
		second, created, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port update",
			Content: "The ledger API port is 9200 now.",
		})
		if err != nil || !created {
			t.Fatalf("second upsert: created=%v err=%v", created, err)
		}

		// Old memory must remain valid (invalid_at must NOT be set).
		oldMem, err := st.GetMemory(ctx, first.ID, "test", WithNoTrack(true))
		if err != nil {
			t.Fatalf("GetMemory old: %v", err)
		}
		if oldMem.InvalidAt != nil {
			t.Fatalf("expected old memory invalid_at to stay nil, got %v", *oldMem.InvalidAt)
		}

		resp, err := st.Search(ctx, SearchParams{
			Query:   "ledger api port",
			Bucket:  "team",
			Scope:   "ops",
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if resp.Status != "ok" {
			t.Fatalf("status = %q, want ok", resp.Status)
		}
		if len(resp.Conflicts) != 0 {
			t.Fatalf("expected no conflicts, got %+v", resp.Conflicts)
		}
		if resp.Count != 2 {
			t.Fatalf("expected both memories returned, got count=%d", resp.Count)
		}

		var oldRes, newRes *SearchResult
		for i := range resp.Results {
			switch resp.Results[i].ID {
			case first.ID:
				oldRes = &resp.Results[i]
			case second.ID:
				newRes = &resp.Results[i]
			}
		}
		if oldRes == nil || newRes == nil {
			t.Fatalf("missing expected results: got %+v", resp.Results)
		}
		wantStale := []StaleClaim{{
			Slot:         "ledger api.port",
			Value:        "9100",
			CurrentValue: "9200",
			SupersededBy: second.ID,
		}}
		if !slices.Equal(oldRes.StaleClaims, wantStale) {
			t.Fatalf("old stale_claims = %+v, want %+v", oldRes.StaleClaims, wantStale)
		}
		if !oldRes.Superseded || oldRes.SupersededBy != second.ID {
			t.Fatalf("old superseded=%v superseded_by=%q, want true / %q", oldRes.Superseded, oldRes.SupersededBy, second.ID)
		}
		if newRes.Superseded || len(newRes.StaleClaims) != 0 {
			t.Fatalf("new result should not be stale: %+v", newRes)
		}
	})

	t.Run("same_timestamp_produces_conflict", func(t *testing.T) {
		st, err := Open(":memory:", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		st.SetNowFunc(func() time.Time { return fixed })

		first, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port A",
			Content: "The ledger API port is 9100.",
		})
		if err != nil {
			t.Fatalf("first upsert: %v", err)
		}
		second, _, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port B",
			Content: "The ledger API port is 9200 now.",
		})
		if err != nil {
			t.Fatalf("second upsert: %v", err)
		}

		resp, err := st.Search(ctx, SearchParams{
			Query:   "ledger api port",
			Bucket:  "team",
			Scope:   "ops",
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if resp.Status != "conflict" {
			t.Fatalf("status = %q, want conflict", resp.Status)
		}
		if len(resp.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict, got %+v", resp.Conflicts)
		}
		wantConflict := Conflict{
			Slot: "ledger api.port",
			Values: []ConflictValue{
				{Value: "9100", MemoryID: first.ID},
				{Value: "9200", MemoryID: second.ID},
			},
		}
		if resp.Conflicts[0].Slot != wantConflict.Slot || !slices.Equal(resp.Conflicts[0].Values, wantConflict.Values) {
			t.Fatalf("conflict = %+v, want %+v", resp.Conflicts[0], wantConflict)
		}
	})

	t.Run("quickstart_with_embeddings_does_not_dedup_changed_value", func(t *testing.T) {
		emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
			return []float64{1.0, 0.0, 0.0}, nil
		}}
		st, err := Open(":memory:", emb)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		first, c1, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port",
			Content: "The ledger API port is 9100.",
			ValidAt: strPtr("2026-06-01T12:00:00Z"),
		})
		if err != nil || !c1 {
			t.Fatalf("first upsert: created=%v err=%v", c1, err)
		}
		second, c2, err := st.UpsertMemory(ctx, UpsertInput{
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port",
			Content: "The ledger API port is 9200 now.",
			ValidAt: strPtr("2026-06-01T12:01:00Z"),
		})
		if err != nil || !c2 || second.Deduplicated || second.ID == first.ID {
			t.Fatalf("expected changed claim value to create new memory, got created=%v res=%+v err=%v", c2, second, err)
		}

		resp, err := st.Search(ctx, SearchParams{
			Query:   "ledger api port",
			Bucket:  "team",
			Scope:   "ops",
			Limit:   10,
			NoTrack: true,
		})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if resp.Status != "ok" {
			t.Fatalf("status = %q, want ok", resp.Status)
		}
		var foundOld bool
		for _, r := range resp.Results {
			if r.ID == first.ID {
				foundOld = true
				if len(r.StaleClaims) != 1 || r.StaleClaims[0].Slot != "ledger api.port" ||
					r.StaleClaims[0].Value != "9100" || r.StaleClaims[0].CurrentValue != "9200" ||
					r.StaleClaims[0].SupersededBy != second.ID {
					t.Fatalf("unexpected stale_claims on old memory: %+v", r.StaleClaims)
				}
			}
		}
		if !foundOld {
			t.Fatalf("expected old memory %q in search results", first.ID)
		}
	})
}

func TestClaimsTransitionAndPartialSupersession(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return fixed })

	// Explicit transition beats earlier value even at identical timestamp.
	base, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "base",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Atlas config",
		Content: "atlas.timeout is 30s.\natlas.retries is 3.",
	})
	if err != nil {
		t.Fatalf("base upsert: %v", err)
	}
	trans, _, err := st.UpsertMemory(ctx, UpsertInput{
		ID:      "trans",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Atlas timeout update",
		Content: "atlas.timeout was raised from 30s to 90s.",
	})
	if err != nil {
		t.Fatalf("trans upsert: %v", err)
	}

	resp, err := st.Search(ctx, SearchParams{
		Query:   "atlas timeout",
		Bucket:  "team",
		Scope:   "ops",
		Limit:   10,
		NoTrack: true,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if resp.Status != "ok" {
		t.Fatalf("status = %q, want ok", resp.Status)
	}
	var baseRes *SearchResult
	for i := range resp.Results {
		if resp.Results[i].ID == base.ID {
			baseRes = &resp.Results[i]
		}
	}
	if baseRes == nil {
		t.Fatalf("expected base memory in results")
	}
	if len(baseRes.StaleClaims) != 1 || baseRes.StaleClaims[0].SupersededBy != trans.ID {
		t.Fatalf("expected 1 stale claim superseded by trans, got %+v", baseRes.StaleClaims)
	}
	// base still has a live claim (atlas.retries = 3), so Superseded must be false.
	if baseRes.Superseded {
		t.Fatalf("expected Superseded=false when another live claim remains on memory")
	}
}

func TestDeleteMemoryClearsStaleAndConflictClaims(t *testing.T) {
	ctx := context.Background()

	t.Run("delete_winner_clears_stale", func(t *testing.T) {
		st, err := Open(":memory:", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		first, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "m1",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port",
			Content: "The ledger API port is 9100.",
			ValidAt: strPtr("2026-06-01T12:00:00Z"),
		})
		if err != nil {
			t.Fatalf("m1: %v", err)
		}
		second, _, err := st.UpsertMemory(ctx, UpsertInput{
			ID:      "m2",
			Bucket:  "team",
			Scope:   "ops",
			Title:   "Ledger API port",
			Content: "The ledger API port is 9200 now.",
			ValidAt: strPtr("2026-06-01T12:05:00Z"),
		})
		if err != nil {
			t.Fatalf("m2: %v", err)
		}

		// Verify m1 is stale before deletion.
		before, err := st.Search(ctx, SearchParams{Query: "ledger api port", NoTrack: true})
		if err != nil {
			t.Fatalf("Search before delete: %v", err)
		}
		foundStale := false
		for _, r := range before.Results {
			if r.ID == first.ID && len(r.StaleClaims) == 1 && r.Superseded {
				foundStale = true
			}
		}
		if !foundStale {
			t.Fatalf("expected m1 to be stale before deleting m2: %+v", before.Results)
		}

		// Delete winner m2 -> m1 should clear stale_claims and superseded.
		deleted, err := st.DeleteMemory(ctx, second.ID)
		if err != nil || !deleted {
			t.Fatalf("DeleteMemory(m2): deleted=%v err=%v", deleted, err)
		}

		after, err := st.Search(ctx, SearchParams{Query: "ledger api port", NoTrack: true})
		if err != nil {
			t.Fatalf("Search after delete: %v", err)
		}
		if after.Status != "ok" || after.Count != 1 {
			t.Fatalf("after delete: status=%q count=%d", after.Status, after.Count)
		}
		if after.Results[0].Superseded || len(after.Results[0].StaleClaims) != 0 {
			t.Fatalf("expected stale markers cleared on surviving memory, got %+v", after.Results[0])
		}
	})

	t.Run("delete_peer_clears_conflict", func(t *testing.T) {
		st, err := Open(":memory:", nil)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		ts := strPtr("2026-06-01T12:00:00Z")
		_, _, err = st.UpsertMemory(ctx, UpsertInput{
			ID: "c1", Bucket: "team", Scope: "ops",
			Title: "Ledger API port", Content: "The ledger API port is 9100.", ValidAt: ts,
		})
		if err != nil {
			t.Fatalf("c1: %v", err)
		}
		_, _, err = st.UpsertMemory(ctx, UpsertInput{
			ID: "c2", Bucket: "team", Scope: "ops",
			Title: "Ledger API port", Content: "The ledger API port is 9200 now.", ValidAt: ts,
		})
		if err != nil {
			t.Fatalf("c2: %v", err)
		}

		before, err := st.Search(ctx, SearchParams{Query: "ledger api port", NoTrack: true})
		if err != nil || before.Status != "conflict" {
			t.Fatalf("expected conflict before delete, got status=%q err=%v", before.Status, err)
		}

		if _, err := st.DeleteMemory(ctx, "c2"); err != nil {
			t.Fatalf("DeleteMemory(c2): %v", err)
		}

		after, err := st.Search(ctx, SearchParams{Query: "ledger api port", NoTrack: true})
		if err != nil {
			t.Fatalf("Search after delete: %v", err)
		}
		if after.Status != "ok" || len(after.Conflicts) != 0 {
			t.Fatalf("expected conflict cleared after delete, got status=%q conflicts=%+v", after.Status, after.Conflicts)
		}
	})
}

func TestRevisionsArchivedOnOverwriteAndDedupMerge(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if st.SchemaVersion() != 9 {
		t.Fatalf("SchemaVersion() = %d, want 9", st.SchemaVersion())
	}

	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "rev-1", Bucket: "team", Scope: "ops",
		Title: "Runbook v1", Content: "Step 1: drain connections.", Tags: []string{"ops"},
	})
	if err != nil {
		t.Fatalf("v1 upsert: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "rev-1", Bucket: "team", Scope: "ops",
		Title: "Runbook v2", Content: "Step 1: drain connections and pause queues.", Tags: []string{"ops"},
	})
	if err != nil {
		t.Fatalf("v2 upsert: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, UpsertInput{
		ID: "rev-1", Bucket: "team", Scope: "ops",
		Title: "Runbook v3", Content: "Step 1: drain, pause queues, then restart.", Tags: []string{"ops", "prod"},
	})
	if err != nil {
		t.Fatalf("v3 upsert: %v", err)
	}

	revs, err := st.ListRevisions(ctx, "rev-1", 0)
	if err != nil {
		t.Fatalf("ListRevisions: %v", err)
	}
	if len(revs) != 2 {
		t.Fatalf("expected 2 revisions, got %d: %+v", len(revs), revs)
	}
	// Newest first.
	if revs[0].Title != "Runbook v2" || revs[0].Reason != ReasonOverwrite {
		t.Fatalf("revs[0] = %+v, want Runbook v2 / overwrite", revs[0])
	}
	if revs[1].Title != "Runbook v1" || revs[1].Reason != ReasonOverwrite {
		t.Fatalf("revs[1] = %+v, want Runbook v1 / overwrite", revs[1])
	}

	limited, err := st.ListRevisions(ctx, "rev-1", 1)
	if err != nil {
		t.Fatalf("ListRevisions limit=1: %v", err)
	}
	if len(limited) != 1 || limited[0].Title != "Runbook v2" {
		t.Fatalf("limited revisions = %+v, want single Runbook v2", limited)
	}

	// Dedup merge also archives the losing text.
	emb := mockEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}
	stEmb, err := Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open emb: %v", err)
	}
	defer stEmb.Close()

	first, _, err := stEmb.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "ops",
		Title: "Relay drain", Content: "Drain the relay before any restart, then wait.",
	})
	if err != nil {
		t.Fatalf("first dedup upsert: %v", err)
	}
	_, _, err = stEmb.UpsertMemory(ctx, UpsertInput{
		Bucket: "team", Scope: "ops",
		Title: "Drain note", Content: "Always drain first.",
	})
	if err != nil {
		t.Fatalf("second dedup upsert: %v", err)
	}

	mergeRevs, err := stEmb.ListRevisions(ctx, first.ID, 50)
	if err != nil {
		t.Fatalf("ListRevisions merge: %v", err)
	}
	if len(mergeRevs) != 1 || mergeRevs[0].Reason != ReasonDedupMerge || mergeRevs[0].SupersededBy != first.ID {
		t.Fatalf("unexpected dedup_merge revisions: %+v", mergeRevs)
	}
}
