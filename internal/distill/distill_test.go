package distill

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

type stubEmbedder struct {
	fn func(ctx context.Context, text string) ([]float64, error)
}

func (s stubEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	return s.fn(ctx, text)
}

type stubLLM struct {
	fn func(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

func (s stubLLM) GenerateJSON(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	return s.fn(ctx, systemPrompt, userPrompt)
}

func TestNormalizeOllamaURLAndExtractJSON(t *testing.T) {
	cases := []struct {
		in   string
		base string
	}{
		{"http://127.0.0.1:11434", "http://127.0.0.1:11434"},
		{"http://127.0.0.1:11434/", "http://127.0.0.1:11434"},
		{"http://127.0.0.1:11434/api/embed", "http://127.0.0.1:11434"},
		{"http://127.0.0.1:11434/api/chat", "http://127.0.0.1:11434"},
		{"http://127.0.0.1:11434/api/generate", "http://127.0.0.1:11434"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeOllamaBaseURL(tc.in); got != tc.base {
			t.Fatalf("NormalizeOllamaBaseURL(%q) = %q, want %q", tc.in, got, tc.base)
		}
	}
	if got := EmbedEndpointFromURL("http://ollama.example.local:11434"); got != "http://ollama.example.local:11434/api/embed" {
		t.Fatalf("unexpected embed endpoint: %q", got)
	}

	rawThink := "<think>let me reason about this</think>\n```json\n{\"ok\": true}\n```"
	if got := ExtractJSON(rawThink); got != `{"ok": true}` {
		t.Fatalf("ExtractJSON(think+fence) = %q", got)
	}

	rawProse := "Here is the JSON result:\n{\"a\": 1, \"b\": [2, 3]}\nHope that helps!"
	if got := ExtractJSON(rawProse); got != `{"a": 1, "b": [2, 3]}` {
		t.Fatalf("ExtractJSON(prose) = %q", got)
	}
}

func TestOllamaClientChatAndGenerateEndpoints(t *testing.T) {
	var seenPaths []string
	var seenThink []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		var reqBody struct {
			Think *bool `json:"think"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Errorf("decode request body for %s: %v", r.URL.Path, err)
		}
		if reqBody.Think == nil {
			t.Errorf("expected explicit think field in request to %s", r.URL.Path)
		} else {
			seenThink = append(seenThink, *reqBody.Think)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/chat":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"message": map[string]any{
					"content": "<think>plan</think>{\"mode\":\"chat\"}",
				},
			})
		case "/api/generate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response": "```json\n{\"mode\":\"generate\"}\n```",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	chatClient := NewOllamaClient(srv.URL, DefaultModel, 2*time.Second)
	got, err := chatClient.GenerateJSON(context.Background(), "sys", "usr")
	if err != nil || got != `{"mode":"chat"}` {
		t.Fatalf("chat GenerateJSON got=%q err=%v", got, err)
	}

	genClient := NewOllamaClient(srv.URL+"/api/generate", DefaultModel, 2*time.Second)
	got, err = genClient.GenerateJSON(context.Background(), "sys", "usr")
	if err != nil || got != `{"mode":"generate"}` {
		t.Fatalf("generate GenerateJSON got=%q err=%v", got, err)
	}

	if !slices.Equal(seenPaths, []string{"/api/chat", "/api/generate"}) {
		t.Fatalf("unexpected endpoint paths: %v", seenPaths)
	}
	if !slices.Equal(seenThink, []bool{false, false}) {
		t.Fatalf("expected think=false for both endpoints, got: %v", seenThink)
	}
}

func TestDistillNearDuplicateMerge(t *testing.T) {
	ctx := context.Background()

	// Vector A = [1, 0, 0]
	// Vector B = [0.89, sqrt(1-0.89^2), 0] -> cosine = 0.89 (> 0.85 distill, <= 0.92 passive dedup!)
	// Vector C = [0, 0, 1] -> cosine = 0.0 (unrelated)
	vecMap := map[string][]float64{
		"Redis cache policy":  {1.0, 0.0, 0.0},
		"Redis TTL guidance":  {0.89, math.Sqrt(1 - 0.89*0.89), 0.0},
		"PostgreSQL backups":  {0.0, 0.0, 1.0},
		"Unified Redis cache": {0.98, 0.2, 0.0},
	}
	emb := stubEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		for k, v := range vecMap {
			if strings.HasPrefix(text, k) {
				return v, nil
			}
		}
		return []float64{0, 1, 0}, nil
	}}

	st, err := store.Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, _, err = st.UpsertMemory(ctx, store.UpsertInput{
		ID: "dup-old", Bucket: "team", Scope: "backend",
		Title: "Redis cache policy", Content: "Set Redis TTL to 15 minutes for sessions.",
		Tags: []string{"redis"},
	})
	if err != nil {
		t.Fatalf("insert dup-old: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, store.UpsertInput{
		ID: "dup-new", Bucket: "team", Scope: "backend",
		Title: "Redis TTL guidance", Content: "Use Redis session TTL of 15 minutes with eviction policy allkeys-lru.",
		Tags: []string{"cache"},
	})
	if err != nil {
		t.Fatalf("insert dup-new: %v", err)
	}
	_, _, err = st.UpsertMemory(ctx, store.UpsertInput{
		ID: "pg-1", Bucket: "team", Scope: "backend",
		Title: "PostgreSQL backups", Content: "Run pg_dump nightly at 02:00 UTC.",
		Tags: []string{"postgres"},
	})
	if err != nil {
		t.Fatalf("insert pg-1: %v", err)
	}

	// Make dup-new newer and give dup-old some accesses so we verify stat aggregation.
	if _, err := st.DB().Exec("UPDATE memories SET updated_at = '2026-12-20T00:00:00Z', occurrence_count = 2, access_count = 3 WHERE id = 'dup-old'"); err != nil {
		t.Fatalf("update dup-old: %v", err)
	}
	if _, err := st.DB().Exec("UPDATE memories SET updated_at = '2026-12-22T00:00:00Z', occurrence_count = 1, access_count = 2 WHERE id = 'dup-new'"); err != nil {
		t.Fatalf("update dup-new: %v", err)
	}
	if _, err := st.DB().Exec("UPDATE memories SET updated_at = '2026-12-22T00:00:00Z' WHERE id = 'pg-1'"); err != nil {
		t.Fatalf("update pg-1: %v", err)
	}

	// Deterministic merge (nil LLM)
	cfg := DefaultConfig()
	cfg.PruneThreshold = 0
	d := NewDistiller(st, nil, cfg)
	d.SetNowFunc(func() time.Time { return time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC) })

	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.Scanned != 3 || len(sum.NearDupMerged) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	merge := sum.NearDupMerged[0]
	if merge.KeptID != "dup-new" || !slices.Equal(merge.RemovedIDs, []string{"dup-old"}) {
		t.Fatalf("unexpected merge action: %+v", merge)
	}

	cnt, err := st.Count(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 remaining memories, got cnt=%d err=%v", cnt, err)
	}

	kept, err := st.GetMemory(ctx, "dup-new", "test")
	if err != nil {
		t.Fatalf("GetMemory dup-new: %v", err)
	}
	if kept.OccurrenceCount != 3 {
		t.Fatalf("expected summed occurrence_count=3, got %d", kept.OccurrenceCount)
	}
	// AccessCount was 3+2=5 before GetMemory incremented it to 6.
	if kept.AccessCount != 6 {
		t.Fatalf("expected access_count=6 after GetMemory, got %d", kept.AccessCount)
	}
	if !slices.Contains(kept.Tags, "redis") || !slices.Contains(kept.Tags, "cache") {
		t.Fatalf("expected union tags, got %v", kept.Tags)
	}
}

func TestDistillLLMConsolidationTopicsContradictionsRewriteInsights(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	verboseBody := strings.Repeat("When deploying the API service you should always make sure to run database migrations first before restarting the worker processes so that schema mismatches do not happen in production. ", 3)

	seed := []struct {
		id        string
		scope     string
		title     string
		content   string
		tags      []string
		updatedAt string
	}{
		{"frag-1", "backend", "Auth JWT TTL", "Access tokens expire after 15 minutes.", []string{"auth"}, "2026-12-20T00:00:00Z"},
		{"frag-2", "backend", "Auth refresh rotation", "Refresh tokens rotate on every use and last 7 days.", []string{"auth"}, "2026-12-21T00:00:00Z"},
		{"contra-old", "backend", "DB host", "Production DB runs on postgres-old.internal:5432.", []string{"db"}, "2026-12-10T00:00:00Z"},
		{"contra-new", "backend", "DB host updated", "Production DB moved to postgres-new.internal:5432.", []string{"db"}, "2026-12-22T00:00:00Z"},
		{"verbose-1", "ops", "Deployment ordering", verboseBody, []string{"deploy"}, "2026-12-22T00:00:00Z"},
	}

	for _, m := range seed {
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID: m.id, Bucket: "team", Scope: m.scope,
			Title: m.title, Content: m.content, Tags: m.tags,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", m.id, err)
		}
		if _, err := st.DB().Exec("UPDATE memories SET updated_at = ? WHERE id = ?", m.updatedAt, m.id); err != nil {
			t.Fatalf("set updated_at %s: %v", m.id, err)
		}
	}

	mockLLM := stubLLM{fn: func(_ context.Context, sysPrompt, userPrompt string) (string, error) {
		switch {
		case strings.Contains(sysPrompt, `"contradictions"`):
			// Deliberately pass keep_id=contra-old to verify distiller enforces "keep newer" (contra-new)!
			return `{
				"merges": [{
					"source_ids": ["frag-1", "frag-2"],
					"title": "Auth token lifetimes",
					"content": "Access tokens expire in 15m; refresh tokens rotate on use with 7d TTL.",
					"tags": ["jwt"],
					"reason": "same auth token topic"
				}],
				"contradictions": [{
					"keep_id": "contra-old",
					"drop_ids": ["contra-new"],
					"reason": "conflicting production DB hostname"
				}]
			}`, nil

		case strings.Contains(sysPrompt, `"rewrites"`):
			return `{
				"rewrites": [{
					"id": "verbose-1",
					"title": "Deployment ordering",
					"content": "Always run DB migrations before restarting API workers."
				}]
			}`, nil

		case strings.Contains(sysPrompt, `"insights"`):
			return `{
				"insights": [{
					"title": "Zero-downtime stateful operations",
					"content": "Backend auth rotation, DB migrations, and host cutovers all rely on backward-compatible rolling transitions.",
					"tags": ["architecture"],
					"source_ids": ["frag-2", "contra-new", "verbose-1"]
				}]
			}`, nil
		default:
			return `{}`, nil
		}
	}}

	cfg := DefaultConfig()
	cfg.PruneThreshold = 0
	d := NewDistiller(st, mockLLM, cfg)
	d.SetNowFunc(func() time.Time { return time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC) })

	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(sum.TopicMerged) != 1 || sum.TopicMerged[0].KeptID != "frag-2" {
		t.Fatalf("unexpected topic merges: %+v", sum.TopicMerged)
	}
	if len(sum.Contradictions) != 1 || sum.Contradictions[0].KeptID != "contra-new" {
		t.Fatalf("expected newer memory contra-new to win contradiction, got: %+v", sum.Contradictions)
	}
	if len(sum.Rewritten) != 1 || sum.Rewritten[0].ID != "verbose-1" || sum.Rewritten[0].NewLen >= sum.Rewritten[0].OldLen {
		t.Fatalf("unexpected rewrites: %+v", sum.Rewritten)
	}
	if len(sum.InsightsCreated) != 1 || sum.InsightsCreated[0].Scope != "global" {
		t.Fatalf("unexpected insights: %+v", sum.InsightsCreated)
	}

	// Verify contra-old and frag-1 were deleted.
	if _, err := st.GetMemory(ctx, "contra-old", "test"); err != store.ErrNotFound {
		t.Fatalf("expected contra-old deleted, err=%v", err)
	}
	if _, err := st.GetMemory(ctx, "frag-1", "test"); err != store.ErrNotFound {
		t.Fatalf("expected frag-1 deleted, err=%v", err)
	}

	// Verify FTS5 index reflects rewritten concise memory.
	searchRes, err := st.Search(ctx, store.SearchParams{Query: "migrations restarting workers", Bucket: "team", Limit: 5})
	if err != nil || searchRes.Count == 0 {
		t.Fatalf("expected FTS5 search to find rewritten memory, got res=%+v err=%v", searchRes, err)
	}

	// Verify insight memory exists with "insight" tag and source_harness "holt-distill".
	insMem, err := st.GetMemory(ctx, sum.InsightsCreated[0].ID, "test")
	if err != nil {
		t.Fatalf("get insight memory: %v", err)
	}
	if insMem.SourceHarness != "holt-distill" || !slices.Contains(insMem.Tags, "insight") {
		t.Fatalf("unexpected insight memory metadata: %+v", insMem)
	}
}

func TestDistillDecayAndPrune(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)

	insertAged := func(id, title string, occ, acc int, daysAgo int) {
		t.Helper()
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID: id, Bucket: "team", Scope: "global", Title: title, Content: "Content for " + id,
		})
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		ts := now.Add(-time.Duration(daysAgo) * 24 * time.Hour).Format(time.RFC3339)
		var lastAcc any = ts
		if acc == 0 {
			lastAcc = nil
		}
		if _, err := st.DB().Exec(
			"UPDATE memories SET occurrence_count = ?, access_count = ?, last_accessed_at = ?, created_at = ?, updated_at = ? WHERE id = ?",
			occ, acc, lastAcc, ts, ts, id,
		); err != nil {
			t.Fatalf("age %s: %v", id, err)
		}
	}

	// 1. Stale high-access memory (45 days old, occ=1, acc=6 -> decays to acc=3 -> relevance=(1+3)/(1+45/30)=1.6 >= 0.5 -> KEPT)
	insertAged("stale-keep", "Stale but popular", 1, 6, 45)
	// 2. Stale low-access memory (90 days old, occ=1, acc=1 -> decays to acc=0 -> relevance=1/(1+90/30)=0.25 < 0.5 -> PRUNED)
	insertAged("stale-prune", "Old forgotten note", 1, 1, 90)
	// 3. Fresh memory (2 days old, occ=1, acc=2 -> NOT decayed, relevance=3/(1+2/30)=2.81 -> KEPT)
	insertAged("fresh-keep", "Recent active note", 1, 2, 2)
	// 4. Old never-accessed but strongly reinforced (45 days old, occ=4, acc=0 -> relevance=4/2.5=1.6 >= 0.5 -> KEPT)
	insertAged("reinforced-keep", "Reinforced fact", 4, 0, 45)

	d := NewDistiller(st, nil, DefaultConfig())
	d.SetNowFunc(func() time.Time { return now })

	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(sum.Decayed) != 2 {
		t.Fatalf("expected 2 decayed memories (stale-keep, stale-prune), got %+v", sum.Decayed)
	}
	if len(sum.Pruned) != 1 || sum.Pruned[0].ID != "stale-prune" {
		t.Fatalf("expected only stale-prune to be pruned, got %+v", sum.Pruned)
	}

	// Verify stale-keep has decayed access_count=3 (before GetMemory bumps it to 4).
	var rawAcc int
	if err := st.DB().QueryRow("SELECT access_count FROM memories WHERE id = 'stale-keep'").Scan(&rawAcc); err != nil {
		t.Fatalf("query stale-keep: %v", err)
	}
	if rawAcc != 3 {
		t.Fatalf("expected stale-keep access_count=3, got %d", rawAcc)
	}

	// Verify fresh-keep was NOT decayed.
	if err := st.DB().QueryRow("SELECT access_count FROM memories WHERE id = 'fresh-keep'").Scan(&rawAcc); err != nil {
		t.Fatalf("query fresh-keep: %v", err)
	}
	if rawAcc != 2 {
		t.Fatalf("expected fresh-keep access_count unchanged (2), got %d", rawAcc)
	}

	// Verify stale-prune is gone.
	if _, err := st.GetMemory(ctx, "stale-prune", "test"); err != store.ErrNotFound {
		t.Fatalf("expected stale-prune deleted, err=%v", err)
	}
}

func TestDistillDryRunLeavesDatabaseUntouched(t *testing.T) {
	ctx := context.Background()
	emb := stubEmbedder{fn: func(_ context.Context, _ string) ([]float64, error) {
		return []float64{1.0, 0.0}, nil
	}}
	st, err := store.Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	oldTS := now.Add(-90 * 24 * time.Hour).Format(time.RFC3339)

	for _, id := range []string{"m1", "m2", "m3"} {
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID: id, Bucket: "team", Scope: "global",
			Title: "Title " + id, Content: strings.Repeat("verbose detail ", 30),
		})
		if err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
		if _, err := st.DB().Exec(
			"UPDATE memories SET access_count = 2, last_accessed_at = ?, updated_at = ? WHERE id = ?",
			oldTS, oldTS, id,
		); err != nil {
			t.Fatalf("age %s: %v", id, err)
		}
	}

	cfg := DefaultConfig()
	cfg.DryRun = true
	d := NewDistiller(st, nil, cfg)
	d.SetNowFunc(func() time.Time { return now })

	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("dry-run Run: %v", err)
	}
	if !sum.DryRun || len(sum.NearDupMerged) == 0 || len(sum.Decayed) == 0 {
		t.Fatalf("expected dry-run planned actions, got %+v", sum)
	}

	// Verify FormatJSON and FormatText produce valid output.
	var jsonBuf bytes.Buffer
	if err := sum.FormatJSON(&jsonBuf); err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded Summary
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil || !decoded.DryRun {
		t.Fatalf("invalid JSON summary: %v (%s)", err, jsonBuf.String())
	}

	var textBuf bytes.Buffer
	sum.FormatText(&textBuf)
	if !strings.Contains(textBuf.String(), "dry-run") {
		t.Fatalf("expected dry-run indicator in text summary: %s", textBuf.String())
	}

	// Database must still have all 3 untouched rows with access_count=2.
	cnt, err := st.Count(ctx)
	if err != nil || cnt != 3 {
		t.Fatalf("dry-run modified row count: got %d want 3", cnt)
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		var acc int
		if err := st.DB().QueryRow("SELECT access_count FROM memories WHERE id = ?", id).Scan(&acc); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if acc != 2 {
			t.Fatalf("dry-run modified access_count on %s: got %d want 2", id, acc)
		}
	}
}

func TestDistillArchiveInactive90Days(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:", nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	oldTS := now.Add(-100 * 24 * time.Hour).Format(time.RFC3339)
	recentTS := now.Add(-15 * 24 * time.Hour).Format(time.RFC3339)

	// High occurrence_count so it is NOT pruned by PruneThreshold, but IS inactive > 90 days.
	for _, tc := range []struct {
		id string
		ts string
	}{
		{"old-inactive", oldTS},
		{"recent-active", recentTS},
	} {
		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID: tc.id, Bucket: "team", Scope: "global",
			Title: "Note " + tc.id, Content: "Content for " + tc.id,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", tc.id, err)
		}
		if _, err := st.DB().Exec(
			"UPDATE memories SET occurrence_count = 10, access_count = 0, last_accessed_at = NULL, created_at = ?, updated_at = ? WHERE id = ?",
			tc.ts, tc.ts, tc.id,
		); err != nil {
			t.Fatalf("age %s: %v", tc.id, err)
		}
	}

	// 1. Dry-run plans archival without modifying SQLite.
	dryCfg := DefaultConfig()
	dryCfg.DryRun = true
	dryD := NewDistiller(st, nil, dryCfg)
	dryD.SetNowFunc(func() time.Time { return now })
	drySum, err := dryD.Run(ctx)
	if err != nil {
		t.Fatalf("dry-run Run: %v", err)
	}
	if !slices.Equal(drySum.Archived, []string{"old-inactive"}) {
		t.Fatalf("expected dry-run Archived=[old-inactive], got %v", drySum.Archived)
	}
	memBefore, err := st.GetMemory(ctx, "old-inactive", "test", store.WithNoTrack(true))
	if err != nil || memBefore.ArchivedAt != nil {
		t.Fatalf("expected dry-run to leave archived_at nil, got mem=%+v err=%v", memBefore, err)
	}

	// 2. ArchiveInactiveDays < 0 disables archival.
	disCfg := DefaultConfig()
	disCfg.ArchiveInactiveDays = -1
	disD := NewDistiller(st, nil, disCfg)
	disD.SetNowFunc(func() time.Time { return now })
	disSum, err := disD.Run(ctx)
	if err != nil || len(disSum.Archived) != 0 {
		t.Fatalf("expected disabled archival to archive 0, got sum=%+v err=%v", disSum, err)
	}

	// 3. Applied run archives old-inactive and leaves recent-active unarchived.
	d := NewDistiller(st, nil, DefaultConfig())
	d.SetNowFunc(func() time.Time { return now })
	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("applied Run: %v", err)
	}
	if !slices.Equal(sum.Archived, []string{"old-inactive"}) {
		t.Fatalf("expected Archived=[old-inactive], got %v", sum.Archived)
	}

	var textBuf bytes.Buffer
	sum.FormatText(&textBuf)
	if !strings.Contains(textBuf.String(), "Archived:         1") {
		t.Fatalf("expected Archived count in text summary: %s", textBuf.String())
	}

	archMem, err := st.GetMemory(ctx, "old-inactive", "test", store.WithNoTrack(true))
	if err != nil || archMem.ArchivedAt == nil {
		t.Fatalf("expected old-inactive archived_at set, got mem=%+v err=%v", archMem, err)
	}
	activeMem, err := st.GetMemory(ctx, "recent-active", "test", store.WithNoTrack(true))
	if err != nil || activeMem.ArchivedAt != nil {
		t.Fatalf("expected recent-active unarchived, got mem=%+v err=%v", activeMem, err)
	}
}

func TestDistillProtectsPinnedAndLockedRecords(t *testing.T) {
	ctx := context.Background()

	// Memories in scope "ops" share identical embeddings so near-dup clustering would merge them if unprotected.
	// Memories in scope "prune-check" have an orthogonal vector so they exercise decay and pruning directly.
	emb := stubEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
		if strings.Contains(text, "Prune target") {
			return []float64{0.0, 1.0, 0.0}, nil
		}
		return []float64{1.0, 0.0, 0.0}, nil
	}}
	st, err := store.Open(":memory:", emb)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	day0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	current := day0
	st.SetNowFunc(func() time.Time { return current })

	pinnedTrue := true
	verboseContent := strings.Repeat("Always verify database backup checksums before executing automated failover procedures in production environments. ", 4)

	// 1. Pinned record (verbose, old, low-relevance, near-dup vector)
	if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
		ID:      "prot-pin",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Pinned invariant",
		Content: verboseContent,
		Tags:    []string{"ops"},
		Pinned:  &pinnedTrue,
	}); err != nil {
		t.Fatalf("seed prot-pin: %v", err)
	}

	// 2. 7-day correction-locked record (verbose, old, low-relevance, near-dup vector)
	if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
		ID:             "prot-lock",
		Bucket:         "team",
		Scope:          "ops",
		Title:          "Corrected rule",
		Content:        verboseContent,
		Tags:           []string{"ops"},
		CorrectionLock: true,
	}); err != nil {
		t.Fatalf("seed prot-lock: %v", err)
	}

	// 3. 7-day correction-locked record in isolated scope to verify decay and pruning after lock expiry.
	if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
		ID:             "prot-lock-prune",
		Bucket:         "team",
		Scope:          "prune-check",
		Title:          "Prune target locked",
		Content:        "Prune target note under correction lock.",
		Tags:           []string{"ops"},
		CorrectionLock: true,
	}); err != nil {
		t.Fatalf("seed prot-lock-prune: %v", err)
	}

	// 4 & 5. Two unprotected near-duplicate records in scope "ops" (should merge with each other).
	if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
		ID:      "unprot-1",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Unprotected note A",
		Content: "Routine note A.",
		Tags:    []string{"ops"},
	}); err != nil {
		t.Fatalf("seed unprot-1: %v", err)
	}
	if _, _, err := st.UpsertMemory(ctx, store.UpsertInput{
		ID:      "unprot-2",
		Bucket:  "team",
		Scope:   "ops",
		Title:   "Unprotected note B",
		Content: "Routine note B.",
		Tags:    []string{"ops"},
	}); err != nil {
		t.Fatalf("seed unprot-2: %v", err)
	}

	// Age all memories by 90 days with access_count=1 so unprotected ones decay and prune (relevance = 1/(1+90/30) = 0.25 < 0.5).
	oldTS := day0.Add(-90 * 24 * time.Hour).Format(time.RFC3339)
	for _, id := range []string{"prot-pin", "prot-lock", "prot-lock-prune", "unprot-1", "unprot-2"} {
		if _, err := st.DB().Exec(
			"UPDATE memories SET occurrence_count = 1, access_count = 1, last_accessed_at = ?, created_at = ?, updated_at = ? WHERE id = ?",
			oldTS, oldTS, oldTS, id,
		); err != nil {
			t.Fatalf("age %s: %v", id, err)
		}
	}

	// LLM attempts to merge, drop, and rewrite everything it sees; protected records must not be sent or mutated.
	mockLLM := stubLLM{fn: func(_ context.Context, sysPrompt, userPrompt string) (string, error) {
		if strings.Contains(userPrompt, "prot-pin") || strings.Contains(userPrompt, "prot-lock") {
			if strings.Contains(sysPrompt, `"contradictions"`) || strings.Contains(sysPrompt, `"rewrites"`) {
				t.Errorf("protected memory should not be passed to mutating LLM stage: prompt=%s", userPrompt)
			}
		}
		return `{}`, nil
	}}

	// Run distiller on day 3 (lock still active).
	current = day0.Add(3 * 24 * time.Hour)
	d := NewDistiller(st, mockLLM, DefaultConfig())
	d.SetNowFunc(func() time.Time { return current })

	sum, err := d.Run(ctx)
	if err != nil {
		t.Fatalf("Run day 3: %v", err)
	}

	// Near-dup merge should only combine unprot-1 and unprot-2, never prot-pin or prot-lock.
	if len(sum.NearDupMerged) != 1 {
		t.Fatalf("expected 1 near-dup merge for unprotected pair, got %+v", sum.NearDupMerged)
	}
	if sum.NearDupMerged[0].KeptID == "prot-pin" || sum.NearDupMerged[0].KeptID == "prot-lock" {
		t.Fatalf("protected record was selected as merge survivor: %+v", sum.NearDupMerged[0])
	}
	if len(sum.Rewritten) != 0 {
		t.Fatalf("expected no protected memories rewritten, got %+v", sum.Rewritten)
	}

	// Verify prot-pin, prot-lock, and prot-lock-prune were neither decayed nor pruned and content is intact.
	for _, id := range []string{"prot-pin", "prot-lock", "prot-lock-prune"} {
		mem, err := st.GetMemory(ctx, id, "verify", store.WithNoTrack(true))
		if err != nil {
			t.Fatalf("protected memory %s missing after day 3 distill: %v", id, err)
		}
		if mem.AccessCount != 1 {
			t.Fatalf("protected memory %s was decayed: access_count=%d want 1", id, mem.AccessCount)
		}
		if (id == "prot-pin" || id == "prot-lock") && mem.Content != strings.TrimSpace(verboseContent) {
			t.Fatalf("protected memory %s content was altered", id)
		}
	}

	// Advance past the 7-day lock (day 8): expired locked records become eligible for merging, decay, and pruning,
	// while prot-pin remains protected.
	current = day0.Add(8 * 24 * time.Hour)
	dAfter := NewDistiller(st, nil, DefaultConfig())
	dAfter.SetNowFunc(func() time.Time { return current })

	sumAfter, err := dAfter.Run(ctx)
	if err != nil {
		t.Fatalf("Run day 8: %v", err)
	}

	foundPrunedLock := false
	for _, p := range sumAfter.Pruned {
		if p.ID == "prot-lock-prune" {
			foundPrunedLock = true
		}
		if p.ID == "prot-pin" {
			t.Fatalf("pinned memory must never be pruned: %+v", sumAfter.Pruned)
		}
	}
	if !foundPrunedLock {
		t.Fatalf("expected prot-lock-prune to be pruned after 7-day lock expired, got %+v", sumAfter)
	}

	if _, err := st.GetMemory(ctx, "prot-lock-prune", "verify", store.WithNoTrack(true)); err != store.ErrNotFound {
		t.Fatalf("expected prot-lock-prune deleted after lock expiry, got err=%v", err)
	}
	if _, err := st.GetMemory(ctx, "prot-lock", "verify", store.WithNoTrack(true)); err != store.ErrNotFound {
		t.Fatalf("expected prot-lock merged away after lock expiry, got err=%v", err)
	}
	pinStill, err := st.GetMemory(ctx, "prot-pin", "verify", store.WithNoTrack(true))
	if err != nil || pinStill.AccessCount != 1 {
		t.Fatalf("expected prot-pin intact after day 8 distill: mem=%+v err=%v", pinStill, err)
	}
}
