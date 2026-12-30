package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0ttr-hq/holt/internal/embed"
	"github.com/0ttr-hq/holt/internal/eval"
	"github.com/0ttr-hq/holt/internal/store"
)

const (
	defaultDocs       = 250
	defaultWarmup     = 10
	defaultIterations = 100
	defaultResultCap  = 10
)

// ScenarioMetrics captures latency distribution and throughput for one benchmark scenario.
type ScenarioMetrics struct {
	Name       string  `json:"name"`
	Iterations int     `json:"iterations"`
	Docs       int     `json:"docs"`
	TotalMS    float64 `json:"total_ms"`
	MinMS      float64 `json:"min_ms"`
	MeanMS     float64 `json:"mean_ms"`
	P50MS      float64 `json:"p50_ms"`
	P95MS      float64 `json:"p95_ms"`
	P99MS      float64 `json:"p99_ms"`
	MaxMS      float64 `json:"max_ms"`
	QPS        float64 `json:"qps"`
}

// BenchmarkReport is the top-level structured JSON report emitted by holt-bench.
type BenchmarkReport struct {
	SchemaVersion int               `json:"schema_version"`
	Benchmark     string            `json:"benchmark"`
	Docs          int               `json:"docs"`
	Iterations    int               `json:"iterations"`
	Warmup        int               `json:"warmup"`
	ElapsedS      float64           `json:"elapsed_s"`
	MaxP95MS      float64           `json:"max_p95_ms"`
	Passed        bool              `json:"passed"`
	Scenarios     []ScenarioMetrics `json:"scenarios"`
}

type benchConfig struct {
	docs       int
	warmup     int
	iterations int
	maxP95MS   float64
	asJSON     bool
	jsonOut    string
}

type docTemplate struct {
	topic    string
	bucket   string
	scope    string
	tier     string
	category string
	tags     []string
	title    string
	body     string
	query    string
	hybridQ  string
}

var corpusTemplates = []docTemplate{
	{
		topic:    "billing",
		bucket:   "team",
		scope:    "project:alpha",
		tier:     store.TierOperational,
		category: "finance",
		tags:     []string{"billing", "finance", "project-alpha"},
		title:    "Monthly cloud spend cap and nightly batch throttling",
		body:     "Enforce monthly budget alerts and pause non-critical overnight batch workers whenever forecast spending exceeds the cap. Reuse cached static prompt prefixes to reduce token costs.",
		query:    "budget spend cap nightly batch",
		hybridQ:  "curb monthly cloud invoice overruns by halting overnight jobs",
	},
	{
		topic:    "deployment",
		bucket:   "team",
		scope:    "project:beta",
		tier:     store.TierOperational,
		category: "release",
		tags:     []string{"deployment", "release", "project-beta"},
		title:    "Canary rollout bake window and Friday release freeze",
		body:     "Promote production releases gradually through canary stages with a thirty minute bake window. Pin immutable sha256 image digests and observe Friday deployment freeze windows.",
		query:    "canary rollout bake window digest",
		hybridQ:  "staged production traffic ramp and weekend shipping embargo",
	},
	{
		topic:    "sqlite",
		bucket:   "personal",
		scope:    "project:alpha",
		tier:     store.TierWorldFact,
		category: "storage",
		tags:     []string{"sqlite", "storage", "project-alpha"},
		title:    "SQLite WAL checkpointing and single-writer configuration",
		body:     "Configure embedded SQLite storage in WAL mode with periodic passive checkpoints so uncheckpointed frames do not grow unbounded. Keep a single writer connection and busy timeout.",
		query:    "sqlite wal checkpoint single writer",
		hybridQ:  "embedded database file storage frame compaction",
	},
	{
		topic:    "docker",
		bucket:   "team",
		scope:    "project:gamma",
		tier:     store.TierWorldFact,
		category: "infra",
		tags:     []string{"docker", "infra", "project-gamma"},
		title:    "Container loopback port binding and firewall isolation",
		body:     "Bind internal Docker container ports explicitly to loopback 127.0.0.1 so published services do not bypass host firewall and ufw rules. Isolate bridge networks per workload.",
		query:    "docker loopback port binding firewall",
		hybridQ:  "prevent container port exposure past host iptables rules",
	},
	{
		topic:    "tls",
		bucket:   "team",
		scope:    "project:beta",
		tier:     store.TierOperational,
		category: "security",
		tags:     []string{"tls", "security", "project-beta"},
		title:    "ACME TLS certificate renewal with zero-downtime reload",
		body:     "Automate ACME certificate renewals thirty days before expiry and reload the reverse proxy gracefully without dropping active websocket or server-sent event streams.",
		query:    "acme tls certificate renewal reload",
		hybridQ:  "https cert rotation without interrupting reverse proxy streams",
	},
	{
		topic:    "backup",
		bucket:   "team",
		scope:    "project:delta",
		tier:     store.TierWorldFact,
		category: "reliability",
		tags:     []string{"backup", "reliability", "project-delta"},
		title:    "Encrypted off-site snapshot backups and quarterly restore drills",
		body:     "Archive encrypted database snapshots off-site on a daily schedule and verify sha256 checksums before pruning old archives. Run quarterly restore drills into an isolated staging host.",
		query:    "encrypted snapshot backup checksum restore",
		hybridQ:  "off-site archive retention integrity verification recovery drill",
	},
	{
		topic:    "gpu",
		bucket:   "personal",
		scope:    "project:gamma",
		tier:     store.TierEphemeral,
		category: "ml",
		tags:     []string{"gpu", "ml", "project-gamma"},
		title:    "Ollama GPU VRAM headroom and parallel concurrency limits",
		body:     "Cap concurrent quantized inference workers to maintain GPU VRAM headroom and prevent CUDA out-of-memory failures. Route lightweight classification to smaller models.",
		query:    "gpu vram cuda oom concurrency",
		hybridQ:  "prevent memory exhaustion on local quantized model workers",
	},
	{
		topic:    "migration",
		bucket:   "team",
		scope:    "project:alpha",
		tier:     store.TierWorldFact,
		category: "database",
		tags:     []string{"migration", "database", "project-alpha"},
		title:    "Expand-and-contract DDL migrations for rolling upgrades",
		body:     "Apply schema changes using expand-and-contract phases so old and new application binaries coexist safely during rolling upgrades. Defer destructive column drops until rollout completes.",
		query:    "expand contract ddl schema migration",
		hybridQ:  "safe zero-downtime database column changes across rolling deploys",
	},
	{
		topic:    "systemd",
		bucket:   "personal",
		scope:    "project:delta",
		tier:     store.TierOperational,
		category: "ops",
		tags:     []string{"systemd", "ops", "project-delta"},
		title:    "Systemd unit supervision and file descriptor limits",
		body:     "Manage long-lived daemons under systemd with automatic restart backoff and explicit LimitNOFILE settings rather than ad-hoc nohup or detached terminal sessions.",
		query:    "systemd daemon restart limitnofile",
		hybridQ:  "service supervision socket recovery without ad-hoc shells",
	},
	{
		topic:    "fallback",
		bucket:   "personal",
		scope:    "project:beta",
		tier:     store.TierEphemeral,
		category: "resilience",
		tags:     []string{"fallback", "resilience", "project-beta"},
		title:    "Embedding timeout fallback and graceful search degradation",
		body:     "Apply strict timeouts on embedding requests and degrade gracefully to lexical FTS5 search whenever the embedding endpoint is unavailable or returns HTTP 503.",
		query:    "embedding timeout fallback degrade search",
		hybridQ:  "graceful lexical retrieval when vector endpoint is unavailable",
	},
}

// cachingEmbedder wraps a deterministic embed.Embedder so repeated query strings
// reuse their pre-computed vectors without mutating the returned slice.
type cachingEmbedder struct {
	base  embed.Embedder
	mu    sync.RWMutex
	cache map[string][]float64
}

func newCachingEmbedder(base embed.Embedder) *cachingEmbedder {
	return &cachingEmbedder{
		base:  base,
		cache: make(map[string][]float64),
	}
}

func (c *cachingEmbedder) Embed(ctx context.Context, text string) ([]float64, error) {
	c.mu.RLock()
	if vec, ok := c.cache[text]; ok {
		c.mu.RUnlock()
		return vec, nil
	}
	c.mu.RUnlock()

	vec, err := c.base.Embed(ctx, text)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.cache[text] = vec
	c.mu.Unlock()
	return vec, nil
}

func parseArgs(args []string, stderr io.Writer) (benchConfig, bool, error) {
	fs := flag.NewFlagSet("holt-bench", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg benchConfig
	fs.IntVar(&cfg.docs, "docs", defaultDocs, "Number of synthetic memories to seed")
	fs.IntVar(&cfg.warmup, "warmup", defaultWarmup, "Number of warmup queries per scenario")
	fs.IntVar(&cfg.iterations, "iterations", defaultIterations, "Number of timed iterations per scenario")
	fs.Float64Var(&cfg.maxP95MS, "max-p95-ms", 0, "Optional maximum allowed p95 latency in milliseconds (0 = report only)")
	fs.BoolVar(&cfg.asJSON, "json", false, "Emit structured JSON output to stdout")
	fs.StringVar(&cfg.jsonOut, "json-out", "", "Write structured JSON output to file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return benchConfig{}, true, nil
		}
		return benchConfig{}, false, err
	}

	if fs.NArg() > 0 {
		return benchConfig{}, false, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if cfg.docs < 1 {
		return benchConfig{}, false, fmt.Errorf("--docs must be >= 1 (got %d)", cfg.docs)
	}
	if cfg.warmup < 0 {
		return benchConfig{}, false, fmt.Errorf("--warmup must be >= 0 (got %d)", cfg.warmup)
	}
	if cfg.iterations < 1 {
		return benchConfig{}, false, fmt.Errorf("--iterations must be >= 1 (got %d)", cfg.iterations)
	}
	if math.IsNaN(cfg.maxP95MS) || math.IsInf(cfg.maxP95MS, 0) || cfg.maxP95MS < 0 {
		return benchConfig{}, false, fmt.Errorf("--max-p95-ms must be a finite number >= 0 (got %v)", cfg.maxP95MS)
	}

	return cfg, false, nil
}

// computePercentile calculates the p-th percentile (0 <= p <= 100) using linear
// interpolation over a pre-sorted slice of non-empty values.
func computePercentile(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[n-1]
	}
	rank := (p / 100.0) * float64(n-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return sorted[lo]
	}
	frac := rank - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func summarizeSamples(name string, docs int, samplesMS []float64) ScenarioMetrics {
	n := len(samplesMS)
	if n == 0 {
		return ScenarioMetrics{
			Name: name,
			Docs: docs,
		}
	}

	sorted := append([]float64(nil), samplesMS...)
	sort.Float64s(sorted)

	var total float64
	for _, v := range sorted {
		total += v
	}
	mean := total / float64(n)
	var qps float64
	if total > 0 {
		qps = float64(n) / (total / 1000.0)
	}

	return ScenarioMetrics{
		Name:       name,
		Iterations: n,
		Docs:       docs,
		TotalMS:    round4(total),
		MinMS:      round4(sorted[0]),
		MeanMS:     round4(mean),
		P50MS:      round4(computePercentile(sorted, 50)),
		P95MS:      round4(computePercentile(sorted, 95)),
		P99MS:      round4(computePercentile(sorted, 99)),
		MaxMS:      round4(sorted[n-1]),
		QPS:        round2(qps),
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func seedCorpus(ctx context.Context, st *store.Store, docs int) error {
	st.SetDedupThreshold(0)
	st.SetRequireProvenance(false)

	for i := 0; i < docs; i++ {
		tpl := corpusTemplates[i%len(corpusTemplates)]
		tags := make([]string, len(tpl.tags), len(tpl.tags)+1)
		copy(tags, tpl.tags)
		tags = append(tags, fmt.Sprintf("shard-%d", i%5))

		_, _, err := st.UpsertMemory(ctx, store.UpsertInput{
			ID:            fmt.Sprintf("bench-mem-%04d", i),
			Bucket:        tpl.bucket,
			Scope:         tpl.scope,
			Tier:          tpl.tier,
			Title:         fmt.Sprintf("%s #%d", tpl.title, i),
			Content:       fmt.Sprintf("%s Revision %d for %s (%s).", tpl.body, i, tpl.scope, tpl.category),
			Tags:          tags,
			SourceHarness: "holt-bench",
		})
		if err != nil {
			return fmt.Errorf("seed doc %d: %w", i, err)
		}
	}
	return nil
}

func runTimedScenario(name string, docs, warmup, iterations int, fn func(iter int) error) (ScenarioMetrics, error) {
	for i := 0; i < warmup; i++ {
		if err := fn(i); err != nil {
			return ScenarioMetrics{}, fmt.Errorf("%s warmup %d: %w", name, i, err)
		}
	}

	samples := make([]float64, iterations)
	for i := 0; i < iterations; i++ {
		start := time.Now()
		if err := fn(i); err != nil {
			return ScenarioMetrics{}, fmt.Errorf("%s iteration %d: %w", name, i, err)
		}
		samples[i] = float64(time.Since(start).Nanoseconds()) / 1e6
	}

	return summarizeSamples(name, docs, samples), nil
}

func executeBenchmark(ctx context.Context, cfg benchConfig) (BenchmarkReport, error) {
	startTotal := time.Now()

	tmpDir, err := os.MkdirTemp("", "holt-bench-*")
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dbPath := filepath.Join(tmpDir, "bench.db")
	emb := newCachingEmbedder(eval.NewBenchmarkEmbedder())

	seedStore, err := store.Open(dbPath, emb)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("open seed store: %w", err)
	}
	if err := seedCorpus(ctx, seedStore, cfg.docs); err != nil {
		_ = seedStore.Close()
		return BenchmarkReport{}, err
	}
	if err := seedStore.Close(); err != nil {
		return BenchmarkReport{}, fmt.Errorf("close seed store: %w", err)
	}

	activeTemplates := len(corpusTemplates)
	if cfg.docs < activeTemplates {
		activeTemplates = cfg.docs
	}

	// 1 & 3: FTS5-only and filtered FTS5 search against the seeded store without embedder.
	ftsStore, err := store.Open(dbPath, nil)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("open fts store: %w", err)
	}

	ftsMetrics, err := runTimedScenario("fts5_search", cfg.docs, cfg.warmup, cfg.iterations, func(iter int) error {
		tpl := corpusTemplates[iter%activeTemplates]
		res, searchErr := ftsStore.Search(ctx, store.SearchParams{
			Query:   tpl.query,
			Limit:   defaultResultCap,
			NoTrack: true,
		})
		if searchErr != nil {
			return searchErr
		}
		if res.Mode != eval.ModeFTS5Only {
			return fmt.Errorf("unexpected mode %q (want %q)", res.Mode, eval.ModeFTS5Only)
		}
		if res.Count == 0 {
			return fmt.Errorf("fts5_search returned 0 results for query %q", tpl.query)
		}
		return nil
	})
	if err != nil {
		_ = ftsStore.Close()
		return BenchmarkReport{}, err
	}

	filteredMetrics, err := runTimedScenario("filtered_search", cfg.docs, cfg.warmup, cfg.iterations, func(iter int) error {
		tpl := corpusTemplates[iter%activeTemplates]
		res, idxErr := ftsStore.Index(ctx, store.IndexParams{
			Query:  tpl.query,
			Bucket: tpl.bucket,
			Scope:  tpl.scope,
			Tier:   tpl.tier,
			Tag:    tpl.category,
			Limit:  defaultResultCap,
		})
		if idxErr != nil {
			return idxErr
		}
		if res.Mode != eval.ModeFTS5Only {
			return fmt.Errorf("unexpected mode %q (want %q)", res.Mode, eval.ModeFTS5Only)
		}
		if res.Count == 0 {
			return fmt.Errorf("filtered_search returned 0 results for query %q", tpl.query)
		}
		return nil
	})
	if err != nil {
		_ = ftsStore.Close()
		return BenchmarkReport{}, err
	}
	if err := ftsStore.Close(); err != nil {
		return BenchmarkReport{}, fmt.Errorf("close fts store: %w", err)
	}

	// 2: Hybrid FTS5 + in-memory vector search with BenchmarkEmbedder.
	hybridStore, err := store.Open(dbPath, emb)
	if err != nil {
		return BenchmarkReport{}, fmt.Errorf("open hybrid store: %w", err)
	}
	defer func() { _ = hybridStore.Close() }()

	// Pre-compute query vectors for hybrid_search so iterations focus on Holt search latency.
	for i := 0; i < activeTemplates; i++ {
		if _, err := emb.Embed(ctx, corpusTemplates[i].hybridQ); err != nil {
			return BenchmarkReport{}, fmt.Errorf("precompute query embedding %d: %w", i, err)
		}
	}

	hybridMetrics, err := runTimedScenario("hybrid_search", cfg.docs, cfg.warmup, cfg.iterations, func(iter int) error {
		tpl := corpusTemplates[iter%activeTemplates]
		res, searchErr := hybridStore.Search(ctx, store.SearchParams{
			Query:   tpl.hybridQ,
			Limit:   defaultResultCap,
			NoTrack: true,
		})
		if searchErr != nil {
			return searchErr
		}
		if res.Mode != eval.ModeHybrid {
			return fmt.Errorf("unexpected mode %q (want %q)", res.Mode, eval.ModeHybrid)
		}
		if res.Count == 0 {
			return fmt.Errorf("hybrid_search returned 0 results for query %q", tpl.hybridQ)
		}
		return nil
	})
	if err != nil {
		return BenchmarkReport{}, err
	}

	scenarios := []ScenarioMetrics{
		ftsMetrics,
		hybridMetrics,
		filteredMetrics,
	}

	passed := true
	if cfg.maxP95MS > 0 {
		for _, sc := range scenarios {
			if sc.P95MS > cfg.maxP95MS {
				passed = false
				break
			}
		}
	}

	return BenchmarkReport{
		SchemaVersion: 1,
		Benchmark:     "holt_search",
		Docs:          cfg.docs,
		Iterations:    cfg.iterations,
		Warmup:        cfg.warmup,
		ElapsedS:      round4(time.Since(startTotal).Seconds()),
		MaxP95MS:      cfg.maxP95MS,
		Passed:        passed,
		Scenarios:     scenarios,
	}, nil
}

func formatTable(r BenchmarkReport) string {
	var b strings.Builder
	status := "PASS"
	if !r.Passed {
		status = "FAIL"
	}
	fmt.Fprintf(&b, "=== Holt Critical-Path Search Microbenchmark (%s) ===\n", status)
	fmt.Fprintf(&b, "Docs: %d | Warmup: %d | Iterations: %d | Elapsed: %.4fs", r.Docs, r.Warmup, r.Iterations, r.ElapsedS)
	if r.MaxP95MS > 0 {
		fmt.Fprintf(&b, " | Max p95: %.2fms", r.MaxP95MS)
	}
	b.WriteString("\n\n")
	fmt.Fprintf(&b, "  %-18s %9s %9s %9s %9s %9s %10s\n", "Scenario", "Mean(ms)", "p50(ms)", "p95(ms)", "p99(ms)", "Max(ms)", "QPS")
	fmt.Fprintf(&b, "  %-18s %9s %9s %9s %9s %9s %10s\n", "------------------", "---------", "---------", "---------", "---------", "---------", "----------")
	for _, sc := range r.Scenarios {
		fmt.Fprintf(&b, "  %-18s %9.3f %9.3f %9.3f %9.3f %9.3f %10.1f\n",
			sc.Name, sc.MeanMS, sc.P50MS, sc.P95MS, sc.P99MS, sc.MaxMS, sc.QPS)
	}
	return b.String()
}

func writeJSONFile(path string, report BenchmarkReport) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write json file: %w", err)
	}
	return nil
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, helpShown, err := parseArgs(args, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "holt-bench error: %v\n", err)
		return 2
	}
	if helpShown {
		return 0
	}

	report, err := executeBenchmark(context.Background(), cfg)
	if err != nil {
		fmt.Fprintf(stderr, "holt-bench error: %v\n", err)
		return 1
	}

	if outPath := strings.TrimSpace(cfg.jsonOut); outPath != "" {
		if err := writeJSONFile(outPath, report); err != nil {
			fmt.Fprintf(stderr, "holt-bench error: %v\n", err)
			return 1
		}
	}

	if cfg.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(stderr, "holt-bench error: encode json: %v\n", err)
			return 1
		}
	} else {
		fmt.Fprint(stdout, formatTable(report))
	}

	if !report.Passed {
		fmt.Fprintf(stderr, "holt-bench: FAIL one or more scenarios exceeded --max-p95-ms %.4f\n", cfg.maxP95MS)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
