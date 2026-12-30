<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Single static Go binary for durable shared memory across AI agents, tools, and harnesses. Holt combines pure-Go SQLite FTS5 full-text search with optional Ollama vector embeddings, two-phase recall, a built-in MCP stdio server, access analytics, and SQLite WAL snapshot sync.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Why Holt

**Your data never leaves. Your model gets smarter.**

Holt ships the full agent memory stack in one static Go binary: SQLite FTS5 and optional vector search, two-phase recall, a built-in MCP server, and nightly distillation from access patterns. Your memories stay in a local SQLite file with no cloud lock-in.

| Dimension | Holt | Mem0 | Zep | Letta (MemGPT) | chromem-go |
| --- | --- | --- | --- | --- | --- |
| **Deployment** | Single static Go binary (`CGO_ENABLED=0`) | Cloud SaaS by default; self-hosted needs multiple services | Server with external services (or Zep Cloud) | Full Python agent runtime and server | Embedded Go library (no server) |
| **Storage** | Pure-Go SQLite file (`modernc.org/sqlite`, WAL mode) | Hosted API or self-hosted external vector store | External Postgres and vector services | Database backend managed by Python runtime | In-process Go structs with optional file persistence |
| **Hybrid search** | Built-in SQLite FTS5 BM25 + optional Ollama vectors fused with Reciprocal Rank Fusion (RRF), optional recency weighting, and FTS5-only fallback | Vector-first; depends on external vector store and embeddings | Hybrid search via external service stack | Agent memory blocks and external stores | Vector similarity only (no FTS5) |
| **Built-in MCP server** | Built-in `holt mcp` JSON-RPC 2.0 stdio server (7 tools) | External integration or hosted tooling | External integration | Agent runtime tooling | None |
| **Two-phase recall** | Built-in compact index (`GET /memories/index`) + selective batch fetch | Single-stage retrieval | Session and memory retrieval | Agent-managed paging | None |
| **Consolidation** | Built-in `holt distill` nightly dedup, merge, and prune from access patterns | Memory extraction API; no consolidation pipeline | Session summarization; no consolidation pipeline | Agent-driven memory edits; no consolidation pipeline | None |
| **Data locality** | Local-first by default; single SQLite file with WAL snapshot sync | Cloud-hosted by default; vendor lock-in on managed tier | Cloud or self-hosted multi-service stack | Local or self-hosted Python stack | In-process inside your Go binary |
| **License** | MIT | Apache-2.0 (OSS) / Proprietary SaaS | Apache-2.0 (OSS) / Proprietary Cloud | Apache-2.0 | MIT |

## Features

- **Single static binary**: compiles with `CGO_ENABLED=0` and zero CGo dependencies using `modernc.org/sqlite` (BSD-3-Clause) and the Go standard library.
- **Built-in MCP server (`holt mcp`)**: pure-Go newline-delimited JSON-RPC 2.0 stdio transport exposing 7 tools: read-only `memory_search`, `memory_list`, `memory_index`, `memory_fetch`, `memory_history`, and write-gated `memory_add`, `memory_downrank`.
- **Write-time bi-temporal claims & conflict detection**: deterministic rule-based claim extraction (`internal/extract`) runs on every write, tracking slot-value facts in the `claims` table and reconciling each `(bucket, scope, slot_key)` slot. When a newer or explicit-transition claim supersedes an older value, searches keep the older note visible and annotate it with `stale_claims` (and `superseded`/`superseded_by` when all claims on the note are superseded) while returning `status: "ok"`. When two current claims disagree with equal precedence (such as identical timestamps and authority), searches return `status: "conflict"` with the unresolved `conflicts` array.
- **Revision history**: overwrites and dedup merges automatically archive the superseded text into `memory_revisions`, queryable via `GET /memories/<id>/history` and the read-only `memory_history` MCP tool.
- **Hybrid search, RRF, recency & mentions**: combines BM25 full-text ranking and cosine-similarity vector search with Reciprocal Rank Fusion (`1 / (k + rank)`, default `k = 60`), falling back to BM25-only when Ollama is unavailable. Optional exponential recency weighting (`HOLT_RECENCY_HALF_LIFE_DAYS`, disabled by default) boosts fresher memories when relevance is comparable, and deterministic `mentions` extraction (proper nouns, `@handles`, `org/repo` identifiers, capitalized multi-word names) is indexed in FTS5 and returned as `mentions` (`omitempty`). Inline passive deduplication compares new writes against existing embeddings above a configurable cosine threshold (default `0.92`) in either `merge` mode (updating the existing memory and incrementing `occurrence_count`) or `link` mode (creating a linked memory with `related_id`).
- **Provenance metadata**: tracks `source_ref`, `author_profile`, and `verified_at` on stored memories, enforced on MCP `memory_add` writes and optionally on HTTP writes via `--require-provenance` / `HOLT_REQUIRE_PROVENANCE`.
- **Nightly distillation (`holt distill`)**: consolidates near-duplicates (`cosine > 0.85`), uses Ollama LLMs (default `qwen3.5:9b`) to merge fragmented topics, condense verbose entries, resolve contradictions (keeping newer), and synthesize cross-cutting insights, plus decays stale access scores and prunes low-relevance memories.
- **Event webhooks (`--webhook-url`)**: POSTs JSON events (`create`, `update`, `delete`) asynchronously on memory mutations.
- **Two-bucket & namespace isolation**: keeps `personal` memories separate from `team` memories, with optional `scope` filtering (`team`, `profile:<name>`, comma-separated scopes, or `*` for all scopes) and profile-scoped default isolation (`profile` / `X-Holt-Profile`, `all_scopes` / `X-Holt-All-Scopes`).
- **Two-phase recall**: lets agents scan lightweight summaries through `GET /memories/index` before fetching full records by ID through `GET /memories/<id>` or `POST /memories/batch`.
- **Access analytics**: tracks `occurrence_count`, `access_count`, `last_accessed_at`, and an `access_log` table exposed via `GET /analytics`.
- **WAL and snapshot sync**: runs SQLite in WAL mode with `GET /sync/status`, `GET /sync/snapshot` (`VACUUM INTO`), and `POST /sync/checkpoint`.
- **Constant-time bearer auth**: validates `Authorization: Bearer <token>` with `crypto/subtle.ConstantTimeCompare` on every endpoint except `GET /healthz`.

## Quickstart

### Install with Homebrew (macOS and Linux)

```bash
brew install 0ttr-hq/tap/holt
```

### Install with curl (SHA-256 verified)

The installer downloads the release archive for your OS and architecture (`darwin` or `linux`, `amd64` or `arm64`) and verifies its SHA-256 checksum against `checksums.txt` before extracting:

```bash
curl -fsSL https://raw.githubusercontent.com/0ttr-hq/holt/main/install.sh | sh
```

To pin a specific release version:

```bash
curl -fsSL https://raw.githubusercontent.com/0ttr-hq/holt/main/install.sh | HOLT_VERSION=v0.1.0 sh
```

### Build from source

Requires Go 1.24 or newer:

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt

CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt
```

### Start the server

Generate a bearer token and start Holt:

```bash
export HOLT_TOKEN="$(openssl rand -base64 32)"
holt serve
```

Verify the binary version and server health:

```bash
holt version
curl -s http://127.0.0.1:8790/healthz
```

## CLI Subcommands

| Command | Description |
| --- | --- |
| `holt serve [flags]` | Run the HTTP memory server |
| `holt [flags]` | Default alias for `holt serve [flags]` (backwards compatible) |
| `holt mcp [flags]` | Run the built-in MCP JSON-RPC 2.0 stdio server |
| `holt distill [flags]` | Run nightly memory consolidation (dedup, LLM distill, decay, prune) |
| `holt login [flags]` | Authenticate with Holt Cloud via browser token callback or `--token` |
| `holt sync [flags]` | Promote a local SQLite memory database to Holt Cloud and verify search parity |
| `holt telemetry [status\|show\|reset]` | Inspect or reset strictly opt-in local usage counters |
| `holt feedback [flags]` | Generate a pre-filled GitHub issue URL and local diagnostic report |
| `holt version` | Print `holt 1.0.0` |

## Configuration

Canonical `HOLT_*` environment variables always take precedence over deprecated legacy aliases (`MEMORY_SERVICE_*`, `MEMORY_MCP_*`, `OLLAMA_*`). When a legacy alias is read at startup, Holt logs a single structured `WARN` entry to `stderr` per legacy variable name without logging any environment variable values.

### HTTP server (`holt serve`)

CLI flags override environment variables:

| Flag | Environment variable (deprecated alias) | Default |
| --- | --- | --- |
| `--host` | `HOLT_HOST` (`MEMORY_SERVICE_HOST`) | `127.0.0.1` |
| `--port` | `HOLT_PORT` (`MEMORY_SERVICE_PORT`) | `8790` |
| `--db` | `HOLT_DB` (`MEMORY_SERVICE_DB`) | `~/.memory-service/memory.db` |
| `--ollama-url` | `HOLT_EMBED_URL` (`OLLAMA_EMBED_URL`) | `http://127.0.0.1:11434/api/embed` |
| `--embed-model` | `HOLT_EMBED_MODEL` (`OLLAMA_EMBED_MODEL`) | `nomic-embed-text` |
| `--embed-timeout` | `HOLT_EMBED_TIMEOUT` (`OLLAMA_EMBED_TIMEOUT`) | `5.0` |
| `--token` | `HOLT_TOKEN` (`MEMORY_SERVICE_TOKEN`) | *(or `HOLT_TOKEN_FILE` / `MEMORY_SERVICE_TOKEN_FILE`)* |
| `--webhook-url` | `HOLT_WEBHOOK_URL` (`MEMORY_SERVICE_WEBHOOK_URL`) | *(unset, disables webhooks)* |
| `--rrf-k` | `HOLT_RRF_K` | `60` |
| `--recency-half-life-days` | `HOLT_RECENCY_HALF_LIFE_DAYS` | `0` *(disabled)* |
| `--dedup-threshold` | `HOLT_DEDUP_THRESHOLD` | `0.92` *(`0` disables)* |
| `--dedup-mode` | `HOLT_DEDUP_MODE` | `merge` *(`merge` or `link`)* |
| `--require-provenance` | `HOLT_REQUIRE_PROVENANCE` | `false` *(`1` or `true` enables)* |
| `--write-hourly-limit` | `HOLT_WRITE_HOURLY_LIMIT` | `0` *(disabled; default max `POST /memories` writes per agent profile per hour)* |
| `--write-profile-hourly-limits` | `HOLT_WRITE_PROFILE_HOURLY_LIMITS` | *(unset; comma-separated `profile=limit` overrides, e.g. `planner=100,curator=60`; `0` disables for that profile)* |
| `--write-burst-limit` | `HOLT_WRITE_BURST_LIMIT` | `0` *(disabled; max `POST /memories` writes per agent profile per burst window)* |
| `--write-burst-window` | `HOLT_WRITE_BURST_WINDOW` | `1m` *(sliding window duration for burst rate limiting)* |
| `--telemetry` | `HOLT_TELEMETRY` | `false` *(opt-in, local-only; overridden by `DO_NOT_TRACK=1`)* |
| `--telemetry-file` | `HOLT_TELEMETRY_FILE` | `~/.holt/telemetry.json` |

Pass `--ollama-url ""` or set `HOLT_EMBED_URL=""` (or deprecated `OLLAMA_EMBED_URL=""`) to disable vector embeddings and run in FTS5-only mode. Existing SQLite databases created by earlier releases are upgraded in place on startup without data loss.

When `--webhook-url` is set, Holt asynchronously POSTs a JSON event on every memory `create`, `update`, and `delete`:

```json
{"event": "create", "memory_id": "...", "title": "...", "bucket": "team", "timestamp": "2026-01-01T00:00:00Z"}
```

### Nightly consolidation (`holt distill`)

Run nightly memory consolidation against a Holt SQLite database:

```bash
./holt distill --db ~/.memory-service/memory.db --ollama-url http://127.0.0.1:11434 --model qwen3.5:9b --dry-run
```

| Flag | Environment variable (deprecated alias) | Default |
| --- | --- | --- |
| `--ollama-url` | `HOLT_OLLAMA_URL` (`OLLAMA_URL`) | `http://127.0.0.1:11434` |
| `--model` | `HOLT_DISTILL_MODEL` | `qwen3.5:9b` |
| `--embed-model` | `HOLT_EMBED_MODEL` (`OLLAMA_EMBED_MODEL`) | `nomic-embed-text` |
| `--embed-timeout` | `HOLT_EMBED_TIMEOUT` (`OLLAMA_EMBED_TIMEOUT`) | `5.0` |
| `--dry-run` | *(none)* | `false` |
| `--db` | `HOLT_DB` (`MEMORY_SERVICE_DB`) | `~/.memory-service/memory.db` |
| `--token` | `HOLT_TOKEN` (`MEMORY_SERVICE_TOKEN`) | *(or `HOLT_TOKEN_FILE` / `MEMORY_SERVICE_TOKEN_FILE`)* |
| `--format` / `--json` | *(none)* | `text` |
| `--dedup-threshold` | *(none)* | `0.85` |
| `--stale-days` | *(none)* | `30` |
| `--decay-factor` | *(none)* | `0.5` |
| `--prune-threshold` | *(none)* | `0.5` |
| `--telemetry` | `HOLT_TELEMETRY` | `false` *(opt-in, local-only; overridden by `DO_NOT_TRACK=1`)* |
| `--telemetry-file` | `HOLT_TELEMETRY_FILE` | `~/.holt/telemetry.json` |

### Holt Cloud Login and Sync (`holt login` and `holt sync`)

Authenticate with Holt Cloud and promote an existing local SQLite memory database without duplicates:

```bash
# Authenticate via browser callback (saves credentials atomically to ~/.holt/credentials.json, mode 0600)
./holt login

# Non-interactive or headless authentication
./holt login --token "$HOLT_CLOUD_TOKEN"

# Preview a local-to-cloud migration without uploading
./holt sync --db ~/.memory-service/memory.db --dry-run

# Upload all non-expired memories idempotently and verify remote index, FTS5, and vector parity
./holt sync --db ~/.memory-service/memory.db
```

`holt login` flags:

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--cloud-url` | `HOLT_CLOUD_URL` | `https://holt-cloud.0ttr.com` |
| `--credentials-file` | `HOLT_CREDENTIALS_FILE` | `~/.holt/credentials.json` |
| `--token` | *(none)* | *(empty; triggers loopback browser callback)* |
| `--no-browser` | *(none)* | `false` *(prints the login URL without launching a browser)* |
| `--timeout` | *(none)* | `2m` |
| `--format` / `--json` | *(none)* | `text` |

`holt sync` flags:

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--db` | `HOLT_DB` (`MEMORY_SERVICE_DB`) | `~/.memory-service/memory.db` |
| `--cloud-url` | `HOLT_CLOUD_URL` *(or saved credentials)* | `https://holt-cloud.0ttr.com` |
| `--token` | `HOLT_CLOUD_TOKEN` *(or saved credentials / `HOLT_TOKEN`)* | *(from credentials file)* |
| `--credentials-file` | `HOLT_CREDENTIALS_FILE` | `~/.holt/credentials.json` |
| `--batch-size` | *(none)* | `100` |
| `--dry-run` | *(none)* | `false` |
| `--skip-verify` | *(none)* | `false` |
| `--timeout` | *(none)* | `2m` |
| `--format` / `--json` | *(none)* | `text` |

`holt sync` preserves every memory ID, sends deterministic NDJSON batches with `X-Holt-Idempotency-Key` to `POST /api/import` (falling back automatically to `POST /memories` if `/api/import` returns `404`), and verifies remote index completeness plus FTS5 and vector search parity. If a free-tier plan limit is hit, `holt sync` exits with code `3` and displays the limit reason, usage counts, and upgrade URL (`https://holt-cloud.0ttr.com/dashboard/billing`).

### MCP stdio server (`holt mcp`)

Add Holt to any MCP-compatible client configuration:

```json
{
  "command": "/usr/local/bin/holt",
  "args": ["mcp"],
  "env": {
    "HOLT_URL": "http://127.0.0.1:8790",
    "HOLT_TOKEN_FILE": "~/.memory-service/token",
    "HOLT_MCP_HARNESS": "mcp"
  }
}
```

| Flag | Environment variable (deprecated alias) | Default |
| --- | --- | --- |
| `-url` | `HOLT_URL` (`MEMORY_SERVICE_URL`) | `http://127.0.0.1:8790` |
| `-token` | `HOLT_TOKEN` (`MEMORY_SERVICE_TOKEN`) | *(unset)* |
| `-token-file` | `HOLT_TOKEN_FILE` (`MEMORY_SERVICE_TOKEN_FILE`) | *(unset)* |
| `-allow-write` | `HOLT_MCP_ALLOW_WRITE` (`MEMORY_MCP_ALLOW_WRITE`; `"1"` or `"true"` enables) | `false` |
| `-harness` | `HOLT_MCP_HARNESS` or `HOLT_CALLER` (`MEMORY_MCP_HARNESS`) | `mcp` |
| `-profile` | `HOLT_PROFILE` or `HOLT_MCP_PROFILE` | *(unset; sends `X-Holt-Profile` for namespace isolation)* |
| `--telemetry` | `HOLT_TELEMETRY` | `false` *(opt-in, local-only; overridden by `DO_NOT_TRACK=1`)* |
| `--telemetry-file` | `HOLT_TELEMETRY_FILE` | `~/.holt/telemetry.json` |

Every request sends `X-Holt-Caller: <harness>` (and `X-Holt-Profile: <profile>` when configured) and `memory_add` stamps `source_harness` with the harness value.

Exposed MCP tools (7 tools):

| Tool | Access | Endpoint | Description |
| --- | --- | --- | --- |
| `memory_search` | Read-only | `GET /memories/search` | Hybrid FTS5 + vector search (`query`, `bucket`, `scope`, `profile`, `all_scopes`, `limit` 1..100) with `status`, `stale_claims`, and `conflicts` |
| `memory_list` | Read-only | `GET /memories/search?q=` | Recent memories (`bucket`, `scope`, `profile`, `all_scopes`, `limit` 1..100) |
| `memory_index` | Read-only | `GET /memories/index` | Two-phase recall phase 1: lightweight summaries (`query`, `bucket`, `scope`, `profile`, `all_scopes`, `tag`, `limit` 1..200, `offset`) |
| `memory_fetch` | Read-only | `POST /memories/batch` | Two-phase recall phase 2: fetch full records by `ids` |
| `memory_add` | Write-gated | `POST /memories` | Create or upsert a memory (`HOLT_MCP_ALLOW_WRITE=1` or `-allow-write` required). Requires `bucket`, `title`, `content`, `source_ref`, and `author_profile`; accepts optional `verified_at` (RFC3339, defaults to current UTC time), `dedup_threshold` (`0`..`1`), and `dedup_mode` (`merge` or `link`) |
| `memory_history` | Read-only | `GET /memories/<id>/history` | List archived revisions of a memory and of texts merged into or replaced by it, newest first (`id`, optional `limit` 1..500, default 50) |
| `memory_downrank` | Write-gated | `POST /memories/<id>/downrank` | Record a domain-scoped downrank penalty (`id`, `domain`, optional `weight` in `(0, 1)`, optional `reason`; requires `HOLT_MCP_ALLOW_WRITE=1` or `-allow-write`) |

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
    "source_harness": "cli",
    "source_ref": "docs/runbook.md#deploy",
    "author_profile": "ops-engineer",
    "verified_at": "2026-01-01T00:00:00Z",
    "dedup_threshold": 0.92,
    "dedup_mode": "merge"
  }'
```

Omit `id` to generate a 32-character lowercase hex ID (`201 Created`). Supply an existing `id` to update in place, preserve `created_at` and `access_count`, and increment `occurrence_count` (`200 OK`).

Provenance and deduplication fields:

- `source_ref`, `author_profile`, and `verified_at` (RFC3339, defaults to current UTC time on create) record provenance metadata and are returned on `GET /memories/<id>`, `POST /memories/batch`, `GET /memories/search`, and MCP `memory_fetch`. When `--require-provenance` / `HOLT_REQUIRE_PROVENANCE` is enabled, `source_ref` and `author_profile` are mandatory on HTTP writes (they are always required on MCP `memory_add`).
- `dedup_threshold` (`0`..`1`, where `0` disables dedup for that write) and `dedup_mode` (`merge` or `link`) override server defaults per write. When cosine similarity exceeds the threshold, `merge` updates the matched memory and returns `deduplicated: true` with `dedup_similarity`, while `link` creates a new memory with `related_id` pointing to the matched record (`deduplicated: true`, `dedup_similarity`, `related_id`).

### Search memories

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=deploy+checklist&bucket=team&limit=5" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Parameter | Description |
| --- | --- |
| `q` | Search text (empty returns most recent items with `mode: "recent"`) |
| `bucket` | Optional `personal` or `team` filter |
| `scope` | Optional exact scope (`team`, `profile:<name>`), comma-separated scope list (`team,profile:curator`), or `*` for all namespaces |
| `profile` | Optional profile name (`curator` or `profile:curator`; also resolved from `X-Holt-Profile` or `X-Holt-Caller: profile:<name>`) to query shared non-profile scopes plus `profile:<name>` by default |
| `all_scopes` | Optional boolean (`true`/`1`, or header `X-Holt-All-Scopes: 1`) returning all namespaces including other `profile:*` buckets even when `profile` is set |
| `limit` | Optional integer clamped to 1..100, default 10 |
| `rrf_k` | Optional positive integer overriding `HOLT_RRF_K` (default 60) |
| `recency_half_life_days` | Optional non-negative float overriding `HOLT_RECENCY_HALF_LIFE_DAYS` (0 disables) |

Returns `mode: "hybrid"` when Ollama embeddings are active and `mode: "fts5_only"` on fallback, scored with Reciprocal Rank Fusion (`sum(1 / (k + rank))`) and optional exponential recency decay (`exp(-ln(2) * age_days / half_life_days)` blended at 50% when `half_life_days > 0`). Responses always include `status` (`"ok"` or `"conflict"`). When a returned memory holds claims superseded by a newer or explicit-transition memory in the same `(bucket, scope, slot_key)`, that result includes `stale_claims` (`slot`, `value`, `current_value`, `superseded_by`), plus `superseded: true` and `superseded_by` when all claims on the memory are superseded. When returned memories hold unresolved conflicting claims on the same slot, the response sets `status: "conflict"` and includes `conflicts` (`slot`, `values: [{value, memory_id}]`). Records with extracted entities include a deduplicated `mentions` JSON array (`omitempty`), indexed in FTS5 for entity-aware search. Every returned record increments `access_count`, updates `last_accessed_at`, and appends a `search` row to `access_log`.

### Two-phase recall

Phase 1 scans lightweight summaries without loading full `content`:

```bash
curl -s "http://127.0.0.1:8790/memories/index?bucket=team&scope=backend&tag=ops&limit=20&offset=0" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Query parameters: `q`, `bucket`, `scope` (exact, comma-separated, or `*`), `profile` (or `X-Holt-Profile` / `X-Holt-Caller: profile:<name>`), `all_scopes` (or `X-Holt-All-Scopes: 1`), `tag` (exact tag match), `limit` (default 50, clamped 1..200), and `offset` (default 0). Each item includes `id`, `bucket`, `scope`, `title`, `tags`, `summary` (400-rune collapsed preview), `source_harness`, `occurrence_count`, `access_count`, `updated_at`, and `score` when `q` is non-empty.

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

### Memory revision history

```bash
curl -s "http://127.0.0.1:8790/memories/<id>/history?limit=50" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Returns archived revisions for `<id>` (newest first, optional `limit` 1..500, default 50) as `{"memory_id": "...", "count": N, "revisions": [...]}`. Returns `404` if the memory does not exist and has no archived revisions.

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

Query parameters: `bucket`, `scope`, `since` (ISO-8601 UTC filter on `access_log.accessed_at`), and `limit` (default 20, clamped 1..100). Returns `total_memories`, `total_accesses`, `by_bucket`, `by_scope`, `top_accessed`, `top_occurrences`, `recent_accesses`, and `top_candidates` (ranked by `access_count + occurrence_count` with full `content`).

### Metrics

```bash
curl -s http://127.0.0.1:8790/metrics \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Read-only operational metrics endpoint reporting `active_count`, `fts5_count`, `vector_count`, `fts_vector_drift` (`fts5_count - vector_count`), `query_latency_ms` (`p50`, `p95`, `sample_count` over the last 1024 search/index queries), and `throttled_writes` (`total`, `hourly`, `burst`, `by_profile`).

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

## Privacy & Opt-In Telemetry

Holt telemetry is disabled by default, runs locally with zero network calls, and honors `DO_NOT_TRACK=1`.

When disabled, Holt never creates or modifies the telemetry file or its parent directory. Setting `DO_NOT_TRACK=1` (or case-insensitive `DO_NOT_TRACK=true`) always disables telemetry, even if `HOLT_TELEMETRY=1` or `--telemetry` is set.

Holt collects zero PII and zero memory contents. It never records hostnames, usernames, IP addresses, file paths, bearer tokens, search queries, or memory titles and contents. Only a strict allowlist of coarse event counters is accepted; unknown event names are ignored:

- `cmd.serve`, `cmd.mcp`, `cmd.distill`, `cmd.feedback`, `cmd.login`, `cmd.sync`
- `api.memory_create`, `api.memory_update`, `api.memory_delete`, `api.memory_search`, `api.memory_index`, `api.memory_batch`, `api.analytics`, `api.sync_snapshot`
- `mcp.tool_call`

When you opt in, Holt writes atomic updates (mode `0600`) to `~/.holt/telemetry.json` using this schema:

```json
{
  "schema_version": 1,
  "holt_version": "1.0.0",
  "os": "linux",
  "arch": "amd64",
  "updated_date": "2026-12-30",
  "counters": {
    "cmd.serve": 1,
    "api.memory_search": 4
  }
}
```

Enable local counters with an environment variable or per-command flag:

```bash
export HOLT_TELEMETRY=1
export HOLT_TELEMETRY_FILE=~/.holt/telemetry.json  # optional override
./holt serve --telemetry
```

Inspect or clear local telemetry at any time:

```bash
./holt telemetry status        # show opt-in state, DO_NOT_TRACK status, and file path
./holt telemetry status --json # machine-readable status
./holt telemetry show          # display recorded local counters
./holt telemetry show --json   # JSON counter snapshot
./holt telemetry reset         # delete the local telemetry file
```

## Feedback & Diagnostics (`holt feedback`)

Generate a pre-filled GitHub issue URL and local diagnostic report without making network calls or reading your memory database:

```bash
# Bug report with pre-filled GitHub issue URL
./holt feedback --kind bug --title "Search timeout with large database" --body "Steps to reproduce..."

# Feature request or question
./holt feedback --kind feature --title "Support tag exclusions"
./holt feedback --kind question --title "WAL checkpoint schedule"

# Machine-readable JSON output
./holt feedback --kind bug --title "Sync snapshot question" --json

# Save a local Markdown report (mode 0600) and optionally include local telemetry counters
./holt feedback --kind bug --title "Distill dry-run output" --include-telemetry --out holt-feedback.md
```

`holt feedback` inspects only non-sensitive runtime diagnostics (`holt_version`, `go_version`, `os`, `arch`, `embeddings_configured`, `telemetry_enabled`, `db_exists`, and `db_size_bytes`). It uses `os.Stat` on `--db` and never opens the database or includes file paths, usernames, embed URLs, tokens, or memory contents in its output. Local telemetry counters are excluded unless you pass `--include-telemetry`.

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

Run the Go test suite:

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test -v ./...
```

## Architecture

```
cmd/holt/main.go          Subcommands (serve, mcp, distill, login, sync, telemetry, feedback, version), flags, graceful shutdown
internal/
  api/server.go           net/http router, bearer auth, JSON and snapshot handlers
  api/webhook.go          Asynchronous create/update/delete webhook dispatcher
  cloud/credentials.go    Atomic mode-0600 Holt Cloud credentials storage
  cloud/login.go          Loopback browser token callback and token verification
  cloud/quota.go          Free-tier quota detection and three-part CLI error formatting
  cloud/sync.go           Idempotent SQLite-to-Cloud NDJSON sync and FTS5/vector parity checks
  distill/distill.go      Near-duplicate merge, LLM consolidation, decay, and pruning
  distill/llm.go          Ollama /api/chat and /api/generate JSON client
  envutil/envutil.go      Canonical-first env lookup and once-per-startup deprecation warnings
  extract/                Deterministic write-time claim, entity, slot, value, and intent extraction
  feedback/feedback.go    Zero-PII diagnostic reports and pre-filled GitHub issue URL builder
  mcp/server.go           Stdlib-only JSON-RPC 2.0 MCP stdio server (7 tools)
  store/sqlite.go         Pure-Go SQLite store, WAL pragmas, migrations, passive dedup, CRUD
  store/claims.go         Slot reconciliation, stale_claims, and conflict detection
  store/revisions.go      Revision archiving on overwrite/merge and revision history queries
  store/mentions.go       Deterministic entity mention extraction (proper nouns, @handles, org/repo)
  store/search.go         RRF hybrid BM25 + cosine search, recency weighting, FTS5 sanitizer, index
  store/analytics.go      access_log telemetry and top candidate aggregation
  sync/snapshot.go        WAL status, TRUNCATE checkpoint, VACUUM INTO snapshots
  telemetry/telemetry.go  Strictly opt-in, local-only allowlisted counter storage
  embed/ollama.go         Ollama /api/embed client with timeout and fallback
  vector/cosine.go        Pure-Go cosine similarity
```

## Migration Guides

- [Migrate from Mem0 to Holt](docs/migrate-from-mem0.md): export Mem0 JSON, import into a local SQLite database, update MCP config, and optionally promote with `holt sync`.
- [Migrate Markdown Memory Folders to Holt](docs/migrate-from-markdown.md): import `.md` note folders and YAML frontmatter into SQLite, switch to `holt mcp`, and optionally promote to Holt Cloud.

## Pricing and Self-Hosted TCO

- [Holt OSS vs. Holt Cloud Pricing and TCO](docs/pricing.md): side-by-side feature and usage-cap tables for Holt OSS, Holt Cloud Free ($0/month), Pro ($5/month), and Team ($25/month flat), plus verified VPS cost baselines. The static page source lives at [`site/pricing/index.html`](site/pricing/index.html).

## Brand Assets

Holt brand assets live in [`brand/`](brand/) and follow the [Holt Brand Guide](brand/BRAND_GUIDE.md).

| Asset | Preview | File |
| --- | --- | --- |
| Full logo (512x512) | <img src="brand/logo.svg" alt="Holt full logo" width="96"/> | [`brand/logo.svg`](brand/logo.svg) |
| Logo mark (256x256) | <img src="brand/logo-mark.svg" alt="Holt logo mark" width="64"/> | [`brand/logo-mark.svg`](brand/logo-mark.svg) |
| README banner (1200x400) | Shown at top of this page | [`brand/banner.svg`](brand/banner.svg) |

## License

The entire Holt repository is published under the [MIT License](LICENSE), including the core Go engine, HTTP API, MCP server, search, sync, distill CLI, and all examples. No Contributor License Agreement (CLA) is required for contributions.

You can use, copy, modify, self-host, distribute, and embed Holt in personal or commercial software under MIT terms. Preserve the copyright and permission notice from [LICENSE](LICENSE).

---

<p align="center">
  <sub>Built by <a href="https://github.com/0ttr-hq">0ttr</a></sub>
</p>
