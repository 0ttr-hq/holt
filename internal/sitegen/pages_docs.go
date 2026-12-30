package sitegen

func docsPage() Page {
	return Page{
		Route:       "/docs/",
		FilePath:    "docs/index.html",
		Title:       "Holt Documentation: Install, CLI, MCP Stdio, and HTTP API",
		Description: "Build and run Holt from source, configure the built-in 5-tool MCP stdio server for Claude Code, Cursor, and Codex CLI, and use two-phase recall over HTTP.",
		NavSection:  "docs",
		ArticleType: "TechArticle",
		ChangeFreq:  "weekly",
		Priority:    "0.9",
		OGImage:     "/assets/og/docs.png",
		OGImageAlt:  "Holt technical documentation: install, CLI, MCP stdio, and HTTP API reference.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Docs"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Documentation</p>
  <h1>Holt technical reference</h1>
  <p class="lead">Install the single static Go binary, connect <code>holt mcp</code> to your coding agents, and query durable SQLite memory with two-phase recall.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Quick install</a>
    <a class="btn btn-secondary" href="/docs/#mcp">MCP client setup</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section id="install" class="section">
  <h2>Build and run from source</h2>
  <p>Holt compiles with <code>CGO_ENABLED=0</code> and requires only Go 1.24 or newer. No C toolchain, Python runtime, or external database daemon is needed.</p>
  <pre><code>git clone https://github.com/0ttr-hq/holt.git
cd holt

CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt

export HOLT_TOKEN="$(openssl rand -base64 32)"
./holt serve</code></pre>
  <p>Confirm that the HTTP server is up and serving SQLite health telemetry:</p>
  <pre><code>curl -s http://127.0.0.1:8790/healthz</code></pre>
  <div class="callout">
    <p><strong>Optional Ollama vectors:</strong> Holt connects to <code>http://127.0.0.1:11434/api/embed</code> with <code>nomic-embed-text</code> by default. Pass <code>--ollama-url ""</code> to run strictly in FTS5-only mode. If Ollama is unreachable, Holt falls back to FTS5 automatically without failing writes or queries.</p>
  </div>
  <figure class="demo-figure">
    <img src="/assets/demos/install-and-write.svg" alt="Terminal walkthrough showing SHA-256 verified single-binary Holt installation and a zero-LLM SQLite memory write." width="880" height="636" loading="lazy">
    <figcaption><strong>Walkthrough:</strong> Single-binary install, <code>holt serve</code> startup, and zero-LLM memory write.</figcaption>
  </figure>
</section>

<section id="cli" class="section">
  <h2>CLI subcommands</h2>
  <p>Every server, MCP bridge, maintenance job, and cloud promotion workflow ships inside the same <code>holt</code> binary.</p>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Subcommand</th>
          <th>Purpose</th>
          <th>Common flags</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>holt serve</code></td>
          <td>Start the HTTP memory API backed by pure-Go SQLite in WAL mode.</td>
          <td><code>--host</code>, <code>--port</code>, <code>--db</code>, <code>--token</code>, <code>--ollama-url</code>, <code>--webhook-url</code></td>
        </tr>
        <tr>
          <td><code>holt mcp</code></td>
          <td>Run the built-in newline-delimited JSON-RPC 2.0 MCP stdio server.</td>
          <td><code>-url</code>, <code>-token-file</code>, <code>-allow-write</code>, <code>-harness</code>, <code>-profile</code></td>
        </tr>
        <tr>
          <td><code>holt distill</code></td>
          <td>Run nightly memory consolidation: near-duplicate merge, LLM condensing, decay, and pruning.</td>
          <td><code>--db</code>, <code>--ollama-url</code>, <code>--model</code>, <code>--dry-run</code>, <code>--json</code></td>
        </tr>
        <tr>
          <td><code>holt login</code></td>
          <td>Authenticate with Holt Cloud via loopback browser callback or bearer token.</td>
          <td><code>--cloud-url</code>, <code>--token</code>, <code>--no-browser</code></td>
        </tr>
        <tr>
          <td><code>holt sync</code></td>
          <td>Upload a local SQLite database to Holt Cloud idempotently and verify FTS5 and vector parity.</td>
          <td><code>--db</code>, <code>--batch-size</code>, <code>--dry-run</code>, <code>--skip-verify</code></td>
        </tr>
        <tr>
          <td><code>holt telemetry</code></td>
          <td>Inspect or reset strictly opt-in, local-only event counters (<code>status</code>, <code>show</code>, <code>reset</code>).</td>
          <td><code>--json</code>, <code>--telemetry-file</code></td>
        </tr>
        <tr>
          <td><code>holt feedback</code></td>
          <td>Build a zero-PII diagnostic report and pre-filled GitHub issue URL offline.</td>
          <td><code>--kind</code>, <code>--title</code>, <code>--body</code>, <code>--out</code>, <code>--json</code></td>
        </tr>
        <tr>
          <td><code>holt version</code></td>
          <td>Print the compiled release identifier (<code>holt 1.0.0</code>).</td>
          <td>None</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section id="mcp" class="section">
  <h2>MCP stdio server configuration</h2>
  <p><code>holt mcp</code> exposes 5 tools over stdio with zero third-party bridge scripts: <code>memory_search</code>, <code>memory_list</code>, <code>memory_index</code>, <code>memory_fetch</code>, and write-gated <code>memory_add</code>. Reads work by default; set <code>HOLT_MCP_ALLOW_WRITE=1</code> (or pass <code>-allow-write</code>) to enable writes with mandatory provenance metadata (<code>source_ref</code> and <code>author_profile</code>).</p>
  <figure class="demo-figure">
    <img src="/assets/demos/supersession-and-mcp.svg" alt="Terminal walkthrough showing temporal supersession and hybrid MCP memory_search JSON-RPC output." width="880" height="614" loading="lazy">
    <figcaption><strong>Walkthrough:</strong> Deterministic temporal supersession and hybrid retrieval over <code>holt mcp</code>.</figcaption>
  </figure>

  <h3>Claude Code (<code>.mcp.json</code> or <code>~/.claude.json</code>)</h3>
  <pre><code>{
  "mcpServers": {
    "holt": {
      "command": "/usr/local/bin/holt",
      "args": ["mcp"],
      "env": {
        "HOLT_URL": "http://127.0.0.1:8790",
        "HOLT_TOKEN_FILE": "~/.memory-service/token",
        "HOLT_MCP_HARNESS": "claude-code",
        "HOLT_MCP_ALLOW_WRITE": "1"
      }
    }
  }
}</code></pre>

  <h3>Cursor (<code>.cursor/mcp.json</code>)</h3>
  <pre><code>{
  "mcpServers": {
    "holt": {
      "command": "/usr/local/bin/holt",
      "args": ["mcp"],
      "env": {
        "HOLT_URL": "http://127.0.0.1:8790",
        "HOLT_TOKEN_FILE": "~/.memory-service/token",
        "HOLT_MCP_HARNESS": "cursor"
      }
    }
  }
}</code></pre>

  <h3>Codex CLI (<code>~/.codex/config.toml</code> or JSON MCP block)</h3>
  <pre><code>{
  "mcpServers": {
    "holt": {
      "command": "/usr/local/bin/holt",
      "args": ["mcp"],
      "env": {
        "HOLT_URL": "http://127.0.0.1:8790",
        "HOLT_TOKEN_FILE": "~/.memory-service/token",
        "HOLT_MCP_HARNESS": "codex"
      }
    }
  }
}</code></pre>

  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>MCP tool</th>
          <th>Mode</th>
          <th>HTTP route</th>
          <th>Purpose</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>memory_search</code></td>
          <td>Read</td>
          <td><code>GET /memories/search</code></td>
          <td>Hybrid FTS5 BM25 + cosine RRF search across buckets and scopes.</td>
        </tr>
        <tr>
          <td><code>memory_list</code></td>
          <td>Read</td>
          <td><code>GET /memories/search?q=</code></td>
          <td>List recent memories ordered by update timestamp.</td>
        </tr>
        <tr>
          <td><code>memory_index</code></td>
          <td>Read</td>
          <td><code>GET /memories/index</code></td>
          <td>Two-phase recall phase 1: return lightweight 400-rune summaries.</td>
        </tr>
        <tr>
          <td><code>memory_fetch</code></td>
          <td>Read</td>
          <td><code>POST /memories/batch</code></td>
          <td>Two-phase recall phase 2: fetch full record bodies for selected IDs.</td>
        </tr>
        <tr>
          <td><code>memory_add</code></td>
          <td>Write-gated</td>
          <td><code>POST /memories</code></td>
          <td>Create or upsert a memory with required <code>source_ref</code> and <code>author_profile</code>.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section id="two-phase-recall" class="section">
  <h2>Two-phase recall and HTTP API overview</h2>
  <p>Loading dozens of full memory bodies into an agent prompt wastes tokens and crowds out code context. Holt splits retrieval into two explicit steps.</p>
  <h3>Phase 1: Scan compact summaries (<code>GET /memories/index</code>)</h3>
  <pre><code>curl -s "http://127.0.0.1:8790/memories/index?q=deploy+checklist&amp;bucket=team&amp;limit=20" \
  -H "Authorization: Bearer $HOLT_TOKEN"</code></pre>
  <p>Each index item returns <code>id</code>, <code>bucket</code>, <code>scope</code>, <code>title</code>, <code>tags</code>, a collapsed 400-rune <code>summary</code>, access counters, and relevance <code>score</code>.</p>

  <h3>Phase 2: Batch-fetch exact records (<code>POST /memories/batch</code>)</h3>
  <pre><code>curl -s -X POST http://127.0.0.1:8790/memories/batch \
  -H "Authorization: Bearer $HOLT_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"ids": ["a1b2c3d4e5f6...", "f6e5d4c3b2a1..."]}'</code></pre>

  <h3>HTTP endpoint summary</h3>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Endpoint</th>
          <th>Auth</th>
          <th>Function</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>GET /healthz</code></td>
          <td>Public</td>
          <td>Returns database path, memory count, and service health status.</td>
        </tr>
        <tr>
          <td><code>POST /memories</code></td>
          <td>Bearer</td>
          <td>Create or upsert a memory with optional passive cosine deduplication.</td>
        </tr>
        <tr>
          <td><code>GET /memories/search</code></td>
          <td>Bearer</td>
          <td>Hybrid FTS5 + vector RRF search with bucket, scope, profile, and recency parameters.</td>
        </tr>
        <tr>
          <td><code>GET /memories/index</code></td>
          <td>Bearer</td>
          <td>Lightweight summary listing for two-phase recall phase 1.</td>
        </tr>
        <tr>
          <td><code>GET /memories/{id}</code> / <code>POST /memories/batch</code></td>
          <td>Bearer</td>
          <td>Fetch full memory content by single ID or up to 100 IDs in one batch.</td>
        </tr>
        <tr>
          <td><code>DELETE /memories/{id}</code></td>
          <td>Bearer</td>
          <td>Delete a stored memory and emit optional webhook notification.</td>
        </tr>
        <tr>
          <td><code>GET /analytics</code> &amp; <code>GET /metrics</code></td>
          <td>Bearer</td>
          <td>Inspect top accessed records, latency percentiles, FTS/vector drift, and rate limits.</td>
        </tr>
        <tr>
          <td><code>GET /sync/status</code>, <code>GET /sync/snapshot</code>, <code>POST /sync/checkpoint</code></td>
          <td>Bearer</td>
          <td>Inspect WAL status, stream a <code>VACUUM INTO</code> SQLite snapshot, or truncate the WAL.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section id="guides" class="section">
  <h2>Migration guides and next steps</h2>
  <div class="grid">
    <article class="card">
      <h3><a href="/docs/migrate-from-mem0/">Migrate from Mem0</a></h3>
      <p>Export existing Mem0 JSON records, load them into Holt SQLite, verify hybrid search, and optionally sync to Holt Cloud.</p>
    </article>
    <article class="card">
      <h3><a href="/docs/migrate-from-markdown/">Migrate from Markdown memory</a></h3>
      <p>Convert <code>MEMORY.md</code> and <code>notes/*.md</code> directories into structured Holt buckets and scopes with MCP recall.</p>
    </article>
    <article class="card">
      <h3><a href="/compare/">Compare memory engines</a></h3>
      <p>See concrete architectural trade-offs across Holt, Mem0, Zep, and flat-file Markdown.</p>
    </article>
    <article class="card">
      <h3><a href="/benchmarks/">Reproduce benchmarks</a></h3>
      <p>Run <code>cmd/holt-eval</code> and Go microbenchmarks on your own hardware.</p>
    </article>
  </div>
  <div class="cta-panel">
    <h3>Ready to deploy?</h3>
    <p>Install Holt locally in under a minute or provision a managed workspace on Holt Cloud.</p>
    <div class="cta-row">
      <a class="btn btn-primary" href="/docs/#install">Install locally</a>
      <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Create Holt Cloud account</a>
    </div>
  </div>
</section>`,
		FAQs: []FAQItem{
			{
				Question: "How does Holt authenticate HTTP requests?",
				Answer:   "Every endpoint except GET /healthz requires an Authorization: Bearer token validated with crypto/subtle.ConstantTimeCompare against HOLT_TOKEN or HOLT_TOKEN_FILE.",
			},
			{
				Question: "What happens if Ollama is not running when Holt starts?",
				Answer:   "Holt writes memories with a null embedding and runs queries in fts5_only mode using SQLite FTS5 BM25 ranking. No requests fail because Ollama is absent.",
			},
			{
				Question: "How do I isolate memories between projects or agent profiles?",
				Answer:   "Separate records using bucket (personal or team) and scope (for example team, myproject, or profile:reviewer). Passing profile or X-Holt-Profile scopes queries to shared non-profile records plus that profile namespace.",
			},
		},
	}
}

func migrateFromMem0Page() Page {
	return Page{
		Route:       "/docs/migrate-from-mem0/",
		FilePath:    "docs/migrate-from-mem0/index.html",
		Title:       "Migrate from Mem0 to Holt: Step-by-Step Guide",
		Description: "Export memories from Mem0 JSON, import them into a local Holt SQLite database, verify FTS5 and hybrid MCP recall, and optionally sync to Holt Cloud.",
		NavSection:  "docs",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.8",
		OGImage:     "/assets/og/migrate-mem0.png",
		OGImageAlt:  "Migrate from Mem0 to self-hosted Holt SQLite memory.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Docs", Path: "/docs/"},
			{Name: "Migrate from Mem0"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Migration guide</p>
  <h1>Migrate from Mem0 to Holt</h1>
  <p class="lead">Move your existing Mem0 records into a single local SQLite database with zero per-write LLM costs, built-in MCP stdio tools, and optional Holt Cloud sync.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt first</a>
    <a class="btn btn-secondary" href="/compare/holt-vs-mem0/">Read Holt vs. Mem0</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section class="section">
  <h2>Step 1: Export records from Mem0 to JSON</h2>
  <p>Export all memories for each user, agent, or workspace from your Mem0 Python SDK or REST API into a flat JSON array (<code>mem0-export.json</code>). Preserve the memory text, metadata, categories, and original identifier.</p>
  <pre><code>python3 - &lt;&lt;'PY'
import json
from mem0 import MemoryClient

client = MemoryClient()
records = client.get_all(user_id="your-user-id")
with open("mem0-export.json", "w", encoding="utf-8") as fh:
    json.dump(records, fh, indent=2)
print(f"Exported {len(records)} memories")
PY</code></pre>
  <p>If you self-host Mem0 with the open-source Python package, call <code>m.get_all(user_id=...)</code> on your <code>Memory</code> instance and save the same JSON file.</p>
</section>

<section class="section">
  <h2>Step 2: Start a local Holt server</h2>
  <p>Follow the <a href="/docs/#install">Holt install instructions</a> to build the static binary, then start <code>holt serve</code> against your target SQLite file. Start Ollama with <code>nomic-embed-text</code> first if you want hybrid vectors generated during import; otherwise pass <code>--ollama-url ""</code> for FTS5-only mode.</p>
  <pre><code>export HOLT_TOKEN="$(openssl rand -base64 32)"
./holt serve --db ~/.memory-service/memory.db</code></pre>
</section>

<section class="section">
  <h2>Step 3: Map Mem0 fields and import into Holt</h2>
  <p>Map Mem0 <code>user_id</code> or <code>agent_id</code> to Holt <code>bucket</code> (<code>personal</code> or <code>team</code>) and <code>scope</code>. Set <code>source_ref</code> and <code>author_profile</code> so every migrated record retains provenance metadata.</p>
  <pre><code>python3 - &lt;&lt;'PY'
import json, os, urllib.request

token = os.environ["HOLT_TOKEN"]
base = os.environ.get("HOLT_URL", "http://127.0.0.1:8790")

with open("mem0-export.json", encoding="utf-8") as fh:
    items = json.load(fh)

for i, item in enumerate(items, 1):
    text = item.get("memory") or item.get("text") or ""
    if not text.strip():
        continue
    meta = item.get("metadata") or {}
    title = meta.get("title") or text.strip().splitlines()[0][:80]
    tags = list(item.get("categories") or [])
    payload = {
        "bucket": "team" if item.get("agent_id") else "personal",
        "scope": str(meta.get("scope") or item.get("agent_id") or "default"),
        "title": title,
        "content": text,
        "tags": tags,
        "source_harness": "mem0-import",
        "source_ref": f"mem0:{item.get('id', i)}",
        "author_profile": "migration",
    }
    req = urllib.request.Request(
        f"{base}/memories",
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    with urllib.request.urlopen(req) as resp:
        resp.read()

print(f"Imported {len(items)} records into Holt")
PY</code></pre>
</section>

<section class="section">
  <h2>Step 4: Verify hybrid or FTS5 search and MCP stdio recall</h2>
  <p>Confirm record counts via <code>GET /healthz</code>, run a sample query against <code>GET /memories/search</code>, and test the JSON-RPC MCP stdio handshake.</p>
  <pre><code>curl -s http://127.0.0.1:8790/healthz

curl -s "http://127.0.0.1:8790/memories/search?q=deployment&amp;limit=5" \
  -H "Authorization: Bearer $HOLT_TOKEN"

echo '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | \
  HOLT_TOKEN="$HOLT_TOKEN" ./holt mcp</code></pre>
  <p>Check the response <code>mode</code> field: it reports <code>hybrid</code> when Ollama embeddings are active or <code>fts5_only</code> when running without an embedder. Point Claude Code, Cursor, or Codex CLI at <code>holt mcp</code> using the client snippets in <a href="/docs/#mcp">MCP configuration</a>.</p>
</section>

<section class="section">
  <h2>Step 5: Optional promotion to Holt Cloud</h2>
  <p>Keep your database local, or promote the verified SQLite database to managed <a href="https://holt-cloud.0ttr.com/signup">Holt Cloud</a> without re-importing from Mem0:</p>
  <pre><code>./holt login
./holt sync --db ~/.memory-service/memory.db --dry-run
./holt sync --db ~/.memory-service/memory.db</code></pre>
  <p><code>holt sync</code> preserves every memory ID, sends idempotent NDJSON batches, and checks remote index completeness alongside FTS5 and vector search parity.</p>
</section>

<div class="cta-panel">
  <h3>Next steps after migration</h3>
  <p>Review the <a href="/compare/holt-vs-mem0/">Holt vs. Mem0 architectural breakdown</a>, inspect <a href="/benchmarks/">search quality benchmarks</a>, or install Holt from <a href="/docs/#install">the quickstart</a>.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Start on Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "Will importing from Mem0 trigger LLM extraction fees?",
				Answer:   "No. Holt POST /memories writes your exported text directly to SQLite without calling an LLM. Only optional local Ollama embeddings run if configured.",
			},
			{
				Question: "How does Holt handle near-duplicate memories from Mem0 exports?",
				Answer:   "When Ollama embeddings are enabled, passive deduplication checks cosine similarity against existing records (default threshold 0.92). You can also run holt distill --dry-run after import to inspect near-duplicate merge candidates.",
			},
			{
				Question: "Can I re-run holt sync safely after migrating?",
				Answer:   "Yes. holt sync preserves memory IDs and attaches deterministic X-Holt-Idempotency-Key headers so repeated runs do not duplicate memories in Holt Cloud.",
			},
		},
	}
}

func migrateFromMarkdownPage() Page {
	return Page{
		Route:       "/docs/migrate-from-markdown/",
		FilePath:    "docs/migrate-from-markdown/index.html",
		Title:       "Migrate from Flat-File Markdown Memory to Holt",
		Description: "Convert MEMORY.md and notes/*.md folders into a structured Holt SQLite database with personal and team buckets, scope isolation, FTS5 and Ollama hybrid search, and MCP stdio tools.",
		NavSection:  "docs",
		ArticleType: "TechArticle",
		ChangeFreq:  "monthly",
		Priority:    "0.8",
		OGImage:     "/assets/og/migrate-markdown.png",
		OGImageAlt:  "Migrate Markdown notes to Holt ranked hybrid recall.",
		Breadcrumbs: []Breadcrumb{
			{Name: "Home", Path: "/"},
			{Name: "Docs", Path: "/docs/"},
			{Name: "Migrate from Markdown"},
		},
		BodyHTML: `<section class="hero">
  <p class="eyebrow">Migration guide</p>
  <h1>Migrate from flat-file Markdown memory to Holt</h1>
  <p class="lead">Replace monolithic <code>MEMORY.md</code> files and sprawling <code>notes/*.md</code> directories with indexed SQLite storage, bucket and scope isolation, hybrid search, and two-phase MCP recall.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt first</a>
    <a class="btn btn-secondary" href="/compare/holt-vs-markdown/">Read Holt vs. Markdown</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Holt Cloud signup</a>
  </div>
</section>

<section class="section">
  <h2>Step 1: Map folders and headings to buckets and scopes</h2>
  <p>Flat Markdown folders mix personal preferences, team runbooks, and project-specific decisions into files that agents must stuff wholesale into the prompt. Before importing, choose a clean Holt taxonomy:</p>
  <div class="table-wrap">
    <table>
      <thead>
        <tr>
          <th>Markdown source</th>
          <th>Holt <code>bucket</code></th>
          <th>Holt <code>scope</code></th>
          <th>Chunking rule</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <td><code>MEMORY.md</code> (personal notes)</td>
          <td><code>personal</code></td>
          <td><code>default</code></td>
          <td>Split by level-2 (<code>##</code>) headings into individual memories.</td>
        </tr>
        <tr>
          <td><code>notes/team/*.md</code></td>
          <td><code>team</code></td>
          <td><code>team</code></td>
          <td>One memory per file or per <code>##</code> section with filename as tag.</td>
        </tr>
        <tr>
          <td><code>notes/projects/&lt;repo&gt;/*.md</code></td>
          <td><code>team</code></td>
          <td><code>&lt;repo&gt;</code></td>
          <td>Preserve relative path in <code>source_ref</code> for traceability.</td>
        </tr>
      </tbody>
    </table>
  </div>
</section>

<section class="section">
  <h2>Step 2: Start Holt locally</h2>
  <p>Build and launch Holt using the <a href="/docs/#install">install steps</a>. If Ollama is running with <code>nomic-embed-text</code>, Holt indexes both FTS5 tokens and dense vectors as files are ingested.</p>
  <pre><code>export HOLT_TOKEN="$(openssl rand -base64 32)"
./holt serve --db ~/.memory-service/memory.db</code></pre>
</section>

<section class="section">
  <h2>Step 3: Ingest Markdown sections via <code>POST /memories</code></h2>
  <p>This Python script splits <code>MEMORY.md</code> and <code>notes/*.md</code> by <code>## </code> headings and loads each section into Holt with provenance metadata.</p>
  <pre><code>python3 - &lt;&lt;'PY'
import glob, json, os, pathlib, re, urllib.request

token = os.environ["HOLT_TOKEN"]
base = os.environ.get("HOLT_URL", "http://127.0.0.1:8790")

files = []
if os.path.exists("MEMORY.md"):
    files.append(("MEMORY.md", "personal", "default"))
for path in sorted(glob.glob("notes/**/*.md", recursive=True)):
    parts = pathlib.Path(path).parts
    scope = parts[1] if len(parts) &gt; 2 else "team"
    files.append((path, "team", scope))

count = 0
for path, bucket, scope in files:
    raw = pathlib.Path(path).read_text(encoding="utf-8")
    sections = re.split(r"(?m)^##\s+", raw)
    for idx, block in enumerate(sections):
        block = block.strip()
        if not block:
            continue
        lines = block.splitlines()
        title = lines[0].lstrip("# ").strip()[:100] or pathlib.Path(path).stem
        body = "\n".join(lines[1:]).strip() or block
        payload = {
            "bucket": bucket,
            "scope": scope,
            "title": title,
            "content": body,
            "tags": [pathlib.Path(path).stem],
            "source_harness": "markdown-import",
            "source_ref": f"{path}#section-{idx}",
            "author_profile": "migration",
        }
        req = urllib.request.Request(
            f"{base}/memories",
            data=json.dumps(payload).encode("utf-8"),
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
            },
            method="POST",
        )
        with urllib.request.urlopen(req) as resp:
            resp.read()
        count += 1

print(f"Imported {count} Markdown sections into Holt")
PY</code></pre>
</section>

<section class="section">
  <h2>Step 4: Switch agents from full-file prompts to MCP two-phase recall</h2>
  <p>Remove static <code>MEMORY.md</code> prompt injection from your agent configuration and register <code>holt mcp</code> instead (see <a href="/docs/#mcp">MCP client setup</a>). Instruct your agent to call <code>memory_index</code> first to inspect compact summaries, then call <code>memory_fetch</code> only for the exact IDs needed for the active task.</p>
  <pre><code>curl -s "http://127.0.0.1:8790/memories/index?q=release+checklist&amp;bucket=team&amp;limit=10" \
  -H "Authorization: Bearer $HOLT_TOKEN"</code></pre>
</section>

<section class="section">
  <h2>Step 5: Back up or sync your SQLite memory store</h2>
  <p>Create consistent point-in-time SQLite backups anytime with <code>GET /sync/snapshot</code>, or sync to <a href="https://holt-cloud.0ttr.com/signup">Holt Cloud</a> using <code>holt login</code> and <code>holt sync</code> so multiple machines share the same indexed memory store.</p>
  <pre><code>curl -s -o holt-snapshot.db http://127.0.0.1:8790/sync/snapshot \
  -H "Authorization: Bearer $HOLT_TOKEN"</code></pre>
</section>

<div class="cta-panel">
  <h3>Compare flat files against structured SQLite recall</h3>
  <p>See how two-phase recall, WAL concurrency, and access analytics compare to Markdown files on the <a href="/compare/holt-vs-markdown/">Holt vs. Markdown comparison page</a>.</p>
  <div class="cta-row">
    <a class="btn btn-primary" href="/docs/#install">Install Holt</a>
    <a class="btn btn-secondary" href="https://holt-cloud.0ttr.com/signup">Try Holt Cloud</a>
  </div>
</div>`,
		FAQs: []FAQItem{
			{
				Question: "Do I lose human readability when moving from Markdown files to Holt?",
				Answer:   "No. Every memory retains clean plain-text or Markdown content, title, tags, and source_ref inside a standard SQLite database that any SQLite tool or Holt API query can inspect.",
			},
			{
				Question: "Can Holt work offline without Ollama after migrating Markdown notes?",
				Answer:   "Yes. Holt FTS5 BM25 search works completely offline with zero external models and scores 0.8750 MRR and 0.9118 Recall@5 on the golden query benchmark.",
			},
			{
				Question: "How do I keep personal notes separate from shared team notes?",
				Answer:   "Store personal preferences in bucket personal and shared engineering docs in bucket team, then add project or profile:name scopes for finer namespace isolation.",
			},
		},
	}
}
