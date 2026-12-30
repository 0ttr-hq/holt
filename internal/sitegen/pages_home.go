package sitegen

func homePage() Page {
	return Page{
		Route:       "/",
		FilePath:    "index.html",
		Title:       "Holt: Single-Binary SQLite Memory Engine for AI Agents",
		Description: "Holt is a zero-dependency Go memory engine for AI agents with pure-Go SQLite FTS5, optional Ollama vector RRF search, two-phase recall, and a built-in MCP stdio server.",
		NavSection:  "home",
		ArticleType: "WebSite",
		ChangeFreq:  "weekly",
		Priority:    "1.0",
		OGImage:     "/assets/og/home.png",
		OGImageAlt:  "Holt: Single-binary SQLite memory engine for AI agents by 0ttr.",
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Open-source agent memory engine</p>
  <h1>Your data never leaves. Your agent remembers what matters.</h1>
  <p class="lead">Holt ships the full AI agent memory stack in one static Go binary (<code>CGO_ENABLED=0</code>). Store memories in a single pure-Go SQLite file with FTS5 full-text search, optional Ollama vector Reciprocal Rank Fusion (RRF), a built-in 5-tool MCP stdio server, two-phase recall, access analytics, WAL snapshot sync, and nightly consolidation.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt locally</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
    <a class="btn btn-secondary" href="/compare/">Compare alternatives</a>
    <a class="btn btn-secondary" href="/benchmarks/">View benchmarks</a>
  </div>
</section>

<section class="section">
  <h2>Measured performance out of the box</h2>
  <p>Every search metric below comes from the reproducible benchmark suite inside the <code>0ttr-hq/holt</code> repository.</p>
  <div class="metric-grid">
    <div class="metric-card">
      <div class="metric-value">0.9299</div>
      <div class="metric-label">Hybrid MRR (34 golden queries)</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">0.9706</div>
      <div class="metric-label">Hybrid Recall@5</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">~2.3 ms</div>
      <div class="metric-label">Hybrid search over 600 vectors</div>
    </div>
    <div class="metric-card">
      <div class="metric-value">0</div>
      <div class="metric-label">LLM calls required on write</div>
    </div>
  </div>
  <p>Inspect full category scores, memory allocation profiles, and local reproduction commands on the <a href="/benchmarks/">Benchmarks page</a>.</p>
</section>

<section id="walkthroughs" class="section">
  <h2>Terminal walkthroughs</h2>
  <p>Both self-hosted SVG recordings below run directly against the local <code>holt</code> binary with zero external CDN dependencies and zero LLM calls on write.</p>
  <div class="demo-grid">
    <figure class="demo-figure">
      <img src="/assets/demos/install-and-write.svg" alt="Terminal walkthrough showing SHA-256 verified single-binary Holt installation, local server startup, healthz check, and a zero-LLM SQLite memory write." width="880" height="636" loading="lazy">
      <figcaption><strong>1. Single-binary install and zero-LLM writes:</strong> Install the 12 MB static Go binary, start <code>holt serve</code> against one SQLite file, and write structured memories directly to disk with zero LLM token cost.</figcaption>
    </figure>
    <figure class="demo-figure">
      <img src="/assets/demos/supersession-and-mcp.svg" alt="Terminal walkthrough showing deterministic temporal supersession when a service port changes from 8080 to 9090 and hybrid MCP memory_search returning stale_claims annotations." width="880" height="614" loading="lazy">
      <figcaption><strong>2. Temporal supersession and hybrid MCP retrieval:</strong> Record a state change and query through <code>holt mcp</code>. Holt ranks the current record first and automatically marks superseded notes with <code>stale_claims</code>.</figcaption>
    </figure>
  </div>
</section>

<section class="section">
  <h2>Core capabilities</h2>
  <div class="grid">
    <article class="card">
      <h3>Single static Go binary</h3>
      <p>Builds with <code>CGO_ENABLED=0</code> using <code>modernc.org/sqlite</code> and the Go standard library. Deploy one binary with zero Python virtual environments, Docker compose files, or external vector clusters.</p>
    </article>
    <article class="card">
      <h3>Hybrid FTS5 and vector RRF</h3>
      <p>Combines SQLite FTS5 BM25 ranking with optional Ollama cosine similarity via Reciprocal Rank Fusion (default <code>k = 60</code>). Falls back cleanly to FTS5-only mode when Ollama is offline.</p>
    </article>
    <article class="card">
      <h3>Built-in 5-tool MCP stdio server</h3>
      <p>Run <code>holt mcp</code> directly from Claude Code, Cursor, or Codex CLI. Exposes <code>memory_search</code>, <code>memory_list</code>, <code>memory_index</code>, <code>memory_fetch</code>, and write-gated <code>memory_add</code> over newline-delimited JSON-RPC 2.0.</p>
    </article>
    <article class="card">
      <h3>Two-phase recall</h3>
      <p>Scan compact 400-rune summaries through <code>GET /memories/index</code> before loading full records with <code>POST /memories/batch</code>. Keeps agent context windows lean and predictable.</p>
    </article>
    <article class="card">
      <h3>Access analytics and WAL sync</h3>
      <p>Tracks <code>access_count</code>, <code>occurrence_count</code>, and <code>access_log</code> rows on every lookup via <code>GET /analytics</code>. Runs SQLite in WAL mode with <code>VACUUM INTO</code> point-in-time snapshots.</p>
    </article>
    <article class="card">
      <h3>Nightly consolidation</h3>
      <p>Run <code>holt distill</code> to merge near-duplicates (<code>cosine &gt; 0.85</code>), condense verbose entries with a local Ollama model, decay stale access scores, and prune low-relevance records.</p>
    </article>
  </div>
</section>

<section class="section">
  <h2>Self-hosted MIT or managed Holt Cloud</h2>
  <p>Run Holt locally for $0 under the MIT license, or sync your existing SQLite database to Holt Cloud using <code>holt login</code> and <code>holt sync</code> when you want hosted multi-device access.</p>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Plan</th>
          <th>Price</th>
          <th>Deployment</th>
          <th>Best fit</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td class="col-holt"><strong>Holt Open Source (MIT)</strong></td>
          <td class="col-holt">$0 forever</td>
          <td class="col-holt">Self-hosted binary + local SQLite</td>
          <td class="col-holt">Local-first workflows, air-gapped hosts, full file ownership</td>
        </tr>
        <tr>
          <td><strong>Holt Cloud Free</strong></td>
          <td>$0 / month</td>
          <td>Managed at <code>holt-cloud.0ttr.com</code></td>
          <td>Individual developers syncing memories across machines</td>
        </tr>
        <tr>
          <td><strong>Holt Cloud Pro</strong></td>
          <td>$5 / month</td>
          <td>Managed with expanded capacity</td>
          <td>Daily agent workloads across multiple workspaces and harnesses</td>
        </tr>
        <tr>
          <td><strong>Holt Cloud Team</strong></td>
          <td>$25 / month</td>
          <td>Managed shared team namespaces</td>
          <td>Engineering teams sharing scoped memory across agents</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>Explore documentation and comparisons</h2>
  <div class="grid">
    <article class="card">
      <h3><a href="/docs/">Technical documentation</a></h3>
      <p>Install Holt from source, configure <code>holt mcp</code> for Claude Code, Cursor, and Codex CLI, and review every CLI command and HTTP endpoint.</p>
    </article>
    <article class="card">
      <h3><a href="/compare/">Architecture comparisons</a></h3>
      <p>Compare Holt side by side against <a href="/compare/holt-vs-mem0/">Mem0</a>, <a href="/compare/holt-vs-zep/">Zep / Graphiti</a>, and <a href="/compare/holt-vs-markdown/">flat-file Markdown memory</a>.</p>
    </article>
    <article class="card">
      <h3><a href="/docs/migrate-from-mem0/">Migration guides</a></h3>
      <p>Import existing <a href="/docs/migrate-from-mem0/">Mem0 JSON exports</a> or <a href="/docs/migrate-from-markdown/">Markdown note folders</a> into Holt SQLite and verify recall parity.</p>
    </article>
  </div>
</section>`,
		FAQs: []FAQItem{
			{
				Question: "Does Holt require Docker, Python, or an external vector database?",
				Answer:   "No. Holt compiles to a single static Go binary with CGO_ENABLED=0 and stores all memories, full-text indexes, and optional embeddings inside one SQLite file.",
			},
			{
				Question: "Does Holt call an LLM when saving a memory?",
				Answer:   "No. Writes store structured records directly in SQLite with zero LLM token cost. Optional local Ollama embeddings compute vectors for hybrid search, and optional nightly holt distill runs consolidation on your schedule.",
			},
			{
				Question: "Can I start locally and move to Holt Cloud later?",
				Answer:   "Yes. Run holt login followed by holt sync --db ~/.memory-service/memory.db to upload your local SQLite records idempotently while preserving memory IDs and verifying search parity.",
			},
		},
	}
}

func notFoundPage() Page {
	return Page{
		Route:       "/404.html",
		FilePath:    "404.html",
		Title:       "Page Not Found | Holt",
		Description: "The requested page on holt.0ttr.com does not exist.",
		NavSection:  "",
		NoIndex:     true,
		BodyHTML: `<section class="hero">
  <p class="eyebrow accent-coral">HTTP 404</p>
  <h1>Page not found</h1>
  <p class="lead">The route you requested does not exist on <code>holt.0ttr.com</code>. Use one of the verified sections below.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/">Return home</a>
    <a class="btn btn-secondary" href="/docs/">Read Docs</a>
    <a class="btn btn-secondary" href="/compare/">Compare Holt</a>
    <a class="btn btn-secondary" href="/benchmarks/">View Benchmarks</a>
  </div>
</section>`,
	}
}
