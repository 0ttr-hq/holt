# memory

Zero-dependency Python 3 HTTP service for durable shared memory across AI agents, tools, and harnesses. Combines SQLite FTS5 full-text search with optional Ollama vector embeddings for hybrid retrieval over `personal` and `team` memory buckets.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Features

- **Hybrid search**: BM25 full-text ranking fused with cosine-similarity vector search when an embedding provider is available; graceful FTS5-only fallback when it is not
- **Two-bucket isolation**: `personal` memories stay separate from `team` memories, with optional `scope` filtering (e.g. per-project or per-workspace)
- **Zero dependencies**: stdlib Python 3 only — `http.server`, `sqlite3` (FTS5), `json`, `threading`
- **MCP bridge**: stdio JSON-RPC 2.0 server (`mcp_bridge.py`) exposes `memory_search`, `memory_list`, and `memory_add` as [Model Context Protocol](https://modelcontextprotocol.io/) tools
- **Bearer-token auth**: HMAC-compared bearer tokens on every mutating and query route; health check is unauthenticated
- **Upsert semantics**: supply an `id` to update a memory in place, preserving `created_at`
- **Thread-safe**: `ThreadingHTTPServer` with an `RLock`-guarded SQLite connection in WAL mode

## Quickstart

```bash
git clone https://github.com/0ttr-hq/memory.git
cd memory

# Generate a bearer token
export MEMORY_SERVICE_TOKEN="$(python3 -c 'import secrets; print(secrets.token_urlsafe(32))')"

# Start the server (defaults to 127.0.0.1:8790, SQLite at ~/.memory-service/memory.db)
python3 server.py
```

Verify:

```bash
curl -s http://127.0.0.1:8790/healthz | python3 -m json.tool
```

## Configuration

All settings are available as CLI flags and environment variables:

| Flag | Env var | Default |
| --- | --- | --- |
| `--host` | `MEMORY_SERVICE_HOST` | `127.0.0.1` |
| `--port` | `MEMORY_SERVICE_PORT` | `8790` |
| `--db` | `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` |
| `--ollama-url` | `OLLAMA_EMBED_URL` | `http://127.0.0.1:11434/api/embed` |
| `--embed-model` | `OLLAMA_EMBED_MODEL` | `nomic-embed-text` |
| `--embed-timeout` | `OLLAMA_EMBED_TIMEOUT` | `5.0` |
| `--token` | `MEMORY_SERVICE_TOKEN` | *(required)* |

Pass `--ollama-url ""` to disable vector embeddings entirely and use FTS5-only search.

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

Supply `"id": "existing-id"` to update in place.

### Search memories (hybrid)

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=deploy+checklist&bucket=team&limit=5" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Param | Description |
| --- | --- |
| `q` | Search text (empty returns most recent) |
| `bucket` | `personal` or `team` (optional filter) |
| `scope` | Scope string (optional filter) |
| `limit` | 1–100, default 10 |

Response includes `"mode": "hybrid"` when vectors are active, `"fts5_only"` on fallback.

### Delete a memory

```bash
curl -s -X DELETE http://127.0.0.1:8790/memories/<id> \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

## MCP bridge

The `mcp_bridge.py` script speaks [MCP stdio transport](https://modelcontextprotocol.io/docs/concepts/transports#stdio) (newline-delimited JSON-RPC 2.0) and forwards to the HTTP server.

```bash
# In your MCP client config:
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
| `MEMORY_MCP_ALLOW_WRITE` | Set to `1` to enable `memory_add` |
| `MEMORY_MCP_HARNESS` | `source_harness` stamped on writes (default `mcp`) |

Tools exposed: `memory_search`, `memory_list`, `memory_add`.

## Running with Ollama (optional)

For hybrid vector + FTS5 search, run [Ollama](https://ollama.com/) with an embedding model:

```bash
ollama pull nomic-embed-text
ollama serve
```

The service auto-detects Ollama at `http://127.0.0.1:11434/api/embed`. If Ollama is unreachable, search falls back to FTS5-only with no errors.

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

```bash
python3 -m pytest tests/ -v
```

Tests use an in-process mock Ollama server and ephemeral SQLite databases, no external services needed.

## Architecture

```
┌─────────────┐     ┌─────────────┐     ┌───────────────┐
│  MCP client  │────▶│ mcp_bridge  │────▶│               │
│  (stdio)     │     │  (JSON-RPC) │     │   server.py   │
└─────────────┘     └─────────────┘     │               │
                                         │  HTTP server   │
┌─────────────┐                          │  (threading)   │
│  Any HTTP    │────────────────────────▶│               │
│  client      │                         ├───────┬───────┤
└─────────────┘                          │SQLite │Ollama │
                                         │FTS5   │embed  │
                                         └───────┴───────┘
```

The tiered search pipeline:

1. **FTS5 pass**: BM25-ranked full-text search over title, content, tags, and scope
2. **Vector pass**: cosine similarity against `nomic-embed-text` embeddings (when available)
3. **Fusion**: 50/50 weighted combination of normalized FTS5 and vector scores, sorted descending

Future: nightly LoRA consolidation to compress old memories into compact learned representations.

## Roadmap

- [ ] Token separation (read/write/admin scopes)
- [ ] Background re-embedding for memories written while Ollama was offline
- [ ] TTL and compaction policies per scope
- [ ] Nightly LoRA consolidation tier
- [ ] Streamable HTTP MCP transport (in addition to stdio)
- [ ] Optional REST pagination for large result sets
- [ ] Per-bucket ACLs and per-agent token revocation

## License

MIT. See [LICENSE](LICENSE).
