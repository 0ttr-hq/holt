package sitegen

func comparePage() Page {
	return Page{
		Route:       "/compare/",
		FilePath:    "compare/index.html",
		Title:       "Compare Holt vs. Mem0, Zep, and Flat-File Markdown Memory",
		Description: "Side-by-side technical comparison of Holt, Mem0, Zep / Graphiti, and flat-file Markdown agent memory across deployment, storage, hybrid search, MCP, consolidation, and pricing.",
		NavSection:  "compare",
		ArticleType: "WebPage",
		ChangeFreq:  "weekly",
		Priority:    "0.9",
		OGImage:     "/assets/og/compare.png",
		OGImageAlt:  "Compare Holt vs. Mem0, Zep, and flat-file Markdown agent memory.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Compare"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Architecture comparison</p>
  <h1>Holt vs. Mem0, Zep, and flat-file Markdown</h1>
  <p class="lead">Agent memory systems trade off operational simplicity, write-path LLM spend, retrieval quality, and data ownership. Compare concrete implementation differences across all four approaches.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt locally</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
    <a class="btn btn-secondary" href="/benchmarks/">View benchmarks</a>
  </div>
</section>

<section class="section">
  <h2>Full architectural comparison matrix</h2>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Dimension</th>
          <th class="col-holt">Holt</th>
          <th>Mem0</th>
          <th>Zep / Graphiti</th>
          <th>Flat-file Markdown</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><strong>Deployment</strong></td>
          <td class="col-holt">Single static Go binary (<code>CGO_ENABLED=0</code>) or managed Holt Cloud</td>
          <td>Managed SaaS API by default; self-hosted requires Python runtime plus external stores</td>
          <td>Managed Zep Cloud or self-hosted multi-service server stack</td>
          <td>Plain files on local disk or in git</td>
        </tr>
        <tr>
          <td><strong>Storage Engine</strong></td>
          <td class="col-holt">Single pure-Go SQLite file (<code>modernc.org/sqlite</code>, WAL mode)</td>
          <td>Hosted storage or external vector store (Qdrant, Chroma, pgvector) plus optional graph DB</td>
          <td>External graph and relational stores (Postgres, Neo4j, or FalkorDB)</td>
          <td>Unindexed <code>.md</code> files on filesystem</td>
        </tr>
        <tr>
          <td><strong>Hybrid Search</strong></td>
          <td class="col-holt">Built-in SQLite FTS5 BM25 + optional Ollama cosine vectors fused with RRF; FTS5 fallback</td>
          <td>Vector-first retrieval backed by external embedding APIs and vector indexes</td>
          <td>Temporal knowledge graph traversal plus vector and full-text search</td>
          <td>Manual <code>grep</code>/<code>ripgrep</code> or full-file prompt stuffing</td>
        </tr>
        <tr>
          <td><strong>Built-in MCP Server</strong></td>
          <td class="col-holt">Built-in <code>holt mcp</code> stdio server (5 tools, write-gated provenance)</td>
          <td>Separate wrapper or hosted MCP integration</td>
          <td>Separate client or integration layer</td>
          <td>None (relies on generic filesystem read tools)</td>
        </tr>
        <tr>
          <td><strong>Two-Phase Recall</strong></td>
          <td class="col-holt">Native <code>GET /memories/index</code> summaries + <code>POST /memories/batch</code> fetch</td>
          <td>Single-stage search results</td>
          <td>Session and fact retrieval endpoints</td>
          <td>None; often loads entire <code>MEMORY.md</code> into every turn</td>
        </tr>
        <tr>
          <td><strong>Consolidation</strong></td>
          <td class="col-holt">Built-in nightly <code>holt distill</code> (dedup, local LLM merge, decay, prune) plus inline dedup</td>
          <td>LLM fact extraction and reconciliation on every write</td>
          <td>Continuous graph entity and edge extraction during ingestion</td>
          <td>Manual human editing</td>
        </tr>
        <tr>
          <td><strong>Data Locality</strong></td>
          <td class="col-holt">Local-first single SQLite file; optional <code>holt sync</code> to Holt Cloud</td>
          <td>Cloud-hosted by default; self-hosting requires managing vector DB storage</td>
          <td>Cloud-hosted or self-hosted graph database cluster</td>
          <td>100% local files</td>
        </tr>
        <tr>
          <td><strong>Operational Overhead</strong></td>
          <td class="col-holt">One binary, one SQLite file, zero external services required</td>
          <td>API keys and quotas on SaaS, or Python + vector/graph DB ops self-hosted</td>
          <td>Database provisioning, graph indexes, migrations, and service orchestration</td>
          <td>Zero infrastructure; high manual maintenance as notes grow</td>
        </tr>
        <tr>
          <td><strong>License / Pricing</strong></td>
          <td class="col-holt">MIT open source ($0 self-hosted); Holt Cloud Free $0 / Pro $5 / Team $25</td>
          <td>Apache-2.0 OSS / proprietary managed SaaS tiers</td>
          <td>Apache-2.0 OSS (Graphiti) / proprietary Zep Cloud tiers</td>
          <td>Free (plain text)</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>Detailed head-to-head breakdowns</h2>
  <div class="grid">
    <article class="card">
      <h3><a href="/compare/holt-vs-mem0/">Holt vs. Mem0</a></h3>
      <p>Zero-LLM-cost writes and a single static Go binary compared to LLM extraction per write and Python plus vector database stacks.</p>
      <p><a href="/compare/holt-vs-mem0/">Read full comparison</a></p>
    </article>
    <article class="card">
      <h3><a href="/compare/holt-vs-zep/">Holt vs. Zep / Graphiti</a></h3>
      <p>Single-file SQLite hybrid search and nightly distillation compared to external Postgres, Neo4j, or FalkorDB temporal graph services.</p>
      <p><a href="/compare/holt-vs-zep/">Read full comparison</a></p>
    </article>
    <article class="card">
      <h3><a href="/compare/holt-vs-markdown/">Holt vs. Flat-file Markdown</a></h3>
      <p>Two-phase recall, BM25 plus vector RRF, WAL concurrency, and access analytics compared to static <code>MEMORY.md</code> files.</p>
      <p><a href="/compare/holt-vs-markdown/">Read full comparison</a></p>
    </article>
  </div>
</section>

<div class="cta-panel">
  <h3>Test Holt on your own workload</h3>
  <p>Build the binary in seconds with zero external dependencies, or spin up a managed workspace on Holt Cloud.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "When should I pick Holt over Mem0 or Zep?",
				Answer:   "Choose Holt when you want deterministic zero-LLM-cost writes, a single static Go binary backed by one SQLite file, a built-in MCP stdio server, and local-first ownership with an MIT license.",
			},
			{
				Question: "When is a graph engine like Zep or Graphiti a better fit?",
				Answer:   "Choose a temporal knowledge graph if your application depends on multi-hop entity relationship traversals over fast-changing conversational graphs and you are prepared to operate Neo4j, FalkorDB, or managed graph infrastructure.",
			},
			{
				Question: "How fast is Holt compared to scanning Markdown files?",
				Answer:   "Holt searches 600 embedded vectors with hybrid FTS5 and cosine RRF in about 2.3 ms per query using an in-memory float32 vector cache, while returning compact 400-rune summaries first so prompts stay small.",
			},
		},
	}
}

func compareMem0Page() Page {
	return Page{
		Route:       "/compare/holt-vs-mem0/",
		FilePath:    "compare/holt-vs-mem0/index.html",
		Title:       "Holt vs. Mem0: Local SQLite Memory vs. LLM Extraction Stack",
		Description: "Detailed comparison of Holt and Mem0 across write-path LLM costs, single-binary SQLite deployment, built-in MCP stdio support, licensing, and migration.",
		NavSection:  "compare",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.8",
		OGImage:     "/assets/og/compare-mem0.png",
		OGImageAlt:  "Holt vs. Mem0 architecture and cost comparison.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Compare", Path: "/compare/"},
			{Name: "Holt vs. Mem0"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Head-to-head comparison</p>
  <h1>Holt vs. Mem0</h1>
  <p class="lead">Holt stores structured memories in a single SQLite file with zero LLM calls on write. Mem0 relies on LLM-driven fact extraction per write backed by a managed SaaS API or a self-hosted Python and vector database stack.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/migrate-from-mem0/">Migrate from Mem0</a>
    <a class="btn btn-secondary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section class="section">
  <h2>Technical comparison table</h2>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Criteria</th>
          <th class="col-holt">Holt</th>
          <th>Mem0</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><strong>Write-path LLM cost</strong></td>
          <td class="col-holt">$0 LLM token cost on writes. Direct SQLite upsert plus optional local Ollama embedding.</td>
          <td>Calls an LLM on writes to extract, compare, and reconcile candidate facts.</td>
        </tr>
        <tr>
          <td><strong>Runtime and deployment</strong></td>
          <td class="col-holt">Single static Go binary (<code>CGO_ENABLED=0</code>), one SQLite file in WAL mode.</td>
          <td>Managed cloud service or Python SDK requiring external vector store (and optional graph DB).</td>
        </tr>
        <tr>
          <td><strong>Search architecture</strong></td>
          <td class="col-holt">SQLite FTS5 BM25 + cosine vectors combined with RRF; works offline in FTS5-only mode.</td>
          <td>Vector similarity search dependent on external embedding provider and vector database.</td>
        </tr>
        <tr>
          <td><strong>MCP server</strong></td>
          <td class="col-holt">Built-in <code>holt mcp</code> stdio server with 5 tools and write-gated provenance enforcement.</td>
          <td>External MCP server or hosted integration required.</td>
        </tr>
        <tr>
          <td><strong>Two-phase recall</strong></td>
          <td class="col-holt">Built-in <code>GET /memories/index</code> + <code>POST /memories/batch</code> to minimize token bloat.</td>
          <td>Single-stage search returns full memory entries directly.</td>
        </tr>
        <tr>
          <td><strong>Consolidation</strong></td>
          <td class="col-holt">Inline cosine dedup plus scheduled nightly <code>holt distill</code> using a local Ollama model.</td>
          <td>Per-write LLM reconciliation; no standalone local access-weighted distillation pass.</td>
        </tr>
        <tr>
          <td><strong>License and hosted pricing</strong></td>
          <td class="col-holt">MIT open source ($0 self-hosted); Holt Cloud Free $0 / Pro $5 / Team $25.</td>
          <td>Apache-2.0 OSS package; proprietary managed SaaS platform with usage-based plans.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>Key engineering trade-offs</h2>
  <h3>1. Zero-LLM-cost writes vs. extraction on every write</h3>
  <p>Mem0 runs an extraction prompt over incoming conversation turns to infer facts and decide whether to add, update, or delete records. That adds latency, third-party API dependency, and token spend on every write. Holt keeps the write path deterministic: agents store concise memories via HTTP or <code>memory_add</code> with provenance (<code>source_ref</code> and <code>author_profile</code>), passive cosine deduplication prevents near-duplicates automatically, and optional nightly <code>holt distill</code> performs heavier merging offline on your own schedule.</p>

  <h3>2. Single static binary vs. multi-component stack</h3>
  <p>Self-hosting Mem0 means maintaining a Python runtime, an embedding API key, and a vector store such as Qdrant, Chroma, or pgvector (plus Neo4j if graph memory is enabled). Holt compiles to one static Go executable with embedded pure-Go SQLite. Backups are a single <code>VACUUM INTO</code> SQLite snapshot.</p>

  <h3>3. Exact keyword fidelity alongside semantic recall</h3>
  <p>Engineering agents routinely search for error codes, flag names, file paths, and ticket identifiers where pure vector search blurs exact matches. Holt indexes every record in SQLite FTS5 BM25 alongside deterministic entity mentions (<code>@handles</code>, <code>org/repo</code>, proper nouns) and fuses those rankings with optional cosine vectors via RRF.</p>

  <h3>When Mem0 fits better</h3>
  <p>If your product feeds raw unstructured consumer chat transcripts straight into a memory endpoint and wants an LLM to extract user preferences automatically without agent-side tool calls, Mem0's extraction pipeline matches that workflow.</p>
</section>

<div class="cta-panel">
  <h3>Move your existing Mem0 records in five steps</h3>
  <p>Follow the <a href="/docs/migrate-from-mem0/">Mem0 to Holt migration guide</a> to export JSON, import into SQLite, and verify MCP stdio recall.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/migrate-from-mem0/">Open migration guide</a>
    <a class="btn btn-secondary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "Can Holt run without OpenAI or external embedding API keys?",
				Answer:   "Yes. Holt runs completely locally using SQLite FTS5 BM25 search and optional local Ollama embeddings (default nomic-embed-text), with zero external API keys required.",
			},
			{
				Question: "Does Holt support write deduplication like Mem0?",
				Answer:   "Yes. Holt performs inline passive cosine deduplication on writes (default threshold 0.92 in merge or link mode) and ships holt distill for nightly near-duplicate merging and pruning.",
			},
			{
				Question: "How do I migrate memories out of Mem0 into Holt?",
				Answer:   "Export your Mem0 records to JSON with get_all, post them to Holt POST /memories with bucket, scope, and provenance fields, and verify search results. Full scripts are in the Mem0 migration guide.",
			},
		},
	}
}

func compareZepPage() Page {
	return Page{
		Route:       "/compare/holt-vs-zep/",
		FilePath:    "compare/holt-vs-zep/index.html",
		Title:       "Holt vs. Zep and Graphiti: Single SQLite File vs. Graph Stack",
		Description: "Technical comparison of Holt against Zep and Graphiti across storage infrastructure, hybrid FTS5 and cosine RRF search, nightly consolidation, and operational complexity.",
		NavSection:  "compare",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.8",
		OGImage:     "/assets/og/compare-zep.png",
		OGImageAlt:  "Holt vs. Zep and Graphiti architecture comparison.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Compare", Path: "/compare/"},
			{Name: "Holt vs. Zep"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Head-to-head comparison</p>
  <h1>Holt vs. Zep and Graphiti</h1>
  <p class="lead">Holt keeps agent memory inside a single pure-Go SQLite file served by one static binary. Zep and Graphiti model temporal knowledge graphs backed by external graph and relational databases.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt locally</a>
    <a class="btn btn-secondary" href="/benchmarks/">Review benchmarks</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section class="section">
  <h2>Technical comparison table</h2>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Criteria</th>
          <th class="col-holt">Holt</th>
          <th>Zep / Graphiti</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><strong>Storage backend</strong></td>
          <td class="col-holt">Single SQLite file (<code>modernc.org/sqlite</code>, WAL mode), zero external DBs.</td>
          <td>External Neo4j, FalkorDB, or Postgres services required for graph and session state.</td>
        </tr>
        <tr>
          <td><strong>Binary and runtime</strong></td>
          <td class="col-holt">Zero-dependency static Go binary (<code>CGO_ENABLED=0</code>).</td>
          <td>Managed Zep Cloud or Python/service containers connected to graph DBs.</td>
        </tr>
        <tr>
          <td><strong>Retrieval model</strong></td>
          <td class="col-holt">SQLite FTS5 BM25 + cosine similarity fused via RRF, optional recency decay, entity mentions.</td>
          <td>Temporal knowledge graph traversal combined with semantic and keyword search.</td>
        </tr>
        <tr>
          <td><strong>Consolidation</strong></td>
          <td class="col-holt">Scheduled <code>holt distill</code> dedup, local Ollama merge, access-score decay, and pruning.</td>
          <td>LLM-driven entity, edge, and fact extraction on ingestion episodes.</td>
        </tr>
        <tr>
          <td><strong>Built-in MCP stdio</strong></td>
          <td class="col-holt">Native <code>holt mcp</code> subcommand with 5 tools and two-phase recall.</td>
          <td>Requires separate MCP bridge or SDK client integration.</td>
        </tr>
        <tr>
          <td><strong>Operational footprint</strong></td>
          <td class="col-holt">One process, one file, point-in-time <code>VACUUM INTO</code> snapshots.</td>
          <td>Multi-container or managed cloud cluster with graph schema and index management.</td>
        </tr>
        <tr>
          <td><strong>License</strong></td>
          <td class="col-holt">MIT (entire engine, CLI, HTTP API, MCP server, distill).</td>
          <td>Apache-2.0 (Graphiti OSS) / proprietary Zep Cloud platform.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>When to choose Holt vs. Zep / Graphiti</h2>
  <h3>Choose Holt when operational simplicity and local ownership matter</h3>
  <ul>
    <li>You want coding agents (Claude Code, Cursor, Codex CLI) sharing durable memory over <code>holt mcp</code> on a workstation or single server without provisioning Neo4j or FalkorDB.</li>
    <li>You want predictable latency (~2.3 ms hybrid search across 600 vectors) and zero mandatory LLM inference on every write.</li>
    <li>You want SQLite WAL backups, deterministic entity mention indexing, and access-weighted nightly consolidation (<code>holt distill</code>) inside an MIT-licensed binary.</li>
  </ul>

  <h3>Choose Zep / Graphiti when multi-hop temporal graphs are the core requirement</h3>
  <ul>
    <li>Your application queries multi-hop entity relationships across large customer interaction histories (for example, tracking changing roles, accounts, and event timelines over months).</li>
    <li>Your team already runs managed Zep Cloud or maintains dedicated graph database infrastructure and accepts per-episode LLM graph-extraction costs.</li>
  </ul>
</section>

<div class="cta-panel">
  <h3>Verify Holt retrieval quality locally</h3>
  <p>Run <code>CGO_ENABLED=0 go run ./cmd/holt-eval</code> to measure Holt's FTS5 and hybrid RRF recall on the golden query benchmark, or start self-hosting in one command.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="/benchmarks/">See benchmark results</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "Does Holt track entities without a graph database?",
				Answer:   "Yes. Holt performs deterministic mention extraction for proper nouns, @handles, and org/repo identifiers on write, indexes those mentions in SQLite FTS5, and returns them on retrieval without needing Neo4j or FalkorDB.",
			},
			{
				Question: "How does Holt handle outdated or contradictory memories?",
				Answer:   "holt distill consolidates fragmented topics with a local Ollama model, resolves contradictions by preferring newer facts, decays stale access scores, and prunes low-relevance entries.",
			},
			{
				Question: "Can Holt synchronize across machines without running a database cluster?",
				Answer:   "Yes. Use GET /sync/snapshot for consistent point-in-time SQLite WAL backups or run holt sync to push local SQLite records idempotently to Holt Cloud.",
			},
		},
	}
}

func compareMarkdownPage() Page {
	return Page{
		Route:       "/compare/holt-vs-markdown/",
		FilePath:    "compare/holt-vs-markdown/index.html",
		Title:       "Holt vs. Flat-File Markdown Memory (MEMORY.md and notes/*.md)",
		Description: "Compare Holt SQLite agent memory against flat-file Markdown memory across context-window pressure, BM25 and vector RRF search, concurrent WAL writes, access analytics, and deduplication.",
		NavSection:  "compare",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.8",
		OGImage:     "/assets/og/compare-markdown.png",
		OGImageAlt:  "Holt vs. flat-file Markdown memory comparison.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Compare", Path: "/compare/"},
			{Name: "Holt vs. Markdown"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Head-to-head comparison</p>
  <h1>Holt vs. flat-file Markdown memory</h1>
  <p class="lead">Markdown files like <code>MEMORY.md</code> work for the first 20 notes. Once multiple agents read and write hundreds of project facts, flat files inflate context windows, miss paraphrases, and collide on concurrent edits.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/migrate-from-markdown/">Migrate Markdown to Holt</a>
    <a class="btn btn-secondary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section class="section">
  <h2>Technical comparison table</h2>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Criteria</th>
          <th class="col-holt">Holt</th>
          <th>Flat-file Markdown</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><strong>Context-window usage</strong></td>
          <td class="col-holt">Two-phase recall (<code>memory_index</code> summaries then selective <code>memory_fetch</code>).</td>
          <td>Injects full <code>MEMORY.md</code> on every turn or forces multi-step file reads.</td>
        </tr>
        <tr>
          <td><strong>Search quality</strong></td>
          <td class="col-holt">FTS5 BM25 + optional Ollama cosine RRF (0.9299 MRR, 0.9706 Recall@5 on golden set).</td>
          <td>Literal <code>grep</code>/<code>ripgrep</code> misses synonyms, paraphrases, and ranking signals.</td>
        </tr>
        <tr>
          <td><strong>Concurrent writes</strong></td>
          <td class="col-holt">SQLite WAL transactions with atomic upserts and optional per-profile write rate limits.</td>
          <td>Concurrent agents risk last-write-wins clobbers and git merge conflicts.</td>
        </tr>
        <tr>
          <td><strong>Access analytics</strong></td>
          <td class="col-holt">Tracks <code>access_count</code>, <code>occurrence_count</code>, <code>last_accessed_at</code>, and <code>GET /analytics</code>.</td>
          <td>No record of which notes are useful versus stale clutter.</td>
        </tr>
        <tr>
          <td><strong>Deduplication and pruning</strong></td>
          <td class="col-holt">Inline passive cosine dedup (default 0.92) plus nightly <code>holt distill</code> consolidation.</td>
          <td>Duplicate bullets accumulate until a human cleans the file by hand.</td>
        </tr>
        <tr>
          <td><strong>Namespace isolation</strong></td>
          <td class="col-holt">Explicit <code>personal</code>/<code>team</code> buckets and <code>scope</code> / <code>profile:*</code> isolation.</td>
          <td>Ad-hoc directory conventions without query-time enforcement.</td>
        </tr>
        <tr>
          <td><strong>Portability</strong></td>
          <td class="col-holt">Single local SQLite file with standard SQL access and <code>holt sync</code> to Holt Cloud.</td>
          <td>Plain text files in a directory or repository.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>Why flat-file memory breaks down at scale</h2>
  <h3>1. Context-window bloat on every prompt</h3>
  <p>Stuffing a growing <code>MEMORY.md</code> file into every system prompt burns thousands of tokens on unrelated history. Holt's two-phase recall lets an agent inspect 400-rune summaries via <code>memory_index</code> and fetch only the two or three records relevant to the current task.</p>

  <h3>2. Paraphrase and conceptual queries fail under grep</h3>
  <p>Exact string search finds an identifier only when the agent guesses the exact spelling. On the <code>holt-golden-queries-v1</code> benchmark, combining SQLite FTS5 with Ollama vector RRF raises <code>paraphrase_semantic</code> Recall@5 from 0.5714 to 0.8571 while keeping 1.0000 Recall@5 on exact keyword lookups.</p>

  <h3>3. Concurrent multi-agent safety</h3>
  <p>When parallel coding agents write discoveries at the same time, editing a shared Markdown file creates race conditions. Holt coordinates writes through SQLite WAL mode with bearer auth, provenance fields, and passive duplicate merging.</p>
</section>

<div class="cta-panel">
  <h3>Keep your existing notes, upgrade the retrieval engine</h3>
  <p>Import <code>MEMORY.md</code> and <code>notes/*.md</code> in minutes using the <a href="/docs/migrate-from-markdown/">Markdown migration guide</a>.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/migrate-from-markdown/">Open migration guide</a>
    <a class="btn btn-secondary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "When is a flat MEMORY.md file still sufficient?",
				Answer:   "A single Markdown file works well for a tiny list of static repo rules under a few kilobytes that every prompt genuinely needs. Once memory grows past a single screen or spans multiple agents and projects, indexed recall saves tokens and improves accuracy.",
			},
			{
				Question: "Can Holt store Markdown-formatted bodies inside each memory?",
				Answer:   "Yes. Memory content fields accept plain text or Markdown snippets verbatim and return them intact on memory_fetch or GET /memories/{id}.",
			},
			{
				Question: "How do I know which memories are actually being used?",
				Answer:   "Call GET /analytics to inspect top_accessed memories, top_occurrences, bucket/scope totals, and recent access_log entries.",
			},
		},
	}
}
