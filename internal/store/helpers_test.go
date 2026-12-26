package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func openTest(t *testing.T, emb func(string) []float64) *Store {
	t.Helper()
	var st *Store
	var err error
	if emb == nil {
		st, err = Open(":memory:", nil)
	} else {
		st, err = Open(":memory:", mockEmbedder{fn: func(_ context.Context, text string) ([]float64, error) {
			return emb(text), nil
		}})
	}
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func constantVector(string) []float64 { return []float64{1, 0} }

func put(t *testing.T, st *Store, in UpsertInput) UpsertResult {
	t.Helper()
	if in.Bucket == "" {
		in.Bucket = "team"
	}
	if in.Scope == "" {
		in.Scope = "ops"
	}
	if in.Title == "" {
		in.Title = in.ID
	}
	res, _, err := st.UpsertMemory(context.Background(), in)
	if err != nil {
		t.Fatalf("UpsertMemory(%q): %v", in.ID, err)
	}
	return res
}

func search(t *testing.T, st *Store, p SearchParams) SearchResponse {
	t.Helper()
	if p.Limit == 0 {
		p.Limit = 10
	}
	p.NoTrack = true
	res, err := st.Search(context.Background(), p)
	if err != nil {
		t.Fatalf("Search(%q): %v", p.Query, err)
	}
	if res.Count != len(res.Results) {
		t.Fatalf("count %d does not match %d results", res.Count, len(res.Results))
	}
	return res
}

func resultIDs(res SearchResponse) []string {
	ids := make([]string, len(res.Results))
	for i, r := range res.Results {
		ids[i] = r.ID
	}
	return ids
}

func result(t *testing.T, res SearchResponse, id string) SearchResult {
	t.Helper()
	for _, r := range res.Results {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("memory %q missing from results %v", id, resultIDs(res))
	return SearchResult{}
}

func wantIDs(t *testing.T, res SearchResponse, want ...string) {
	t.Helper()
	if got := resultIDs(res); !slices.Equal(got, want) {
		t.Fatalf("results = %v, want %v", got, want)
	}
}

func supersededBy(t *testing.T, st *Store, id string) string {
	t.Helper()
	var by *string
	if err := st.DB().QueryRow("SELECT superseded_by FROM memories WHERE id = ?", id).Scan(&by); err != nil {
		t.Fatalf("read superseded_by of %q: %v", id, err)
	}
	if by == nil {
		return ""
	}
	return *by
}

func count(t *testing.T, st *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func fixedNow() time.Time { return time.Date(2026, 3, 18, 12, 0, 0, 0, time.UTC) }
