package store

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
)

func scaleWords(r *rand.Rand, n int) []string {
	syll := []string{"ka", "lo", "mi", "ren", "tor", "vel", "sa", "qui", "dan", "pe", "rox", "ul", "zen", "ba", "fi", "gor"}
	seen := map[string]bool{}
	var out []string
	for len(out) < n {
		w := ""
		for range 2 + r.Intn(3) {
			w += syll[r.Intn(len(syll))]
		}
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

type scaleCorpus struct {
	r     *rand.Rand
	zipf  *rand.Zipf
	words []string
	title []string
}

func newScaleCorpus(seed int64) *scaleCorpus {
	r := rand.New(rand.NewSource(seed))
	words := scaleWords(r, 3000)
	return &scaleCorpus{r: r, zipf: rand.NewZipf(r, 1.1, 2, uint64(len(words)-1)), words: words}
}

func (c *scaleCorpus) phrase(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = c.words[c.zipf.Uint64()]
	}
	return strings.Join(parts, " ")
}

func (c *scaleCorpus) memory(i int) (title, content string) {
	title = c.phrase(3) + fmt.Sprintf(" unit%d", i)
	content = c.phrase(14) + "."
	if len(c.title) > 0 {
		content += " Caused by the " + c.title[c.r.Intn(len(c.title))] + "."
	}
	if c.r.Intn(3) == 0 && len(c.title) > 0 {
		content += " Fixed by " + c.phrase(2) + "."
	}
	content += fmt.Sprintf(" svc%d.replicas = %d.", c.r.Intn(len(c.words)/4), c.r.Intn(9)+1)
	c.title = append(c.title, title)
	return title, content
}

func writeScaleBaseline(t testing.TB, path string, n int) *scaleCorpus {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, stmt := range baselineDDL {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	c := newScaleCorpus(1)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range n {
		title, content := c.memory(i)
		at := base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		id := fmt.Sprintf("m%06d", i)
		if _, err := tx.Exec(baselineInsert, id, "team", "ops", title, content, "[]", "cli", nil, at, at, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES (?, ?, ?, ?, ?)",
			id, title, content, "", "ops"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestScaleBackfillAndWrites(t *testing.T) {
	if os.Getenv("HOLT_SCALE") == "" {
		t.Skip("set HOLT_SCALE=1 to measure backfill and write cost on large databases")
	}
	sizes := []int{2000, 8000}
	if os.Getenv("HOLT_SCALE") == "small" {
		sizes = []int{2000}
	}
	for _, n := range sizes {
		path := filepath.Join(t.TempDir(), "scale.db")
		c := writeScaleBaseline(t, path, n)
		start := time.Now()
		st, err := Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		opened := time.Since(start)
		if err := st.WaitBackfill(context.Background()); err != nil {
			t.Fatal(err)
		}
		backfilled := time.Since(start)
		var pending int
		_ = st.DB().QueryRow("SELECT COUNT(*) FROM memories WHERE derived_version = 0").Scan(&pending)
		if pending != 0 {
			t.Fatalf("%d memories left underived", pending)
		}
		const writes = 50
		ws := time.Now()
		for i := range writes {
			title, content := c.memory(n + i)
			if _, _, err := st.UpsertMemory(context.Background(), UpsertInput{Bucket: "team", Scope: "ops", Title: title, Content: content}); err != nil {
				t.Fatal(err)
			}
		}
		perWrite := time.Since(ws) / writes
		var edges int
		_ = st.DB().QueryRow("SELECT COUNT(*) FROM causal_edges").Scan(&edges)
		t.Logf("n=%d open=%v backfill=%v per-write=%v edges=%d", n, opened.Round(time.Millisecond), backfilled.Round(time.Millisecond), perWrite.Round(100*time.Microsecond), edges)
		_ = st.Close()

		path = filepath.Join(t.TempDir(), "interrupted.db")
		writeScaleBaseline(t, path, n)
		reached, release := make(chan struct{}), make(chan struct{})
		batches := 0
		beforeBackfillBatch = func() {
			if batches++; batches == n/backfillBatchSize/2 {
				reached <- struct{}{}
				<-release
			}
		}
		start = time.Now()
		st, err = Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-reached
		st.backfillStop()
		release <- struct{}{}
		_ = st.Close()
		firstHalf := time.Since(start)
		beforeBackfillBatch = func() {}
		start = time.Now()
		st, err = Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.WaitBackfill(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Logf("n=%d interrupted: first half %v, remainder after restart %v", n, firstHalf.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
		_ = st.Close()
	}
}

type scaleEmbedder struct{}

func (scaleEmbedder) Embed(_ context.Context, text string) ([]float64, error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(text))
	r := rand.New(rand.NewSource(int64(h.Sum64())))
	v := make([]float64, 768)
	var norm float64
	for i := range v {
		v[i] = r.NormFloat64()
		norm += v[i] * v[i]
	}
	for i := range v {
		v[i] /= math.Sqrt(norm)
	}
	return v, nil
}

func (c *scaleCorpus) queries(n int) []string {
	r := rand.New(rand.NewSource(7))
	out := make([]string, n)
	for i := range out {
		out[i] = c.words[r.Intn(60)] + " " + c.words[r.Intn(300)] + " " + c.words[r.Intn(len(c.words))]
	}
	return out
}

func percentile(d []time.Duration, p float64) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[int(float64(len(s)-1)*p)]
}

// TestScaleSearch grows one store from empty without reopening it, then
// measures search latency, the slowest write, and how long Open takes on the
// result.
func TestScaleSearch(t *testing.T) {
	if os.Getenv("HOLT_SCALE") == "" {
		t.Skip("set HOLT_SCALE=1 to measure search latency on large databases")
	}
	sizes := []int{2000, 20000}
	if os.Getenv("HOLT_SCALE") == "small" {
		sizes = []int{2000}
	}
	ctx := context.Background()
	for _, embedder := range []embed.Embedder{nil, scaleEmbedder{}} {
		label := "no embedder"
		if embedder != nil {
			label = "768-dim embedder"
		}
		for _, n := range sizes {
			path := filepath.Join(t.TempDir(), "search.db")
			st, err := Open(path, embedder)
			if err != nil {
				t.Fatal(err)
			}
			c := newScaleCorpus(1)
			writes := make([]time.Duration, n)
			for i := range n {
				title, content := c.memory(i)
				start := time.Now()
				if _, _, err := st.UpsertMemory(ctx, UpsertInput{Bucket: "team", Scope: "ops", Title: title, Content: content, Tags: []string{"bench"}}); err != nil {
					t.Fatal(err)
				}
				writes[i] = time.Since(start)
			}
			queries := c.queries(100)
			for _, q := range queries[:5] {
				if _, err := st.Search(ctx, SearchParams{Query: q, Bucket: "team", Scope: "ops", Limit: 10, NoTrack: true}); err != nil {
					t.Fatal(err)
				}
			}
			searches := make([]time.Duration, len(queries))
			for i, q := range queries {
				start := time.Now()
				if _, err := st.Search(ctx, SearchParams{Query: q, Bucket: "team", Scope: "ops", Limit: 10, NoTrack: true}); err != nil {
					t.Fatal(err)
				}
				searches[i] = time.Since(start)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if st, err = Open(path, embedder); err != nil {
				t.Fatal(err)
			}
			reopen := time.Since(start)
			_ = st.Close()

			t.Logf("%s n=%d: search p50=%v p95=%v; write p50=%v max=%v; open=%v",
				label, n, percentile(searches, 0.5).Round(10*time.Microsecond), percentile(searches, 0.95).Round(10*time.Microsecond),
				percentile(writes, 0.5).Round(10*time.Microsecond), slices.Max(writes).Round(10*time.Microsecond),
				reopen.Round(10*time.Microsecond))
		}
	}
}
