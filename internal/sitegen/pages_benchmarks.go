package sitegen

func benchmarksPage() Page {
	return Page{
		Route:       "/benchmarks/",
		FilePath:    "benchmarks/index.html",
		Title:       "Holt Benchmarks: Golden Query Search Quality and Go Microbenchmarks",
		Description: "Reproducible Holt search quality benchmarks (MRR and Recall@5 on holt-golden-queries-v1) and Go store microbenchmarks comparing Float32VecCache against SQLiteScan.",
		NavSection:  "benchmarks",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.9",
		OGImage:     "/assets/og/benchmarks.png",
		OGImageAlt:  "Holt search quality and latency benchmarks.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Benchmarks"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Reproducible benchmarks</p>
  <h1>Search quality and latency benchmarks</h1>
  <p class="lead">Every number on this page comes directly from executable benchmarks shipped inside <code>0ttr-hq/holt</code>: the <code>cmd/holt-eval</code> golden query harness and Go <code>testing.B</code> microbenchmarks in <code>internal/store</code>.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/benchmarks/#reproduce">Reproduce locally</a>
    <a class="btn btn-secondary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section id="search-quality" class="section">
  <h2>Search quality: <code>holt-golden-queries-v1</code></h2>
  <p>Dataset: <strong>40 memories, 34 queries</strong> across 5 retrieval categories (<code>disambiguation</code>, <code>exact_keyword</code>, <code>natural_language</code>, <code>paraphrase_semantic</code>, and <code>scoped_lookup</code>). Both <code>fts5_only</code> and <code>hybrid</code> (FTS5 BM25 + cosine RRF) modes run in CI via <code>make test</code>.</p>

  <div class="metric-grid">
    <div class="metric-card">
      <div class="metric-value">0.8750</div>
      <div class="metric-label">fts5_only MRR (threshold 0.7500)</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">0.9118</div>
      <div class="metric-label">fts5_only Recall@5 (threshold 0.8000)</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">0.9299</div>
      <div class="metric-label">hybrid MRR (threshold 0.8500)</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">0.9706</div>
      <div class="metric-label">hybrid Recall@5 (threshold 0.9000)</div>
    </div>
  </div>

  <h3>Overall summary</h3>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Search mode</th>
          <th>MRR</th>
          <th>MRR threshold</th>
          <th>Recall@5</th>
          <th>Recall@5 threshold</th>
          <th>Status</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>fts5_only</code> (SQLite FTS5 BM25)</td>
          <td>0.8750</td>
          <td>0.7500</td>
          <td>0.9118</td>
          <td>0.8000</td>
          <td>PASS</td>
        </tr>
        <tr>
          <td class="col-holt"><strong><code>hybrid</code> (FTS5 + cosine RRF)</strong></td>
          <td class="col-holt"><strong>0.9299</strong></td>
          <td class="col-holt">0.8500</td>
          <td class="col-holt"><strong>0.9706</strong></td>
          <td class="col-holt">0.9000</td>
          <td class="col-holt"><strong>PASS</strong></td>
        </tr>
      </tbody>
    </table>
  </div>

  <h3>Per-category breakdown</h3>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Category</th>
          <th>Queries</th>
          <th>fts5_only MRR</th>
          <th>fts5_only Recall@5</th>
          <th class="col-holt">hybrid MRR</th>
          <th class="col-holt">hybrid Recall@5</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>disambiguation</code></td>
          <td>7</td>
          <td>1.0000</td>
          <td>1.0000</td>
          <td class="col-holt">1.0000</td>
          <td class="col-holt">1.0000</td>
        </tr>
        <tr>
          <td><code>exact_keyword</code></td>
          <td>6</td>
          <td>1.0000</td>
          <td>1.0000</td>
          <td class="col-holt">1.0000</td>
          <td class="col-holt">1.0000</td>
        </tr>
        <tr>
          <td><code>natural_language</code></td>
          <td>8</td>
          <td>1.0000</td>
          <td>1.0000</td>
          <td class="col-holt">1.0000</td>
          <td class="col-holt">1.0000</td>
        </tr>
        <tr>
          <td><code>scoped_lookup</code></td>
          <td>6</td>
          <td>1.0000</td>
          <td>1.0000</td>
          <td class="col-holt">1.0000</td>
          <td class="col-holt">1.0000</td>
        </tr>
        <tr>
          <td><code>paraphrase_semantic</code></td>
          <td>7</td>
          <td>0.3929</td>
          <td>0.5714</td>
          <td class="col-holt"><strong>0.6595</strong></td>
          <td class="col-holt"><strong>0.8571</strong></td>
        </tr>
      </tbody>
    </table>
  </div>
  <p>Hybrid RRF preserves 1.0000 MRR and 1.0000 Recall@5 across exact keywords, scoped lookups, natural-language queries, and disambiguation while lifting <code>paraphrase_semantic</code> MRR from 0.3929 to 0.6595 and Recall@5 from 0.5714 to 0.8571.</p>
</section>

<section id="microbenchmarks" class="section">
  <h2>Go store microbenchmarks (600 vectors)</h2>
  <p>Measured with <code>CGO_ENABLED=0 go test -bench=. -benchmem -run=^$ ./internal/store</code>. Holt keeps normalized float32 embeddings in an in-memory cache (<code>Float32VecCache</code>) synchronized with SQLite writes, avoiding repeated full-table JSON decoding on every vector query.</p>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Benchmark</th>
          <th>Latency</th>
          <th>Allocated memory</th>
          <th>Allocations</th>
          <th>Notes</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td class="col-holt"><code>BenchmarkHybridSearch600Vectors</code></td>
          <td class="col-holt">~2.3 ms/op</td>
          <td class="col-holt">~205 KB/op</td>
          <td class="col-holt">959 allocs/op</td>
          <td class="col-holt">End-to-end FTS5 + cosine RRF search over 600 embedded memories</td>
        </tr>
        <tr>
          <td class="col-holt"><code>Float32VecCache</code> (600 vectors)</td>
          <td class="col-holt">~1.6 ms/op</td>
          <td class="col-holt">~205 KB/op</td>
          <td class="col-holt">Cached float32 slice</td>
          <td class="col-holt">Over 100x faster than scanning and decoding JSON blobs from SQLite</td>
        </tr>
        <tr>
          <td><code>SQLiteScan</code> (600 vectors baseline)</td>
          <td>~182 ms/op</td>
          <td>~38.9 MB/op</td>
          <td>Full row scan + decode</td>
          <td>Uncached baseline reading embedding JSON from SQLite on every query</td>
        </tr>
      </tbody>
    </table>
  </div>
  <p class="muted">Exact nanosecond timings vary by CPU generation and frequency; the relative speedup from <code>Float32VecCache</code> over <code>SQLiteScan</code> stays above 100x with roughly 190x lower per-query memory allocation.</p>
</section>

<section id="reproduce" class="section">
  <h2>Reproduce both benchmarks locally</h2>
  <p>Clone the repository and run both benchmark suites offline with zero API keys or external services:</p>
  <pre><code>git clone https://github.com/0ttr-hq/holt.git
cd holt

# 1. Golden query search quality harness (fts5_only and hybrid RRF)
CGO_ENABLED=0 go run ./cmd/holt-eval

# 2. Pure-Go SQLite and Float32VecCache microbenchmarks
CGO_ENABLED=0 go test -bench=. -benchmem -run=^$ ./internal/store</code></pre>
</section>

<div class="cta-panel">
  <h3>Put Holt to work in your agent stack</h3>
  <p>Install Holt locally in one build command, compare against <a href="/compare/">Mem0, Zep, and Markdown</a>, or start on Holt Cloud.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt locally</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
    <a class="btn btn-secondary" href="/docs/">Read Docs</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "Do I need Ollama installed to run cmd/holt-eval?",
				Answer:   "No. cmd/holt-eval runs offline using a deterministic local evaluation embedder so CI and contributors reproduce identical MRR and Recall@5 scores without external services.",
			},
			{
				Question: "Why is Float32VecCache over 100x faster than SQLiteScan?",
				Answer:   "SQLiteScan reads and decodes every embedding vector from SQLite on each search (~38.9 MB/op across 600 vectors). Float32VecCache holds contiguous float32 vectors in memory (~205 KB/op per query) and updates incrementally on writes.",
			},
			{
				Question: "Does Holt still pass search benchmarks without vector embeddings?",
				Answer:   "Yes. In fts5_only mode, Holt achieves 0.8750 MRR (threshold 0.7500) and 0.9118 Recall@5 (threshold 0.8000), including 1.0000 Recall@5 on disambiguation, exact_keyword, natural_language, and scoped_lookup.",
			},
		},
	}
}
