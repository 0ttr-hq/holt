---
title: "Migrate Markdown Memory Folders to Holt: Import Local Notes into SQLite"
description: "Import Markdown files, CLAUDE.md notes, and YAML frontmatter folders into one searchable Holt SQLite database with MCP access and optional Holt Cloud sync."
slug: "migrate-from-markdown"
canonical: "https://holt.0ttr.com/docs/migrate-from-markdown"
---

# Migrate Markdown Memory Folders to Holt

Consolidate scattered `MEMORY.md`, `CLAUDE.md`, and project Markdown note folders into one indexed Holt SQLite database. Instead of pasting full files into every prompt, agents scan lightweight summaries through `memory_index` and fetch only the sections they need.

## Why move ad-hoc Markdown memory into Holt

| Workflow problem | Raw Markdown folders | Holt (SQLite + MCP) |
| --- | --- | --- |
| Context window bloat | Entire files injected on every turn | Two-phase recall (`memory_index` then `memory_fetch`) |
| Search across projects | `grep` or manual file paths | FTS5 BM25 plus optional Ollama vector RRF search |
| Duplicate or stale notes | Manual editing across files | Passive cosine dedup plus nightly `holt distill` |
| Multi-agent sharing | Git conflicts or copy-paste | Concurrent SQLite WAL API and MCP stdio server |
| Traceability | File path only | `source_ref`, `author_profile`, `tags`, and `verified_at` |

## Prerequisites

- Go 1.24 or later (to build `holt` from source)
- Python 3.9 or later (standard library only, no `pip` packages)
- `curl`
- A local folder of `.md` files (for example `./agent-memory`)

## Step 1: Build and start Holt locally

Compile the static `holt` binary and start the HTTP server against a local SQLite database. Passing `--ollama-url ""` enables zero-dependency FTS5 search; omit it if Ollama is running locally with `nomic-embed-text`.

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

## Step 2: Prepare your Markdown folder (or create a sample fixture)

The importer walks a directory recursively for `*.md` files. It parses optional YAML frontmatter (`title`, `scope`, `bucket`, `tags`, `updated`), splits files on level-2 headings (`## `) when present so long notes become focused memories, and falls back to importing the whole file when there are no `## ` sections.

If you want to test the workflow first, create a sample `./agent-memory` folder:

```bash
mkdir -p agent-memory/backend agent-memory/personal

cat <<'MD' > agent-memory/backend/deploy-checklist.md
---
title: Backend deploy checklist
scope: backend
bucket: team
tags: [deploy, postgres, ops]
updated: 2026-12-10T16:30:00Z
---

## Pre-deploy checks

Run `sqlc generate` and verify zero pending schema diffs before building the release container.

## Rollback procedure

Keep the previous container tag warm for 24 hours. Roll back migrations with `goose down` only after draining worker queues.
MD

cat <<'MD' > agent-memory/personal/editor-prefs.md
---
scope: preferences
bucket: personal
tags: [workflow, git]
---

# Local coding conventions

Use `gofmt` on every Go file and keep commit subjects under 50 characters in imperative mood.
MD
```

## Step 3: Import the Markdown folder into Holt

Run the stdlib-only Python script below against your folder. Each Markdown file or `## ` section gets a deterministic 32-character hex ID based on its relative path and heading, so re-running the script after editing notes updates records in place without creating duplicates.

```bash
HOLT_URL="${HOLT_URL:-http://127.0.0.1:8790}" \
MARKDOWN_DIR="${MARKDOWN_DIR:-./agent-memory}" \
HOLT_DEFAULT_BUCKET="${HOLT_DEFAULT_BUCKET:-team}" \
python3 - <<'PY'
import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

holt_url = os.environ["HOLT_URL"].rstrip("/")
token = os.environ["HOLT_TOKEN"]
root = Path(os.environ["MARKDOWN_DIR"]).resolve()
default_bucket = os.environ.get("HOLT_DEFAULT_BUCKET", "team")

if not root.is_dir():
    sys.exit(f"Markdown directory not found: {root}")

def parse_frontmatter(text):
    if not text.startswith("---\n"):
        return {}, text
    end = text.find("\n---\n", 4)
    if end == -1:
        return {}, text
    meta = {}
    for line in text[4:end].splitlines():
        if ":" not in line:
            continue
        key, val = line.split(":", 1)
        key = key.strip().lower()
        val = val.strip()
        if val.startswith("[") and val.endswith("]"):
            items = [x.strip().strip("'\"") for x in val[1:-1].split(",") if x.strip()]
            meta[key] = items
        else:
            meta[key] = val.strip("'\"")
    return meta, text[end + 5:].lstrip("\n")

def split_sections(body, fallback_title):
    parts = re.split(r"(?m)^##\s+(.+?)\s*$", body)
    sections = []
    preamble = parts[0].strip()
    if len(parts) == 1:
        if preamble:
            h1 = re.match(r"^#\s+(.+?)\s*$", preamble)
            title = h1.group(1).strip() if h1 else fallback_title
            sections.append((title, preamble))
        return sections
    if preamble:
        sections.append((fallback_title, preamble))
    for i in range(1, len(parts), 2):
        heading = parts[i].strip()
        content = parts[i + 1].strip()
        if content:
            sections.append((f"{fallback_title}: {heading}", content))
    return sections

def to_rfc3339(raw, fallback_mtime):
    if isinstance(raw, str) and raw.strip():
        s = raw.strip()
        if s.endswith("Z"):
            s = s[:-1] + "+00:00"
        try:
            dt = datetime.fromisoformat(s)
            if dt.tzinfo is None:
                dt = dt.replace(tzinfo=timezone.utc)
            return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        except ValueError:
            pass
    return datetime.fromtimestamp(fallback_mtime, tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")

created = 0
updated = 0
skipped = 0

for md_file in sorted(root.rglob("*.md")):
    rel_path = md_file.relative_to(root).as_posix()
    raw_text = md_file.read_text(encoding="utf-8").strip()
    if not raw_text:
        skipped += 1
        continue

    meta, body = parse_frontmatter(raw_text)
    bucket = meta.get("bucket") if meta.get("bucket") in ("personal", "team") else default_bucket
    default_scope = md_file.parent.name if md_file.parent != root else "global"
    scope = str(meta.get("scope") or default_scope).strip() or "global"
    doc_title = str(meta.get("title") or md_file.stem.replace("-", " ").replace("_", " ")).strip()

    tags = ["markdown-import"]
    raw_tags = meta.get("tags")
    if isinstance(raw_tags, list):
        for tag in raw_tags:
            if tag and tag not in tags:
                tags.append(tag)
    elif isinstance(raw_tags, str) and raw_tags:
        for tag in [t.strip() for t in raw_tags.split(",") if t.strip()]:
            if tag not in tags:
                tags.append(tag)

    verified_at = to_rfc3339(meta.get("updated") or meta.get("date"), md_file.stat().st_mtime)
    sections = split_sections(body, doc_title)
    if not sections:
        skipped += 1
        continue

    for idx, (sec_title, sec_content) in enumerate(sections):
        ref = f"{rel_path}#section-{idx + 1}"
        holt_id = hashlib.sha256(f"markdown:{ref}".encode("utf-8")).hexdigest()[:32]
        payload = {
            "id": holt_id,
            "bucket": bucket,
            "scope": scope,
            "title": sec_title[:120],
            "content": sec_content,
            "tags": tags,
            "source_harness": "markdown-import",
            "source_ref": ref,
            "author_profile": "migration",
            "verified_at": verified_at,
        }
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
            err_body = exc.read().decode("utf-8", errors="replace")
            sys.exit(f"Failed on {ref}: HTTP {exc.code} {err_body}")

print(f"Markdown import complete: created={created} updated={updated} skipped={skipped}")
PY
```

## Step 4: Verify search, bucket separation, and MCP recall

Check total records, search across sections, verify `personal` and `team` bucket isolation, and inspect the SQLite WAL status:

```bash
curl -sf http://127.0.0.1:8790/healthz
echo ""

curl -sf "http://127.0.0.1:8790/memories/search?q=goose+down&bucket=team&limit=5" \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""

curl -sf "http://127.0.0.1:8790/memories/index?bucket=personal&tag=markdown-import&limit=20" \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""

curl -sf http://127.0.0.1:8790/sync/status \
  -H "Authorization: Bearer $HOLT_TOKEN"
echo ""
```

Test `holt mcp` directly over stdio to confirm agents can query the imported notes:

```bash
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_index","arguments":{"tag":"markdown-import","limit":10}}}' \
  | HOLT_URL="http://127.0.0.1:8790" HOLT_TOKEN="$HOLT_TOKEN" ./holt mcp
```

Re-run the Step 3 script once without changing the files. You should see `created=0 updated=3 skipped=0` and the same `memories_count` in `/healthz`.

## Step 5: Update your MCP client configuration

Save your bearer token in a mode-`0600` file:

```bash
mkdir -p ~/.holt
printf '%s\n' "$HOLT_TOKEN" > ~/.holt/token
chmod 600 ~/.holt/token
```

### Diff replacing a filesystem Markdown MCP server with `holt mcp`

```diff
 {
   "mcpServers": {
-    "memory-files": {
-      "command": "npx",
-      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/agent-memory"]
-    }
+    "holt": {
+      "command": "/usr/local/bin/holt",
+      "args": ["mcp"],
+      "env": {
+        "HOLT_URL": "http://127.0.0.1:8790",
+        "HOLT_TOKEN_FILE": "~/.holt/token",
+        "HOLT_MCP_ALLOW_WRITE": "1",
+        "HOLT_MCP_HARNESS": "claude-code"
+      }
+    }
   }
 }
```

For Claude Code CLI:

```bash
claude mcp add holt -- /usr/local/bin/holt mcp \
  -url http://127.0.0.1:8790 \
  -token-file "$HOME/.holt/token" \
  -allow-write \
  -harness claude-code
```

After verifying `holt mcp` returns your migrated notes, keep the original Markdown folder as a read-only archive or turn off automatic Markdown file injection so agents do not read stale copies.

## When to stay local vs. promote to Holt Cloud

Self-hosted Holt is MIT licensed and runs on one machine with zero recurring cost. Stay local if you work on a single workstation, rely on local Ollama embeddings, or need air-gapped storage.

Promote your migrated SQLite store to [Holt Cloud](https://holt-cloud.0ttr.com) when you want the same memories available from multiple laptops, coding harnesses, or teammates without maintaining a server or syncing files over Git.

| Tier | Price | Agents (API keys) | Memories | Requests per UTC day | Storage | Best fit |
| --- | --- | --- | --- | --- | --- | --- |
| Self-hosted Holt (OSS) | $0 | Unlimited | Unlimited | Unlimited | Local disk | Single workstation, local Ollama, air-gapped setups |
| Holt Cloud Free | $0/month | 1 | 1,000 | 100 | 10 MB | Trying hosted MCP over HTTP with one agent |
| Holt Cloud Personal | $5/month | 10 | Unlimited | 10,000 | 1 GB | Solo developer sharing memory across laptops and tools |
| Holt Cloud Team | $25/month | 50 | Unlimited | 100,000 | 8 GB | Multiple developers and CI agents sharing a team bucket |

### Promote your migrated database with `holt sync`

```bash
# 1. Authenticate with Holt Cloud (writes ~/.holt/credentials.json, mode 0600)
./holt login

# 2. Preview the migration without uploading
./holt sync --db "$HOLT_DB" --dry-run

# 3. Upload every non-expired memory and verify remote search parity
./holt sync --db "$HOLT_DB"
```

`holt sync` sends deterministic NDJSON batches with `X-Holt-Idempotency-Key`, preserves all memory IDs, and checks remote index, FTS5, and vector parity. If you exceed a Free-tier plan limit, `holt sync` exits with code `3` and prints the limit details and billing URL (`https://holt-cloud.0ttr.com/dashboard/billing`).

### Switch your MCP client to Holt Cloud

Connect Claude Code directly over HTTP MCP:

```bash
claude mcp remove holt
claude mcp add --transport http holt https://holt-cloud.0ttr.com/mcp \
  --header "Authorization: Bearer $HOLT_CLOUD_API_KEY"
```

Or update your JSON MCP config to point `holt mcp` at Holt Cloud:

```diff
       "env": {
-        "HOLT_URL": "http://127.0.0.1:8790",
-        "HOLT_TOKEN_FILE": "~/.holt/token",
+        "HOLT_URL": "https://holt-cloud.0ttr.com",
+        "HOLT_TOKEN_FILE": "~/.holt/cloud-token",
         "HOLT_MCP_ALLOW_WRITE": "1",
         "HOLT_MCP_HARNESS": "claude-code"
       }
```

## Frequently asked questions

### Does the importer require YAML frontmatter in every Markdown file?

No. Frontmatter is optional. Without frontmatter, the script uses the parent folder name as `scope` (or `global` at the root), the filename stem as `title`, the file modification time as `verified_at`, and `HOLT_DEFAULT_BUCKET` (`team`) as `bucket`.

### Why split files on `## ` headings instead of storing whole files?

Smaller, focused sections improve FTS5 BM25 ranking and keep `memory_fetch` responses compact. Files without `## ` headings are imported as a single memory record.

### Can I keep editing Markdown files and re-run the importer?

Yes. Each section ID is hashed from `markdown:<relative_path>#section-<index>`. Re-running the script updates changed sections in place without duplicating unchanged ones.

### Does Holt support hybrid vector search on imported Markdown notes?

Yes. Start `holt serve` with Ollama running `nomic-embed-text` (the default `--ollama-url http://127.0.0.1:11434/api/embed`) before running the importer. If Ollama is unreachable, Holt stores the notes with null embeddings and searches them with SQLite FTS5.

### How do I back up or move the SQLite database later?

Call `GET /sync/snapshot` with your bearer token to download a consistent `VACUUM INTO` snapshot (`holt-snapshot.db`), or promote the database directly with `holt sync`.
