package eval

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/store"
)

func fakeVector(text string) []float64 {
	vec := make([]float64, 16)
	for _, w := range strings.Fields(strings.ToLower(text)) {
		h := fnv.New32a()
		h.Write([]byte(w))
		vec[h.Sum32()%16]++
	}
	return vec
}

func fakeEmbedServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{fakeVector(req.Input)}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

var embedCorpus = []Memory{
	{ID: "m1", Title: "Deploy window", Content: "Production deploys happen on Tuesday mornings.", Bucket: "team", Scope: "global", Authority: "user", OccurredAt: "2026-01-01T00:00:00Z"},
	{ID: "m2", Title: "Cache policy", Content: "The edge cache keeps responses for ten minutes.", Bucket: "team", Scope: "global", Authority: "user", OccurredAt: "2026-01-02T00:00:00Z"},
}

var embedQueries = []Query{
	{ID: "q1", Dimension: "exact_fact", Query: "when do production deploys happen", GoldIDs: []string{"m1"}, Expect: "answer"},
}

func TestEmbedEnvUsesHybridSearch(t *testing.T) {
	srv := fakeEmbedServer(t)
	t.Setenv("HOLT_EVAL_EMBED_URL", srv.URL)
	t.Setenv("HOLT_EVAL_EMBED_MODEL", "fake-model")
	_, info, err := RunOnInfo(context.Background(), "unit", embedCorpus, embedQueries, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Embedded || info.Model != "fake-model" {
		t.Fatalf("embeddings not reported on: %+v", info)
	}
	if info.Modes["hybrid"] != len(embedQueries) || info.Modes["fts5_only"] != 0 {
		t.Fatalf("search modes = %v, want all hybrid", info.Modes)
	}
	header := info.Header(true)
	for _, want := range []string{"embeddings: on model=fake-model", "hybrid=1", "0 merged at ingest"} {
		if !strings.Contains(header, want) {
			t.Errorf("header missing %q:\n%s", want, header)
		}
	}
}

func TestEmbedEnvUnsetIsFTSOnly(t *testing.T) {
	t.Setenv("HOLT_EVAL_EMBED_URL", "")
	_, info, err := RunOnInfo(context.Background(), "unit", embedCorpus, embedQueries, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	if info.Embedded || info.Header(true) != "" {
		t.Fatalf("expected no embedding header, got %+v", info)
	}
}

func TestEmbedEnvUnreachableFails(t *testing.T) {
	srv := fakeEmbedServer(t)
	url := srv.URL
	srv.Close()
	t.Setenv("HOLT_EVAL_EMBED_URL", url)
	_, err := OpenEngine(context.Background(), embedCorpus)
	if err == nil || !strings.Contains(err.Error(), "HOLT_EVAL_EMBED_URL") {
		t.Fatalf("expected a clear embed endpoint error, got %v", err)
	}
}

func TestSlowIngestDoesNotReorderTiedNotes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Input, "second") {
			time.Sleep(1100 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{{1, 0}}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOLT_EVAL_EMBED_URL", srv.URL)
	t.Setenv("HOLT_EVAL_EMBED_MODEL", "fake-model")
	note := func(id, title string) Memory {
		return Memory{ID: id, Title: title, Content: "The pantry shelf is painted blue.", Bucket: "team", Scope: "global", Authority: "user", OccurredAt: "2026-01-01T00:00:00Z"}
	}
	rep, err := RunOn(context.Background(), "unit", []Memory{note("a", "first"), note("b", "second")},
		[]Query{{ID: "q", Dimension: "exact_fact", Query: "pantry shelf painted", GoldIDs: []string{"a"}, Expect: "answer"}}, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range rep.Results[0].Reply.Hits {
		got = append(got, h.ID)
	}
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("results = %v, want tied notes in id order however long the ingest took", got)
	}
}

func TestSlowIngestDoesNotReorderNotesTiedInFusion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float64{1, 0}
		switch {
		case strings.Contains(req.Input, "first"):
			vec = []float64{0.6, 0.8}
		case strings.Contains(req.Input, "second"):
			time.Sleep(1100 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOLT_EVAL_EMBED_URL", srv.URL)
	t.Setenv("HOLT_EVAL_EMBED_MODEL", "fake-model")
	note := func(id, title, content string) Memory {
		return Memory{ID: id, Title: title, Content: content, Bucket: "team", Scope: "global", Authority: "user", OccurredAt: "2026-01-01T00:00:00Z"}
	}
	rep, err := RunOn(context.Background(), "unit", []Memory{
		note("a", "first", "The pantry shelf is painted blue. The pantry shelf is painted."),
		note("b", "second", "The pantry shelf by the door is painted blue, like the rest of the hall and the stairs."),
	}, []Query{{ID: "q", Dimension: "exact_fact", Query: "pantry shelf painted", GoldIDs: []string{"a"}, Expect: "answer"}}, ConfigDefault)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range rep.Results[0].Reply.Hits {
		got = append(got, h.ID)
	}
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("results = %v, want notes tied in fusion in id order however long the ingest took", got)
	}
}

func TestSlowPassDoesNotReorderNotesTiedInTheVectorArm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vec := []float64{0, 1}
		if strings.Contains(req.Input, "zebra") || strings.Contains(req.Input, "walrus") || strings.Contains(req.Input, "otter") {
			vec = []float64{1, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float64{vec}})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOLT_EVAL_EMBED_URL", srv.URL)
	t.Setenv("HOLT_EVAL_EMBED_MODEL", "fake-model")
	ctx := context.Background()
	eng, err := OpenEngine(ctx, []Memory{{ID: "base", Title: "pantry", Content: "The pantry shelf is blue.", Bucket: "team", Scope: "global", Authority: "user", OccurredAt: "2026-01-01T00:00:00Z"}})
	if err != nil {
		t.Fatal(err)
	}
	e := eng.(*storeEngine)
	t.Cleanup(func() { e.Close() })
	search := func() []string {
		resp, err := e.st.Search(ctx, store.SearchParams{Query: "otter", Limit: 5, NoTrack: true, Now: func() time.Time { return EvalNow }})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range resp.Results {
			ids = append(ids, r.ID)
		}
		return ids
	}
	search()
	if err := pinWrites(ctx, e.st, func() error {
		if _, _, err := e.st.UpsertMemory(ctx, store.UpsertInput{ID: "aa", Bucket: "team", Scope: "global", Title: "zebra", Content: "zebra crossing"}); err != nil {
			return err
		}
		time.Sleep(1100 * time.Millisecond)
		_, _, err := e.st.UpsertMemory(ctx, store.UpsertInput{ID: "zz", Bucket: "team", Scope: "global", Title: "walrus", Content: "walrus tusk"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := search(); !slices.Equal(got, []string{"aa", "zz"}) {
		t.Fatalf("results = %v, want notes tied in the vector arm in id order however long the pass took", got)
	}
}
