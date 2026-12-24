# Holt HTTP & MCP API Reference

Holt exposes a JSON HTTP API (default port `8790`) and a built-in MCP JSON-RPC 2.0 stdio server (`holt mcp`).

## Authentication

Every endpoint except `GET /healthz` requires a bearer token:

```http
Authorization: Bearer <token>
```

- **Single-tenant mode (default):** `<token>` matches `--token` / `MEMORY_SERVICE_TOKEN` (validated in constant time).
- **Multi-tenant mode (`--multi-tenant`):**
  - Memory, analytics, and sync endpoints accept a tenant API key (`holt_sk_...`). Each key is hashed with SHA-256 and bound to a single tenant's isolated SQLite database.
  - Admin endpoints (`/admin/tenants*`) require `--admin-token` / `HOLT_ADMIN_TOKEN`.

Optional header: `X-Holt-Caller: <agent-name>` records the caller in access logs and audit trails.

## Rate Limit Headers (Multi-Tenant Mode)

Every authenticated tenant response includes:

- `X-RateLimit-Limit`: configured requests per minute for the tenant.
- `X-RateLimit-Remaining`: remaining tokens in the current bucket.
- `X-RateLimit-Reset`: Unix timestamp (seconds) when the next token refills.

When the bucket is exhausted, Holt returns `429 Too Many Requests` with a `Retry-After` header (seconds) and:

```json
{"error": "rate limit exceeded"}
```

When creating a new memory would exceed the tenant's `max_memories` quota, Holt returns `402 Payment Required`:

```json
{"error": "memory quota exceeded", "limit": 1000, "current": 1000, "plan": "free"}
```

## Health

### `GET /healthz`

Public liveness check. No authentication required.

```bash
curl -s http://127.0.0.1:8790/healthz
```

Response (`200 OK`):

```json
{"status": "ok"}
```

In multi-tenant mode, the response includes `"mode": "multi-tenant"`.

## Memories

### `POST /memories`

Create or update a memory. Inline passive deduplication merges near-identical writes (`cosine > 0.92`) and increments `occurrence_count`.

Request body:

```json
{
  "title": "Go build flags",
  "content": "Build static binaries with CGO_ENABLED=0 go build -trimpath -ldflags=\"-s -w\".",
  "bucket": "team",
  "scope": "engineering",
  "tags": ["go", "build"],
  "source_harness": "cli",
  "ttl_seconds": 0
}
```

- `bucket`: `"personal"` or `"team"` (default `"personal"`).
- `scope`: arbitrary string namespace (default `"global"`).
- `id`: optional string; when provided and matching an existing memory, updates that record in place.
- `ttl_seconds`: optional positive integer; memory expires automatically after this duration.

### `GET /memories/search`

Hybrid FTS5 BM25 + vector cosine search (falls back to FTS5-only when embeddings are disabled or Ollama is unreachable).

Query parameters:

- `q` (required): search query string.
- `bucket`: optional `"personal"` or `"team"`.
- `scope`: optional scope filter.
- `limit`: max results (default `10`).
- `mode`: `"hybrid"` (default), `"fts"`, or `"vector"`.

```bash
curl -s -H "Authorization: Bearer $HOLT_TOKEN" \
  "http://127.0.0.1:8790/memories/search?q=build+flags&bucket=team&limit=5"
```

### `GET /memories/index`

Two-phase recall, phase 1: returns compact summaries (ID, title, bucket, scope, tags, preview) without full content bodies.

Query parameters: `bucket`, `scope`, `limit`, `offset`.

### `POST /memories/batch`

Two-phase recall, phase 2: fetch full memory records for a list of IDs.

```json
{"ids": ["mem-1", "mem-2"]}
```

### `GET /memories/{id}`

Fetch a single memory by ID. Returns `404` if not found or expired.

### `DELETE /memories/{id}`

Delete a memory by ID.

## Analytics & Sync

### `GET /analytics`

Returns aggregate counts, access statistics, and top LoRA training candidates (`?bucket=personal|team` optional).

### `GET /sync/status`

Returns SQLite journal mode, WAL page info, and database size.

### `GET /sync/snapshot`

Streams a consistent SQLite snapshot created via `VACUUM INTO` (`application/octet-stream`). In multi-tenant mode, snapshots only the authenticated tenant's isolated database.

### `POST /sync/checkpoint`

Triggers a SQLite WAL checkpoint (`PRAGMA wal_checkpoint(TRUNCATE)`).

## Multi-Tenant Admin API

Enabled only when `--multi-tenant` is set. Requires `Authorization: Bearer $HOLT_ADMIN_TOKEN`.

| Method & Path | Description |
| --- | --- |
| `POST /admin/tenants` | Create a tenant and return its initial `holt_sk_...` API key (shown once). |
| `GET /admin/tenants` | List all tenants. |
| `GET /admin/tenants/{id}` | Get tenant details and usage (`memory_count`, `db_bytes`, `active_keys`). |
| `PATCH /admin/tenants/{id}` | Update `name`, `plan`, `max_memories`, `rate_limit_rpm`, `rate_limit_burst`, or `disabled`. |
| `DELETE /admin/tenants/{id}` | Delete a tenant and remove its isolated SQLite database. |
| `POST /admin/tenants/{id}/keys` | Mint a new API key for a tenant (plaintext shown once). |
| `GET /admin/tenants/{id}/keys` | List key metadata and prefixes (never hashes). |
| `DELETE /admin/tenants/{id}/keys/{key_id}` | Revoke an API key immediately. |

Example creating a tenant:

```bash
curl -s -X POST http://127.0.0.1:8790/admin/tenants \
  -H "Authorization: Bearer $HOLT_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"id":"acme","name":"Acme Corp","plan":"free","max_memories":1000,"rate_limit_rpm":60,"rate_limit_burst":20}'
```

## MCP Stdio Server (`holt mcp`)

`holt mcp` speaks newline-delimited JSON-RPC 2.0 over stdio and proxies to any Holt HTTP server (single-tenant or multi-tenant):

- `memory_search`: hybrid search across memories.
- `memory_list`: list recent memories.
- `memory_index`: two-phase recall phase 1.
- `memory_fetch`: two-phase recall phase 2 (fetch full records by ID).
- `memory_add`: write a memory (disabled unless `--allow-write` or `HOLT_MCP_ALLOW_WRITE=1` is set).
