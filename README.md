<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Single static Go binary for durable shared memory across AI agents, tools, and harnesses. Holt combines pure-Go SQLite FTS5 full-text search, an in-memory vector cache with optional Ollama embeddings, temporal window retrieval, deterministic 1-2 hop entity graph traversal, Reciprocal Rank Fusion (RRF), token-budget recall, non-destructive observation consolidation, a built-in MCP stdio server, access analytics, SQLite WAL snapshot sync, and a nightly LoRA consolidation suite.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Features

- **Single static binary**: compiles with `CGO_ENABLED=0` and zero CGo dependencies using `modernc.org/sqlite` (BSD-3-Clause) and the Go standard library.
- **Multi-retrieval with Reciprocal Rank Fusion (RRF)**: fuses up to four retrieval arms (`k = 60`) in a single query: SQLite FTS5 BM25 full-text search, cosine similarity over an in-memory vector cache (falling back to `fts5_only` when Ollama is unavailable), temporal window overlap (from explicit `after`/`before` bounds or ISO and relative query phrases such as `2025-03`, `yesterday`, `last week`, `last spring`), and 1-2 hop entity graph traversal over deterministically extracted tags, repo slugs, hostnames, file paths, and backtick identifiers.
- **Token-budget-aware recall (`max_tokens`)**: packs ranked search hits into a caller-supplied token budget using skip-and-pack ordering so concise relevant records fit when a verbose top hit would exceed remaining budget, always returning at least one match when available.
- **Passive deduplication on write**: merges new writes whose cosine similarity exceeds `0.92` within the same bucket and scope into the existing active memory and increments `occurrence_count`.
- **Non-destructive observation consolidation (`holt distill`)**: consolidates near-duplicates (`cosine > 0.85`), uses Ollama LLMs (default `qwen3.5:9b`) to merge fragmented topics into `observation` records, resolve contradictions by marking older rows `superseded_by` the newer winner, synthesize cross-cutting observations, condense verbose entries, and record provenance edges (`supports`, `contradicts`, `merged_from`, `derived_from`) in `memory_evidence`. Default search and index exclude superseded rows unless `include_superseded=true`.
- **Built-in MCP server (`holt mcp`)**: pure-Go newline-delimited JSON-RPC 2.0 stdio transport exposing `memory_search`, `memory_list`, `memory_index`, `memory_fetch`, and write-gated `memory_add`.
- **Event webhooks (`--webhook-url`)**: POSTs JSON events (`create`, `update`, `delete`) asynchronously on memory mutations.
- **Two-bucket isolation**: keeps `personal` memories separate from `team` memories, with optional `scope` filtering such as `global`, `myproject`, `backend`, and `docs`.
- **Two-phase recall**: lets agents scan lightweight summaries through `GET /memories/index` before fetching full records by ID through `GET /memories/<id>` or `POST /memories/batch`.
- **Analytics and LoRA consolidation (`lora/`)**: tracks `occurrence_count`, `access_count`, `last_accessed_at`, entity linkage metrics, superseded counts, and `memory_evidence` proof counts exposed via `GET /analytics`, plus a standalone nightly QLoRA training, GGUF export, and deployment suite under [`lora/`](lora/README.md).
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

Pass `--ollama-url ""` or set `OLLAMA_EMBED_URL=""` to disable vector embeddings and run in FTS5-only mode. Existing SQLite v1/v2 databases created by earlier releases are upgraded in place to schema version 3 on startup without data loss.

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
| `memory_search` | Read-only | `GET /memories/search` | Multi-retrieval RRF search (`query`, `bucket`, `scope`, `limit` 1..100, `after`, `before`, `max_tokens`, `include_superseded`) |
| `memory_list` | Read-only | `GET /memories/search?q=` | Recent memories (`bucket`, `scope`, `limit` 1..100) |
| `memory_index` | Read-only | `GET /memories/index` | Two-phase recall phase 1: lightweight summaries (`query`, `bucket`, `scope`, `tag`, `limit` 1..200, `offset`) |
| `memory_fetch` | Read-only | `POST /memories/batch` | Two-phase recall phase 2: fetch full records by `ids` |
| `memory_add` | Write-gated | `POST /memories` | Create or upsert a memory (`bucket`, `scope`, `title`, `content`, `tags`, `id`, `ttl_seconds`, `kind`, `occurred_start`, `occurred_end`; requires `MEMORY_MCP_ALLOW_WRITE=1` or `-allow-write`) |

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
    "kind": "world",
    "occurred_start": "2026-01-15",
    "source_harness": "cli"
  }'
```

Optional fields:
- `kind`: `"world"` (default), `"experience"`, or `"observation"`.
- `occurred_start` / `occurred_end`: RFC3339 or `YYYY-MM-DD` event interval timestamps (normalized to RFC3339 UTC).
- `expires_at`: optional RFC3339 expiration timestamp; expired memories are hidden from reads and purged by the background cleanup loop.

Omit `id` to generate a 32-character lowercase hex ID (`201 Created`). Supply an existing `id` to update in place, preserve `created_at` and `access_count`, refresh entity links, and increment `occurrence_count` (`200 OK`).

### Search memories

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=deploy+checklist&bucket=team&limit=5&max_tokens=500" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Parameter | Description |
| --- | --- |
| `q` | Search text (empty returns most recent items with `mode: "recent"`) |
| `bucket` | Optional `personal` or `team` filter |
| `scope` | Optional scope filter |
| `limit` | Optional integer clamped to 1..100, default 10 |
| `after` | Optional lower temporal bound (RFC3339 or `YYYY-MM-DD`) |
| `before` | Optional upper temporal bound (RFC3339 or `YYYY-MM-DD`) |
| `max_tokens` | Optional token budget for skip-and-pack recall; response includes `estimated_tokens` |
| `include_superseded` | Optional boolean (`true` or `1`); default `false` excludes memories with `superseded_by` set |

Returns `mode: "hybrid"` when Ollama embeddings are active and `mode: "fts5_only"` on fallback. Results include RRF `score` alongside per-arm signals (`fts_score`, `vector_score`, `temporal_score`, `graph_score`). Every returned record increments `access_count`, updates `last_accessed_at`, and appends a `search` row to `access_log`.

### Two-phase recall

Phase 1 scans lightweight summaries without loading full `content`:

```bash
curl -s "http://127.0.0.1:8790/memories/index?bucket=team&scope=backend&tag=ops&limit=20&offset=0" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Query parameters: `q`, `bucket`, `scope`, `tag` (exact tag match), `limit` (default 50, clamped 1..200), and `offset` (default 0). Each item includes `id`, `bucket`, `scope`, `title`, `tags`, `summary` (160-rune collapsed preview), `source_harness`, `kind`, `occurrence_count`, `access_count`, `updated_at`, and `score` when `q` is non-empty.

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

### Memory provenance and entities

Inspect provenance edges (`supports`, `contradicts`, `merged_from`, `derived_from`) or linked entities for a memory (returns `404` if the memory does not exist):

```bash
curl -s http://127.0.0.1:8790/memories/<id>/evidence \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
# {"evidence":[{"created_at":"...","relation":"derived_from","source_id":"...","target_id":"..."}],"memory_id":"..."}

curl -s http://127.0.0.1:8790/memories/<id>/entities \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
# {"entities":[{"canonical_name":"0ttr-hq/holt","entity_type":"repo","id":"...","role":"mention"}],"memory_id":"..."}
```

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

Query parameters: `bucket`, `scope`, `since` (ISO-8601 UTC filter on `access_log.accessed_at`), and `limit` (default 20, clamped 1..100). Returns active memory counts (`total_memories`, `by_bucket`, `by_scope`, `by_kind`), `superseded_count`, `entity_count`, `top_entities`, `total_accesses`, `top_accessed`, `top_occurrences`, `recent_accesses`, and `lora_candidates` (active memories ranked by `access_count + occurrence_count + proof_count`, including `kind`, `proof_count`, and full `content`).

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

Run the Go test suite, retrieval benchmarks, and LoRA suite tests:

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test -v ./...
CGO_ENABLED=0 go test -bench=BenchmarkSearch -benchmem ./internal/store
python3 -m unittest discover -s lora -v
```

## Architecture

```
cmd/holt/main.go          Subcommands (serve, mcp, distill, version), flags, graceful shutdown
internal/
  api/server.go           net/http router, bearer auth, JSON, evidence/entity, and snapshot handlers
  api/webhook.go          Asynchronous create/update/delete webhook dispatcher
  distill/distill.go      Near-duplicate merge, non-destructive consolidation, decay, and pruning
  distill/llm.go          Ollama /api/chat and /api/generate JSON client
  mcp/server.go           Stdlib-only JSON-RPC 2.0 MCP stdio server (5 tools)
  store/sqlite.go         Pure-Go SQLite store (schema v3), WAL pragmas, passive dedup, evidence, CRUD
  store/search.go         4-arm RRF retrieval (BM25 + vecCache + temporal + graph), token budgeting, index
  store/temporal.go       ISO and relative temporal window parser and overlap scoring
  store/entities.go       Deterministic entity extraction and 1-2 hop SQL graph traversal
  store/analytics.go      access_log telemetry, entity stats, and evidence-weighted LoRA candidates
  sync/snapshot.go        WAL status, TRUNCATE checkpoint, VACUUM INTO snapshots
  embed/ollama.go         Ollama /api/embed client with timeout and fallback
  vector/cosine.go        Pure-Go cosine similarity with precomputed norms
lora/
  extract_memories.py     Holt API / SQLite extractor with analytics weighting
  train_lora.py           4-bit NF4 QLoRA trainer
  export_gguf.py          CPU merge, llama.cpp conversion, and quantization
  deploy_model.py         magnitude, ollama, llamacpp, and openai deployment
  run_pipeline.py         Local or remote SSH GPU pipeline orchestrator
  nightly_cron.py         Timeout-enforcing cron wrapper
  test_extract.py         Stdlib-only unittest suite
```

## Roadmap

Planned work that is not yet implemented:

- Optional cross-encoder reranker adapter for second-stage rescoring of top RRF candidates.
- Living markdown page synthesis and export from consolidated observations and evidence graphs.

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
