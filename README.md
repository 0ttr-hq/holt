<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Self-hosted, zero-dependency Python 3 memory engine for AI agents, tools, and harnesses. Holt combines SQLite FTS5 full-text search with optional Ollama vector embeddings for hybrid retrieval over `personal` and `team` memory buckets, and includes an MCP stdio bridge.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Features

- **Hybrid search:** BM25 full-text ranking fused with cosine-similarity vector search when an embedding provider is available, with automatic FTS5-only fallback when it is not.
- **Two-bucket isolation:** `personal` memories stay separate from `team` memories, with optional `scope` filtering per project or workspace.
- **Zero dependencies:** Standard library Python 3 only (`http.server`, `sqlite3` with FTS5, `json`, and `threading`).
- **MCP bridge:** A stdio JSON-RPC 2.0 server (`mcp_bridge.py`) exposes `memory_search`, `memory_list`, and `memory_add` as [Model Context Protocol](https://modelcontextprotocol.io/) tools.
- **Bearer-token auth:** HMAC-compared bearer tokens guard every write and query route; `/healthz` is unauthenticated.
- **Upsert semantics:** Pass an existing `id` to update a memory in place while preserving `created_at`.
- **Thread-safe:** `ThreadingHTTPServer` backed by an `RLock`-guarded SQLite connection in WAL mode.

## Quickstart

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt

# Generate a bearer token
export MEMORY_SERVICE_TOKEN="$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')"

# Start the server (defaults to 127.0.0.1:8790, SQLite at ~/.memory-service/memory.db)
python3 server.py
```

Verify the server is up:

```bash
curl -s http://127.0.0.1:8790/healthz | python3 -m json.tool
```

## Configuration

Every setting is available as a CLI flag and as an environment variable:

| Flag | Env var | Default |
| --- | --- | --- |
| `--host` | `MEMORY_SERVICE_HOST` | `127.0.0.1` |
| `--port` | `MEMORY_SERVICE_PORT` | `8790` |
| `--db` | `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` |
| `--ollama-url` | `OLLAMA_EMBED_URL` | `http://127.0.0.1:11434/api/embed` |
| `--embed-model` | `OLLAMA_EMBED_MODEL` | `nomic-embed-text` |
| `--embed-timeout` | `OLLAMA_EMBED_TIMEOUT` | `5.0` |
| `--token` | `MEMORY_SERVICE_TOKEN` | *(required)* |

Pass `--ollama-url ""` to turn off vector embeddings and run FTS5-only search.

## API

### Health check (unauthenticated)

```bash
curl -s http://127.0.0.1:8790/healthz
# {"status": "ok", "db": "...", "memories_count": 42}
```

### Create or upsert a memory

```bash
curl -s -X POST http://127.0.0.1:8790/memories \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "bucket": "team",
    "scope": "myproject",
    "title": "Deploy checklist",
    "content": "Run migrations before restarting the app server.",
    "tags": ["deploy", "ops"],
    "source_harness": "hermes"
  }'
```

Pass `"id": "existing-id"` to update an existing memory in place.

### Search memories (hybrid)

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=deploy+checklist&bucket=team&limit=5" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Param | Description |
| --- | --- |
| `q` | Search text (empty returns most recent memories) |
| `bucket` | `personal` or `team` (optional filter) |
| `scope` | Scope string (optional filter) |
| `limit` | 1 to 100, default 10 |

Responses include `"mode": "hybrid"` when vector embeddings are active and `"fts5_only"` on fallback.

### Delete a memory

```bash
curl -s -X DELETE http://127.0.0.1:8790/memories/<id> \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

## MCP bridge

`mcp_bridge.py` speaks [MCP stdio transport](https://modelcontextprotocol.io/docs/concepts/transports#stdio) (newline-delimited JSON-RPC 2.0) and forwards tool calls to `server.py`.

```json
{
  "command": "python3",
  "args": ["mcp_bridge.py"],
  "env": {
    "MEMORY_SERVICE_URL": "http://127.0.0.1:8790",
    "MEMORY_SERVICE_TOKEN": "<your-token>"
  }
}
```

| Env var | Description |
| --- | --- |
| `MEMORY_SERVICE_URL` | HTTP server URL (default `http://127.0.0.1:8790`) |
| `MEMORY_SERVICE_TOKEN` | Bearer token, or use `MEMORY_SERVICE_TOKEN_FILE` |
| `MEMORY_MCP_ALLOW_WRITE` | Set to `1` to allow `memory_add` writes |
| `MEMORY_MCP_HARNESS` | `source_harness` stamped on writes (default `mcp`) |

Exposed tools: `memory_search`, `memory_list`, and `memory_add`.

## Running with Ollama (optional)

For hybrid vector and FTS5 search, run [Ollama](https://ollama.com/) with an embedding model:

```bash
ollama pull nomic-embed-text
ollama serve
```

Holt connects to Ollama at `http://127.0.0.1:11434/api/embed` by default. If Ollama is unreachable, search falls back to FTS5-only with no errors.

## Deployment

### ensure.sh

Idempotent startup script for cron or init:

```bash
sh ensure.sh          # start if not running or unhealthy
sh ensure.sh restart  # stop and restart
```

### systemd

See [`examples/systemd/memory-service.service`](examples/systemd/memory-service.service) for a hardened unit file.

## Tests

Run the full test suite with standard library Python 3 (no extra packages needed):

```bash
python3 -m unittest discover -s tests -v
```

Tests run against an in-process mock Ollama server and ephemeral SQLite databases.

## Architecture

```text
+-------------+     +--------------+     +---------------+
| MCP client  | --> | mcp_bridge   | --> |   server.py   |
| (stdio)     |     | (JSON-RPC)   |     |               |
+-------------+     +--------------+     | HTTP server   |
                                         | (threading)   |
+-------------+                          +-------+-------+
| HTTP client | -----------------------> |SQLite |Ollama |
+-------------+                          |FTS5   |embed  |
                                         +-------+-------+
```

The tiered search pipeline:

1. **FTS5 pass:** BM25-ranked full-text search over title, content, tags, and scope.
2. **Vector pass:** Cosine similarity against `nomic-embed-text` embeddings when available.
3. **Fusion:** 50/50 weighted combination of normalized FTS5 and vector scores, sorted descending.

## Roadmap

- [ ] Token separation (read, write, and admin scopes)
- [ ] Background re-embedding for memories written while Ollama was offline
- [ ] TTL and compaction policies per scope
- [ ] Nightly LoRA consolidation tier
- [ ] Streamable HTTP MCP transport alongside stdio
- [ ] Optional REST pagination for large result sets
- [ ] Per-bucket ACLs and per-agent token revocation

## Brand Assets

Holt brand assets live in [`brand/`](brand/) and follow the [Holt Brand Guide](brand/BRAND_GUIDE.md).

| Asset | Preview | File |
| --- | --- | --- |
| Full logo (512x512) | <img src="brand/logo.svg" alt="Holt full logo" width="96"/> | [`brand/logo.svg`](brand/logo.svg) |
| Logo mark (256x256) | <img src="brand/logo-mark.svg" alt="Holt logo mark" width="64"/> | [`brand/logo-mark.svg`](brand/logo-mark.svg) |
| README banner (1200x400) | Shown at top of this page | [`brand/banner.svg`](brand/banner.svg) |

## License

MIT. See [LICENSE](LICENSE).

---

<p align="center">
  <sub>Built by <a href="https://github.com/0ttr-hq">0ttr</a></sub>
</p>
