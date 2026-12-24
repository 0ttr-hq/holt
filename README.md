<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Single static Go binary for durable shared memory across AI agents, tools, and harnesses. Holt combines pure-Go SQLite FTS5 full-text search with optional Ollama vector embeddings, two-phase recall, a built-in MCP stdio server, access analytics, SQLite WAL snapshot sync, and a generalized nightly LoRA consolidation suite.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Why Holt

**Your data never leaves. Your model gets smarter.**

Holt ships the full agent memory stack in one static Go binary: SQLite FTS5 and optional vector search, two-phase recall, a built-in MCP server, and nightly LoRA consolidation from access patterns. Your memories stay in a local SQLite file with no cloud lock-in, and trained LoRA adapters deploy to local inference servers or hosted open-model providers such as Together and Fireworks.

| Dimension | Holt | Mem0 | Zep | Letta (MemGPT) | chromem-go |
| --- | --- | --- | --- | --- | --- |
| **Deployment** | Single static Go binary (`CGO_ENABLED=0`) | Cloud SaaS by default; self-hosted needs multiple services | Server with external services (or Zep Cloud) | Full Python agent runtime and server | Embedded Go library (no server) |
| **Storage** | Pure-Go SQLite file (`modernc.org/sqlite`, WAL mode) | Hosted API or self-hosted external vector store | External Postgres and vector services | Database backend managed by Python runtime | In-process Go structs with optional file persistence |
| **Hybrid search** | Built-in 50/50 SQLite FTS5 BM25 + optional Ollama vectors; FTS5-only fallback | Vector-first; depends on external vector store and embeddings | Hybrid search via external service stack | Agent memory blocks and external stores | Vector similarity only (no FTS5) |
| **Built-in MCP server** | Built-in `holt mcp` JSON-RPC 2.0 stdio server (5 tools) | External integration or hosted tooling | External integration | Agent runtime tooling | None |
| **Two-phase recall** | Built-in compact index (`GET /memories/index`) + selective batch fetch | Single-stage retrieval | Session and memory retrieval | Agent-managed paging | None |
| **LoRA consolidation** | Built-in `holt distill` + `lora/` QLoRA training from access patterns; deploys locally or to hosted open models (Together, Fireworks) | Memory extraction API; no LoRA pipeline | Session summarization; no LoRA pipeline | Agent-driven memory edits; no LoRA pipeline | None |
| **Data locality** | Local-first by default; single SQLite file with WAL snapshot sync | Cloud-hosted by default; vendor lock-in on managed tier | Cloud or self-hosted multi-service stack | Local or self-hosted Python stack | In-process inside your Go binary |
| **License** | MIT | Apache-2.0 (OSS) / Proprietary SaaS | Apache-2.0 (OSS) / Proprietary Cloud | Apache-2.0 | MIT |

## Features

- **Single static binary**: compiles with `CGO_ENABLED=0` and zero CGo dependencies using `modernc.org/sqlite` (BSD-3-Clause) and the Go standard library.
- **Built-in MCP server (`holt mcp`)**: pure-Go newline-delimited JSON-RPC 2.0 stdio transport exposing `memory_search`, `memory_list`, `memory_index`, `memory_fetch`, and write-gated `memory_add`.
- **Hybrid search & passive dedup**: combines BM25 full-text ranking and cosine-similarity vector search with a 50/50 weighted score, falling back to FTS5-only when Ollama is unavailable. Inline passive deduplication merges new writes whose cosine similarity exceeds `0.92` into the existing memory and increments `occurrence_count`.
- **Nightly distillation (`holt distill`)**: consolidates near-duplicates (`cosine > 0.85`), uses Ollama LLMs (default `qwen3.5:9b`) to merge fragmented topics, condense verbose entries, resolve contradictions (keeping newer), and synthesize cross-cutting insights, plus decays stale access scores and prunes low-relevance memories.
- **Event webhooks (`--webhook-url`)**: POSTs JSON events (`create`, `update`, `delete`) asynchronously on memory mutations.
- **Two-bucket isolation**: keeps `personal` memories separate from `team` memories, with optional `scope` filtering such as `global`, `myproject`, `backend`, and `docs`.
- **Two-phase recall**: lets agents scan lightweight summaries through `GET /memories/index` before fetching full records by ID through `GET /memories/<id>` or `POST /memories/batch`.
- **LoRA analytics & consolidation (`lora/`)**: tracks `occurrence_count`, `access_count`, `last_accessed_at`, and an `access_log` table exposed via `GET /analytics`, plus a standalone nightly QLoRA training, GGUF export, and deployment suite under [`lora/`](lora/README.md).
- **WAL and snapshot sync**: runs SQLite in WAL mode with `GET /sync/status`, `GET /sync/snapshot` (`VACUUM INTO`), and `POST /sync/checkpoint`.
- **Constant-time bearer auth**: validates `Authorization: Bearer <token>` with `crypto/subtle.ConstantTimeCompare` on every endpoint except `GET /healthz`.

## Quickstart

Build the static binary and start the server:

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt

CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt

export MEMORY_SERVICE_TOKEN="$(openssl rand -base64 32)"
./holt serve
```

Verify the server is healthy:

```bash
./holt version
curl -s http://127.0.0.1:8790/healthz
```

## CLI Subcommands

| Command | Description |
| --- | --- |
| `holt serve [flags]` | Run the HTTP memory server |
| `holt [flags]` | Default alias for `holt serve [flags]` (backwards compatible) |
| `holt mcp [flags]` | Run the built-in MCP JSON-RPC 2.0 stdio server |
| `holt distill [flags]` | Run nightly memory consolidation (dedup, LLM distill, decay, prune) |
| `holt version` | Print `holt 1.0.0` |

## Configuration

### HTTP server (`holt serve`)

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
| `--webhook-url` | `MEMORY_SERVICE_WEBHOOK_URL` | *(unset, disables webhooks)* |

Pass `--ollama-url ""` or set `OLLAMA_EMBED_URL=""` to disable vector embeddings and run in FTS5-only mode. Existing SQLite databases created by earlier releases are upgraded in place on startup without data loss.

When `--webhook-url` is set, Holt asynchronously POSTs a JSON event on every memory `create`, `update`, and `delete`:

```json
{"event": "create", "memory_id": "...", "title": "...", "bucket": "team", "timestamp": "2026-01-01T00:00:00Z"}
```

### Nightly consolidation (`holt distill`)

Run nightly memory consolidation against a Holt SQLite database:

```bash
./holt distill --db ~/.memory-service/memory.db --ollama-url http://127.0.0.1:11434 --model qwen3.5:9b --dry-run
```

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--ollama-url` | `OLLAMA_URL` | `http://127.0.0.1:11434` |
| `--model` | `HOLT_DISTILL_MODEL` | `qwen3.5:9b` |
| `--dry-run` | *(none)* | `false` |
| `--db` | `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` |
| `--token` | `MEMORY_SERVICE_TOKEN` | *(or `MEMORY_SERVICE_TOKEN_FILE`)* |
| `--format` / `--json` | *(none)* | `text` |
| `--dedup-threshold` | *(none)* | `0.85` |
| `--stale-days` | *(none)* | `30` |
| `--decay-factor` | *(none)* | `0.5` |
| `--prune-threshold` | *(none)* | `0.5` |

### MCP stdio server (`holt mcp`)

Add Holt to any MCP-compatible client configuration:

```json
{
  "command": "/usr/local/bin/holt",
  "args": ["mcp"],
  "env": {
    "MEMORY_SERVICE_URL": "http://127.0.0.1:8790",
    "MEMORY_SERVICE_TOKEN_FILE": "~/.memory-service/token",
    "MEMORY_MCP_HARNESS": "mcp"
  }
}
```

| Flag | Environment variable (fallback) | Default |
| --- | --- | --- |
| `-url` | `MEMORY_SERVICE_URL` (`HOLT_URL`) | `http://127.0.0.1:8790` |
| `-token` | `MEMORY_SERVICE_TOKEN` (`HOLT_TOKEN`) | *(unset)* |
| `-token-file` | `MEMORY_SERVICE_TOKEN_FILE` (`HOLT_TOKEN_FILE`) | *(unset)* |
| `-allow-write` | `MEMORY_MCP_ALLOW_WRITE` (`"1"` enables) | `false` |
| `-harness` | `MEMORY_MCP_HARNESS` (`HOLT_CALLER`) | `mcp` |

Every request sends `X-Holt-Caller: <harness>` and `memory_add` stamps `source_harness` with the same value.

Exposed MCP tools:

| Tool | Access | Endpoint | Description |
| --- | --- | --- | --- |
| `memory_search` | Read-only | `GET /memories/search` | Hybrid FTS5 + vector search (`query`, `bucket`, `scope`, `limit` 1..100) |
| `memory_list` | Read-only | `GET /memories/search?q=` | Recent memories (`bucket`, `scope`, `limit` 1..100) |
| `memory_index` | Read-only | `GET /memories/index` | Two-phase recall phase 1: lightweight summaries (`query`, `bucket`, `scope`, `tag`, `limit` 1..200, `offset`) |
| `memory_fetch` | Read-only | `POST /memories/batch` | Two-phase recall phase 2: fetch full records by `ids` |
| `memory_add` | Write-gated | `POST /memories` | Create or upsert a memory (`MEMORY_MCP_ALLOW_WRITE=1` or `-allow-write` required) |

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

## Nightly LoRA Consolidation (`lora/`)

The standalone [`lora/`](lora/README.md) suite extracts memories from Holt's HTTP API (with analytics occurrence weighting and SQLite fallback), runs 4-bit NF4 QLoRA fine-tuning, merges and quantizes to GGUF via `llama.cpp`, and deploys to `magnitude`, `ollama`, `llamacpp`, or any OpenAI-compatible inference server.

```bash
HOLT_URL=http://127.0.0.1:8790 \
HOLT_TOKEN_FILE=~/.memory-service/token \
python3 lora/run_pipeline.py
```

See [`lora/README.md`](lora/README.md) for all environment variables, remote SSH GPU mode, and cron scheduling.

## Running with Ollama (optional)

For hybrid vector and FTS5 search, run [Ollama](https://ollama.com/) with an embedding model:

```bash
ollama pull nomic-embed-text
ollama serve
```

Holt connects to `http://127.0.0.1:11434/api/embed` by default. If Ollama is unreachable, writes store a null embedding and queries fall back to FTS5-only without failing.

## Multi-Tenancy

Holt supports isolated multi-tenant hosting out of the box with `--multi-tenant`. Each tenant receives a dedicated SQLite database under `--tenants-dir`, hashed `holt_sk_...` API keys, per-tenant token-bucket rate limiting (`X-RateLimit-*` and `429 Retry-After`), and configurable memory quotas (`402 Payment Required`).

```bash
export HOLT_ADMIN_TOKEN="$(openssl rand -base64 32)"
./holt serve --multi-tenant --tenants-dir /var/lib/holt/tenants

# Create a tenant and mint its initial API key
./holt tenant create --tenants-dir /var/lib/holt/tenants --id acme --name "Acme Corp" --plan free --max-memories 1000 --rpm 60
```

See [`docs/api.md`](docs/api.md) for the full HTTP and Admin API reference, [`sdk/python/`](sdk/python/README.md) for the zero-dependency Python client library, and [`docs/self-hosting.md`](docs/self-hosting.md) for Docker, systemd, Caddy/Nginx TLS, and backup guides.

## Deployment

### ensure.sh

Build the binary and run the idempotent watchdog script from cron or init:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt
sh ensure.sh          # start if not running or unhealthy
sh ensure.sh restart  # stop and restart
```

### systemd

Build `holt`, install it to `/usr/local/bin/holt`, create `/etc/holt/holt.env` with `MEMORY_SERVICE_TOKEN=...` (mode `600`), and install [`examples/systemd/memory-service.service`](examples/systemd/memory-service.service).

## Tests

Run the Go test suite and the LoRA suite tests:

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test -v ./...
python3 -m unittest discover -s sdk/python/tests -v
python3 -m unittest discover -s lora -v
```

## Architecture

```
cmd/holt/main.go          Subcommands (serve, tenant, mcp, distill, version), flags, graceful shutdown
internal/
  api/server.go           net/http router, bearer auth, JSON and snapshot handlers
  api/admin.go            Multi-tenant admin HTTP API (/admin/tenants*)
  api/webhook.go          Asynchronous create/update/delete webhook dispatcher
  tenant/manager.go       Tenant registry DB, SHA-256 API keys, per-tenant store pool
  tenant/ratelimit.go     Per-tenant token-bucket rate limiter
  distill/distill.go      Near-duplicate merge, LLM consolidation, decay, and pruning
  distill/llm.go          Ollama /api/chat and /api/generate JSON client
  mcp/server.go           Stdlib-only JSON-RPC 2.0 MCP stdio server (5 tools)
  store/sqlite.go         Pure-Go SQLite store, WAL pragmas, passive dedup, CRUD
  store/search.go         BM25 + cosine 50/50 hybrid search, FTS5 sanitizer, index
  store/analytics.go      access_log telemetry and LoRA candidate aggregation
  sync/snapshot.go        WAL status, TRUNCATE checkpoint, VACUUM INTO snapshots
  embed/ollama.go         Ollama /api/embed client with timeout and fallback
  vector/cosine.go        Pure-Go cosine similarity
sdk/python/               Zero-dependency Python client library (holt-client)
docs/                     API reference, self-hosting guide, architecture review
lora/
  extract_memories.py     Holt API / SQLite extractor with analytics weighting
  train_lora.py           4-bit NF4 QLoRA trainer
  export_gguf.py          CPU merge, llama.cpp conversion, and quantization
  deploy_model.py         magnitude, ollama, llamacpp, and openai deployment
  run_pipeline.py         Local or remote SSH GPU pipeline orchestrator
  nightly_cron.py         Timeout-enforcing cron wrapper
  test_extract.py         Stdlib-only unittest suite
```

## Brand Assets

Holt brand assets live in [`brand/`](brand/) and follow the [Holt Brand Guide](brand/BRAND_GUIDE.md).

| Asset | Preview | File |
| --- | --- | --- |
| Full logo (512x512) | <img src="brand/logo.svg" alt="Holt full logo" width="96"/> | [`brand/logo.svg`](brand/logo.svg) |
| Logo mark (256x256) | <img src="brand/logo-mark.svg" alt="Holt logo mark" width="64"/> | [`brand/logo-mark.svg`](brand/logo-mark.svg) |
| README banner (1200x400) | Shown at top of this page | [`brand/banner.svg`](brand/banner.svg) |

## License

The entire Holt repository is published under the [MIT License](LICENSE), including the core Go engine, HTTP API, MCP server, search, sync, distill CLI, LoRA suite, and all examples. No Contributor License Agreement (CLA) is required for contributions.

You can use, copy, modify, self-host, distribute, and embed Holt in personal or commercial software under MIT terms. Preserve the copyright and permission notice from [LICENSE](LICENSE).

---

<p align="center">
  <sub>Built by <a href="https://github.com/0ttr-hq">0ttr</a></sub>
</p>
