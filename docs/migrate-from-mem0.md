---
title: "Migrate from Mem0 to Holt: Import JSON Exports into Local SQLite Memory"
description: "Export Mem0 memories as JSON and import them into a single Holt SQLite database with FTS5 search, MCP stdio access, and optional Holt Cloud sync."
slug: "migrate-from-mem0"
canonical: "https://holt.0ttr.com/docs/migrate-from-mem0"
---

# Migrate from Mem0 to Holt

Move your existing Mem0 JSON export into a single local Holt SQLite file in under five minutes. After migration, your agents query the same memories over HTTP or `holt mcp` with zero per-write LLM extraction fees, no external vector database, and full local file ownership.

## What changes when you move from Mem0 to Holt

| Area | Mem0 | Holt (self-hosted) |
| --- | --- | --- |
| Storage | Hosted cloud API or external vector and graph databases | One local SQLite file (`WAL` mode) |
| Write path | Runs an LLM extraction call on each `add()` | Direct write with deterministic IDs and optional cosine dedup |
| Search | Vector-first search through external store | SQLite FTS5 BM25 plus optional local Ollama vectors with RRF |
| Agent protocol | SDK or separate MCP wrapper | Built-in `holt mcp` stdio server (5 tools) and HTTP API |
| Backup and portability | API export | Copy the SQLite file or download `GET /sync/snapshot` |

## Prerequisites

- Go 1.24 or later (to build `holt` from source)
- Python 3.9 or later (standard library only, no `pip` packages)
- `curl`
- Your Mem0 export file (`mem0-export.json`)

## Step 1: Build and start Holt locally

Clone the repository, compile the static binary, and start a local Holt server backed by a SQLite file. Passing `--ollama-url ""` runs Holt in FTS5-only mode with zero external services; omit that flag if you already run Ollama with `nomic-embed-text`.

```bash
git clone https://github.com/0ttr-hq/holt.git
cd holt
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ./holt ./cmd/holt

export HOLT_TOKEN="$(openssl rand -hex 24)"
export HOLT_DB="$HOME/.holt/memory.db"
mkdir -p "$(dirname "$HOLT_DB")"

./holt serve --db "$HOLT_DB" --token "$HOLT_TOKEN" --ollama-url "" &
HOLT_PID=$!

curl -sf http://127.0.0.1:8790/healthz
```

Expected response:

```json
{"db":"/home/you/.holt/memory.db","memories_count":0,"status":"ok"}
```

## Step 2: Export memories from Mem0 as JSON

Export from either the Mem0 Python SDK or the Mem0 Platform REST API. The import script in Step 3 accepts both the `{"results": [...]}` object wrapper and a top-level JSON array `[...]`.

### Option A: Export from Mem0 OSS (Python SDK)

```bash
python3 - <<'PY'
import json
from mem0 import Memory

m = Memory()
payload = m.get_all(user_id="default")
with open("mem0-export.json", "w", encoding="utf-8") as fh:
    json.dump(payload, fh, indent=2)
print("Wrote mem0-export.json")
PY
```

### Option B: Export from Mem0 Platform API

```bash
curl -sf "https://api.mem0.ai/v1/memories/?user_id=default&page=1&page_size=500" \
  -H "Authorization: Token $MEM0_API_KEY" \
  -o mem0-export.json
```

### Sample fixture for testing

If you want to verify the pipeline before touching production data, create a sample `mem0-export.json` file:

```bash
cat <<'JSON' > mem0-export.json
{
  "results": [
    {
      "id": "mem0-9f1a01",
      "memory": "Production Postgres runs on port 5432 with pgBouncer pooling enabled.",
      "user_id": "backend",
      "categories": ["infra", "database"],
      "metadata": {"source": "runbook", "env": "prod"},
      "created_at": "2026-10-12T14:22:00Z",
      "updated_at": "2026-11-03T09:15:00Z"
    },
    {
      "id": "mem0-9f1a02",
      "memory": "CI builds use CGO_ENABLED=0 so Linux release binaries stay static.",
      "agent_id": "release-bot",
      "categories": ["ci", "go"],
      "metadata": {"repo": "payments-api"},
      "created_at": "2026-11-18T18:05:30Z"
    },
    {
      "id": "mem0-9f1a03",
      "memory": "Prefer pytest -q with --maxfail=1 during local verification.",
      "user_id": "alex",
      "categories": ["testing", "preferences"],
      "metadata": {},
      "created_at": "2026-12-01T08:00:00Z"
    }
  ]
}
JSON
```

## Step 3: Import the Mem0 JSON export into Holt

This script reads `mem0-export.json` and writes every record to Holt via `POST /memories`.

How fields map:

- `id`: Deterministic 32-character lowercase hex hash of `mem0:<original_id>`. Re-running the import updates existing records in place instead of creating duplicates.
- `bucket`: Defaults to `team` (override with `HOLT_IMPORT_BUCKET=personal`).
- `scope`: Uses Mem0 `agent_id`, then `user_id`, then `run_id`, falling back to `global`.
- `title`: First 80 characters of the Mem0 `memory` text (single line).
- `content`: Full Mem0 `memory` text, plus any non-empty `metadata` key-value pairs appended as a short footer so no context is lost.
- `tags`: Combines `mem0-import` with Mem0 `categories`.
- `source_ref` and `verified_at`: Records `mem0:<original_id>` and preserves `updated_at` or `created_at` in RFC3339 UTC format.

```bash
HOLT_URL="${HOLT_URL:-http://127.0.0.1:8790}" \
HOLT_IMPORT_BUCKET="${HOLT_IMPORT_BUCKET:-team}" \
MEM0_EXPORT_FILE="${MEM0_EXPORT_FILE:-mem0-export.json}" \
python3 - <<'PY'
import hashlib
import json
import os
import sys
import urllib.error
import urllib.request
from datetime import datetime, timezone

holt_url = os.environ["HOLT_URL"].rstrip("/")
token = os.environ["HOLT_TOKEN"]
bucket = os.environ.get("HOLT_IMPORT_BUCKET", "team")
export_file = os.environ["MEM0_EXPORT_FILE"]

def to_rfc3339(raw):
    if not raw or not isinstance(raw, str):
        return None
    s = raw.strip()
    if not s:
        return None
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    try:
        dt = datetime.fromisoformat(s)
    except ValueError:
        return None
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=timezone.utc)
    return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")

with open(export_file, "r", encoding="utf-8") as fh:
    raw_data = json.load(fh)

if isinstance(raw_data, dict):
    records = raw_data.get("results") or raw_data.get("memories") or []
elif isinstance(raw_data, list):
    records = raw_data
else:
    sys.exit("Unsupported JSON root: expected object with 'results' or array")

created = 0
updated = 0
skipped = 0

for idx, item in enumerate(records):
    text = (item.get("memory") or item.get("text") or item.get("content") or "").strip()
    if not text:
        skipped += 1
        continue

    orig_id = str(item.get("id") or f"row-{idx}")
    holt_id = hashlib.sha256(f"mem0:{orig_id}".encode("utf-8")).hexdigest()[:32]

    scope = str(
        item.get("agent_id")
        or item.get("user_id")
        or item.get("run_id")
        or "global"
    ).strip() or "global"

    first_line = " ".join(text.splitlines()).strip()
    title = first_line[:77] + "..." if len(first_line) > 80 else first_line

    metadata = item.get("metadata") if isinstance(item.get("metadata"), dict) else {}
    content = text
    if metadata:
        meta_pairs = ", ".join(f"{k}={v}" for k, v in sorted(metadata.items()))
        content = f"{text}\n\nMetadata: {meta_pairs}"

    tags = ["mem0-import"]
    for cat in item.get("categories") or []:
        if isinstance(cat, str) and cat.strip() and cat.strip() not in tags:
            tags.append(cat.strip())

    payload = {
        "id": holt_id,
        "bucket": bucket,
        "scope": scope,
        "title": title,
        "content": content,
        "tags": tags,
        "source_harness": "mem0-import",
        "source_ref": f"mem0:{orig_id}",
        "author_profile": "migration",
    }

    verified_at = to_rfc3339(item.get("updated_at") or item.get("created_at"))
    if verified_at:
        payload["verified_at"] = verified_at
    valid_at = to_rfc3339(item.get("created_at"))
    if valid_at:
        payload["valid_at"] = valid_at

    req = urllib.request.Request(
        f"{holt_url}/memories",
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            if resp.status == 201:
                created += 1
            else:
                updated += 1
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace")
        sys.exit(f"Failed on Mem0 record {orig_id}: HTTP {exc.code} {body}")

print(f"Mem0 import complete: created={created} updated={updated} skipped={skipped}")
PY
```

## Step 4: Verify search, two-phase recall, and MCP access

Confirm the record count, run a full-text search, inspect the compact two-phase recall index, and check SQLite WAL status:

```bash
curl -sf http://127.0.0.1:8790/healthz
echo ""

curl -sf "http://127.0.0.1:8790/memories/search?q=pgBouncer&limit=5" \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""

curl -sf "http://127.0.0.1:8790/memories/index?tag=mem0-import&limit=20" \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""

curl -sf http://127.0.0.1:8790/sync/status \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""
```

Verify the built-in MCP stdio bridge responds to `initialize` and `tools/call`:

```bash
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_search","arguments":{"query":"static","limit":5}}}' \
  | HOLT_URL="http://127.0.0.1:8790" HOLT_TOKEN="$HOLT_TOKEN" ./holt mcp
```

Re-run the Step 3 script once to confirm idempotency. The second run should report `created=0 updated=3 skipped=0` and keep `memories_count` unchanged.

## Step 5: Update your MCP client configuration

Replace your Mem0 MCP entry with `holt mcp`. Store your bearer token in a mode-`0600` file (`~/.holt/token`) so the secret stays out of config files.

```bash
mkdir -p ~/.holt
printf '%s\n' "$HOLT_TOKEN" > ~/.holt/token
chmod 600 ~/.holt/token
```

### Diff for local SQLite (`holt mcp` stdio)

Apply this diff to your MCP client configuration (Claude Desktop, Cursor, or any JSON-based MCP host):

```diff
 {
   "mcpServers": {
-    "mem0": {
-      "command": "npx",
-      "args": ["-y", "@mem0/mcp-server"],
-      "env": {
-        "MEM0_API_KEY": "m0-your-api-key"
-      }
-    }
+    "holt": {
+      "command": "/usr/local/bin/holt",
+      "args": ["mcp"],
+      "env": {
+        "HOLT_URL": "http://127.0.0.1:8790",
+        "HOLT_TOKEN_FILE": "~/.holt/token",
+        "HOLT_MCP_ALLOW_WRITE": "1",
+        "HOLT_MCP_HARNESS": "cursor"
+      }
+    }
   }
 }
```

For Claude Code CLI, remove the old server and register `holt mcp`:

```bash
claude mcp remove mem0
claude mcp add holt -- /usr/local/bin/holt mcp \
  -url http://127.0.0.1:8790 \
  -token-file "$HOME/.holt/token" \
  -allow-write \
  -harness claude-code
```

## When to stay local vs. promote to Holt Cloud

Self-hosted Holt is MIT licensed and free forever. Stay on a local SQLite database when a single developer or single server owns the memory store, or when policy requires air-gapped storage.

Promote your migrated SQLite file to [Holt Cloud](https://holt-cloud.0ttr.com) when you want a managed HTTPS and MCP endpoint shared across laptops, CI runners, or teammates without running your own server.

| Tier | Price | Agents (API keys) | Memories | Requests per UTC day | Storage | Best fit |
| --- | --- | --- | --- | --- | --- | --- |
| Self-hosted Holt (OSS) | $0 | Unlimited | Unlimited | Unlimited | Local disk | Single machine, local Ollama, air-gapped setups |
| Holt Cloud Free | $0/month | 1 | 1,000 | 100 | 10 MB | Evaluating hosted MCP over HTTP |
| Holt Cloud Personal | $5/month | 10 | Unlimited | 10,000 | 1 GB | One developer syncing multiple laptops and agent tools |
| Holt Cloud Team | $25/month | 50 | Unlimited | 100,000 | 8 GB | Shared team memory across developers and CI agents |

### Promote your migrated database with `holt sync`

`holt sync` uploads every non-expired record from your local SQLite file with deterministic idempotency keys, preserves your memory IDs, and verifies remote index, FTS5, and vector parity:

```bash
# 1. Authenticate with Holt Cloud (saves credentials to ~/.holt/credentials.json, mode 0600)
./holt login

# 2. Preview the upload without writing to the cloud
./holt sync --db "$HOLT_DB" --dry-run

# 3. Upload and verify search parity
./holt sync --db "$HOLT_DB"
```

If a Free-tier plan limit is exceeded during sync, `holt sync` exits with code `3` and prints the limit reason, current usage counts, and billing URL (`https://holt-cloud.0ttr.com/dashboard/billing`).

### Switch your MCP client to Holt Cloud

Once synced, point Claude Code directly at Holt Cloud's HTTP MCP endpoint:

```bash
claude mcp remove holt
claude mcp add --transport http holt https://holt-cloud.0ttr.com/mcp \
  --header "Authorization: Bearer $HOLT_CLOUD_API_KEY"
```

Or update your local `holt mcp` config to proxy to Holt Cloud:

```diff
       "env": {
-        "HOLT_URL": "http://127.0.0.1:8790",
-        "HOLT_TOKEN_FILE": "~/.holt/token",
+        "HOLT_URL": "https://holt-cloud.0ttr.com",
+        "HOLT_TOKEN_FILE": "~/.holt/cloud-token",
         "HOLT_MCP_ALLOW_WRITE": "1",
         "HOLT_MCP_HARNESS": "cursor"
       }
```

## Frequently asked questions

### Does Holt require an LLM API key to import Mem0 memories?

No. Holt writes directly to SQLite and indexes text with FTS5 at zero LLM cost. If you want hybrid vector search, run Ollama locally with `nomic-embed-text` and omit `--ollama-url ""`.

### What happens if I run the Mem0 import script more than once?

Nothing is duplicated. Each record receives a deterministic 32-character hex ID derived from `mem0:<original_id>`. Subsequent runs update the matching record in place and preserve `created_at` and `access_count`.

### Can I keep personal and team Mem0 memories separate?

Yes. Run the import script twice with different export files and set `HOLT_IMPORT_BUCKET=personal` for private user notes and `HOLT_IMPORT_BUCKET=team` for shared engineering context. Holt isolates `personal` and `team` buckets in search and index queries.

### How do I clean up noisy Mem0 extraction entries after importing?

Run `holt distill --db "$HOLT_DB" --dry-run` against a local Ollama model to preview near-duplicate merges and stale-entry pruning before applying changes. You can also delete individual entries via `DELETE /memories/<id>`.

### Can I export my data back out of Holt Cloud later?

Yes. Every Holt server, including Holt Cloud, exposes `GET /sync/snapshot`, which downloads a consistent point-in-time SQLite file (`VACUUM INTO`) that you can run locally with the open-source `holt` binary.
