<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Single static Go binary for durable shared memory across AI agents, tools, and harnesses. Holt combines pure-Go SQLite FTS5 full-text search with optional Ollama vector embeddings, two-phase recall, access analytics for LoRA training, and SQLite WAL snapshot endpoints.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Features

- **Single static binary**: compiles with `CGO_ENABLED=0` and zero CGo dependencies using `modernc.org/sqlite` (BSD-3-Clause) and the Go standard library.
- **Hybrid search**: combines BM25 full-text ranking and cosine-similarity vector search with a 50/50 weighted score, falling back to FTS5-only when Ollama is unavailable.
- **Two-bucket isolation**: keeps `personal` memories separate from `team` memories, with optional `scope` filtering such as `global`, `myproject`, `backend`, and `docs`.
- **Two-phase recall**: lets agents scan lightweight summaries through `GET /memories/index` before fetching full records by ID through `GET /memories/<id>` or `POST /memories/batch`.
- **LoRA analytics**: tracks `occurrence_count`, `access_count`, `last_accessed_at`, and an `access_log` table exposed via `GET /analytics` with full-content training candidates.
- **WAL and snapshot sync**: runs SQLite in WAL mode with `GET /sync/status`, `GET /sync/snapshot` (`VACUUM INTO`), and `POST /sync/checkpoint`.
- **MCP bridge**: keeps `mcp_bridge.py` for stdio JSON-RPC 2.0 clients exposing `memory_search`, `memory_list`, and `memory_add`.
- **Constant-time bearer auth**: validates `Authorization: Bearer <token>` with `crypto/subtle.ConstantTimeCompare` on every endpoint except `GET /healthz`.

## Quickstart

Build the static binary and start the server:

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt

CGO_ENABLED=0 go build -o holt ./cmd/holt

export MEMORY_SERVICE_TOKEN="$(openssl rand -base64 32)"
./holt
```

Verify the server is healthy:

```bash
curl -s http://127.0.0.1:8790/healthz
```

## Configuration

CLI flags override environment variables:

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--host` | `MEMORY_SERVICE_HOST` | `127.0.0.1` |
| `--port` | `MEMORY_SERVICE_PORT` | `8790` |
| `--db` | `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` |
| `--ollama-url` | `OLLAMA_EMBED_URL` | `http://127.0.0.1:11434/api/embed` |
| `--embed-model` | `OLLAMA_EMBED_MODEL` | `nomic-embed-text` |
| `--embed-timeout` | `OLLAMA_EMBED_TIMEOUT` | `5.0` |
| `--token` | `MEMORY_SERVICE_TOKEN` | *(or `MEMORY_SERVICE_TOKEN_FILE`)* |

Pass `--ollama-url ""` or set `OLLAMA_EMBED_URL=""` to disable vector embeddings and run in FTS5-only mode. Existing SQLite databases created by earlier releases are upgraded in place on startup without data loss.

## API

All JSON responses set `Content-Type: application/json; charset=utf-8`. Request bodies are capped at 2 MiB. Every route except `GET /healthz` requires `Authorization: Bearer <token>`.

### Health check

```bash
curl -s http://127.0.0.1:8790/healthz
# {"db":"...","memories_count":42,"status":"ok"}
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
    "source_harness": "cli"
  }'
```

Omit `id` to generate a 32-character lowercase hex ID (`201 Created`). Supply an existing `id` to update in place, preserve `created_at` and `access_count`, and increment `occurrence_count` (`200 OK`).

### Search memories

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=deploy+checklist&bucket=team&limit=5" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Parameter | Description |
| --- | --- |
| `q` | Search text (empty returns most recent items with `mode: "recent"`) |
| `bucket` | Optional `personal` or `team` filter |
| `scope` | Optional scope filter |
| `limit` | Optional integer clamped to 1..100, default 10 |

Returns `mode: "hybrid"` when Ollama embeddings are active and `mode: "fts5_only"` on fallback. Every returned record increments `access_count`, updates `last_accessed_at`, and appends a `search` row to `access_log`.

### Two-phase recall

Phase 1 scans lightweight summaries without loading full `content`:

```bash
curl -s "http://127.0.0.1:8790/memories/index?bucket=team&scope=backend&tag=ops&limit=20&offset=0" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Query parameters: `q`, `bucket`, `scope`, `tag` (exact tag match), `limit` (default 50, clamped 1..200), and `offset` (default 0). Each item includes `id`, `bucket`, `scope`, `title`, `tags`, `summary` (160-rune collapsed preview), `source_harness`, `occurrence_count`, `access_count`, `updated_at`, and `score` when `q` is non-empty.

Phase 2 loads full content for one memory or a batch of up to 100 IDs:

```bash
curl -s http://127.0.0.1:8790/memories/<id> \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

curl -s -X POST http://127.0.0.1:8790/memories/batch \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"ids": ["id1", "id2"]}'
```

Both endpoints increment `access_count`, update `last_accessed_at`, and append `get` events to `access_log`.

### Delete a memory

```bash
curl -s -X DELETE http://127.0.0.1:8790/memories/<id> \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

### Analytics

```bash
curl -s "http://127.0.0.1:8790/analytics?bucket=team&since=2026-01-01T00:00:00Z&limit=20" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Query parameters: `bucket`, `scope`, `since` (ISO-8601 UTC filter on `access_log.accessed_at`), and `limit` (default 20, clamped 1..100). Returns `total_memories`, `total_accesses`, `by_bucket`, `by_scope`, `top_accessed`, `top_occurrences`, `recent_accesses`, and `lora_candidates` (ranked by `access_count + occurrence_count` with full `content`).

### WAL and snapshot sync

```bash
# Database journal mode, counts, size, and schema version
curl -s http://127.0.0.1:8790/sync/status \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

# Consistent point-in-time SQLite snapshot via VACUUM INTO
curl -s -o holt-snapshot.db http://127.0.0.1:8790/sync/snapshot \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

# Truncate the WAL file
curl -s -X POST http://127.0.0.1:8790/sync/checkpoint \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

`GET /sync/snapshot` streams `application/vnd.sqlite3` with `Content-Disposition: attachment; filename="holt-snapshot.db"`, `X-Holt-Memories-Count`, and `X-Holt-Snapshot-Time` headers.

## MCP bridge

`mcp_bridge.py` speaks [MCP stdio transport](https://modelcontextprotocol.io/docs/concepts/transports#stdio) (newline-delimited JSON-RPC 2.0) and forwards tool calls to the Holt HTTP server.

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

| Environment variable | Description |
| --- | --- |
| `MEMORY_SERVICE_URL` | Holt HTTP URL (default `http://127.0.0.1:8790`) |
| `MEMORY_SERVICE_TOKEN` | Bearer token, or set `MEMORY_SERVICE_TOKEN_FILE` |
| `MEMORY_MCP_ALLOW_WRITE` | Set to `1` to enable `memory_add` |
| `MEMORY_MCP_HARNESS` | `source_harness` stamped on writes (default `mcp`) |

Exposed tools: `memory_search`, `memory_list`, and `memory_add`.

## Running with Ollama (optional)

For hybrid vector and FTS5 search, run [Ollama](https://ollama.com/) with an embedding model:

```bash
ollama pull nomic-embed-text
ollama serve
```

Holt connects to `http://127.0.0.1:11434/api/embed` by default. If Ollama is unreachable, writes store a null embedding and queries fall back to FTS5-only without failing.

## Deployment

### ensure.sh

Build the binary and run the idempotent watchdog script from cron or init:

```bash
CGO_ENABLED=0 go build -o holt ./cmd/holt
sh ensure.sh          # start if not running or unhealthy
sh ensure.sh restart  # stop and restart
```

### systemd

Build `holt`, install it to `/usr/local/bin/holt`, create `/etc/holt/holt.env` with `MEMORY_SERVICE_TOKEN=...` (mode `600`), and install [`examples/systemd/memory-service.service`](examples/systemd/memory-service.service).

## Tests

Run the Go test suite and the MCP bridge integration tests:

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test -v ./...
python3 -m unittest discover -s tests -v
```

## Architecture

```
cmd/holt/main.go          CLI flags, env vars, signal handling, graceful shutdown
internal/
  api/server.go           net/http router, bearer auth, JSON and snapshot handlers
  store/sqlite.go         pure-Go SQLite store, WAL pragmas, schema migrations, CRUD
  store/search.go         BM25 + cosine 50/50 hybrid search, FTS5 sanitizer, index
  store/analytics.go      access_log telemetry and LoRA candidate aggregation
  sync/snapshot.go        WAL status, TRUNCATE checkpoint, VACUUM INTO snapshots
  embed/ollama.go         Ollama /api/embed client with timeout and fallback
  vector/cosine.go        pure-Go cosine similarity
```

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
