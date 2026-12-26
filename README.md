<p align="center">
  <img src="brand/banner.svg" alt="Holt, memory engine for AI agents by 0ttr" width="800"/>
</p>

# Holt

Holt is a memory server for AI agents. It is a single static Go binary with a SQLite file behind it, and it speaks HTTP and MCP, so any agent or harness that can do either can share the same memory.

Built by [0ttr](https://github.com/0ttr-hq). MIT licensed.

## Why Holt

Most agent memory is a pile of notes with a search box on top. That works until a note goes out of date, and then the agent confidently repeats the old port number.

Holt keeps the notes, and it also keeps track of what they say. When a newer memory changes a fact that an older one stated, the older one is marked as stale in search results (with a pointer to the memory that replaced it). When 2 memories disagree and neither is clearly newer or more trusted, search says so instead of picking one. Nothing is ever overwritten silently, every change to a memory lands in a history you can read back.

It runs on your machine. There is no account, no cloud service, and no second database to operate. Embeddings and the nightly LLM pass are optional and use a local [Ollama](https://ollama.com/) if you have one (the nightly pass can also use a hosted model, if you opt in).

A hosted version is something we're considering. If you'd use one, email hello@0ttr.com and tell us what you'd want from it.

## Features

- **Single static binary**: compiles with `CGO_ENABLED=0` using `modernc.org/sqlite` (BSD-3-Clause) and the Go standard library.
- **History for every memory**: updates, merges, and deletes by the nightly job archive the previous version first. Read it back with `GET /memories/<id>/history`.
- **Stale and conflicting facts are flagged**: Holt extracts simple facts ("the ledger API port is 9200") from memories as they are written. Search results carry `superseded`, `stale_claims`, and a `conflict` status when memories disagree. When only part of a memory has been replaced, the result is marked `outdated` for the question being asked (with `replaced_by` and the `outdated_statements` themselves) and its replacement is moved up to its place (`superseded=include` keeps the ranked order). `superseded=exclude` leaves most of these results out and lists each one in `replaces` on its replacement. A result is only marked when its replacement is in the results too, and like any result it can be left out by `max_tokens`.
- **Multi-signal search**: full-text (SQLite FTS5 BM25), optional vectors, linked memories, time windows parsed from the query ("last week"), and how often a memory has been reinforced are ranked separately, then merged with reciprocal rank fusion.
- **Weak-evidence signal**: when the stored memories don't mention the distinctive terms of a query, the response says `status: "weak"` so the agent can tell a real hit from a nearest neighbor. `abstain=strict` returns nothing instead.
- **Token budgets**: `max_tokens` on search packs the best results that fit.
- **Built-in MCP server (`holt mcp`)**: newline-delimited JSON-RPC 2.0 over stdio with 6 tools.
- **Passive dedup**: a new write that is a near-duplicate of an existing memory (cosine above `0.92`) is merged into it, unless the 2 state different values for the same fact.
- **Nightly consolidation (`holt distill`)**: uses an LLM to read your notes and pull out the facts and links the write-time rules missed, so updates and disagreements written in ordinary language get flagged too. It also compares each note with a few related ones and records which statement replaced which, quoting both (a link is only kept when both quotes really appear in the notes). It also merges near-duplicates, decays stale access counts, and prunes outdated notes that a newer note has clearly replaced. It doesn't rewrite or merge your notes by topic, and when it can't tell which of 2 notes is newer it reports a conflict instead of picking one.
- **Two-phase recall**: scan lightweight summaries through `GET /memories/index`, then fetch full records by ID.
- **Two buckets**: `personal` and `team`, with an optional `scope` such as `global`, `myproject`, or `backend`.
- **Event webhooks (`--webhook-url`)**: POSTs a JSON event on every create, update, and delete.
- **WAL and snapshot sync**: `GET /sync/status`, `GET /sync/snapshot` (`VACUUM INTO`), and `POST /sync/checkpoint`.
- **Bearer auth**: every endpoint except `GET /healthz` requires a token, compared in constant time.

## What it doesn't do

The write-time fact extraction is a set of plain text rules, and it is deliberately cautious. It catches config-style statements (`ledger.port = 9200`, "the ledger API port is 9200") and stays quiet on anything hedged, reverted, or ambiguous. On loosely written notes (chat messages, meeting notes, personal reminders) it catches very little by itself, which is what the nightly LLM pass is for. Treat `stale_claims`, `outdated`, and `conflict` as hints for the agent to check, they are not a guarantee that every outdated memory gets caught, and a link the LLM got wrong can mark a memory that is still true (you can list and remove links, see below). Questions about what was true at some earlier date are still a weak spot. `superseded=exclude` can leave out a note that still holds, or one that a question about the past ("before March", "used to") needed, and `superseded=demote` ranks a memory replaced in full behind every current one, which can put it past the end of the list. For questions about history use `superseded=include`, which keeps the ranked order (under `exclude` you can also fetch the note by the id in `replaces`).

The weak-evidence signal keys on rare words in the query. It will sometimes fire on a query that does have an answer, which is why it only signals by default.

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
| `holt [flags]` | Default alias for `holt serve [flags]` |
| `holt mcp [flags]` | Run the built-in MCP JSON-RPC 2.0 stdio server |
| `holt distill [flags]` | Run nightly memory consolidation |
| `holt version` | Print the version |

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

Pass `--ollama-url ""` or set `OLLAMA_EMBED_URL=""` to disable vector embeddings. Existing SQLite databases are upgraded in place on startup without data loss.

When `--webhook-url` is set, Holt asynchronously POSTs a JSON event on every memory `create`, `update`, and `delete`:

```json
{"event": "create", "memory_id": "...", "title": "...", "bucket": "team", "timestamp": "2026-01-01T00:00:00Z"}
```

### Nightly consolidation (`holt distill`)

```bash
./holt distill --db ~/.memory-service/memory.db --ollama-url http://127.0.0.1:11434 --model qwen3.5:9b --dry-run
```

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--ollama-url` | `OLLAMA_URL` | `http://127.0.0.1:11434` |
| `--model` | `HOLT_DISTILL_MODEL` | `qwen3.5:9b` (ollama), `claude-sonnet-5-6` (anthropic), required for openai |
| `--llm-provider` | `HOLT_LLM_PROVIDER` | `ollama` (or `anthropic`, `openai`) |
| `--llm-url` | `HOLT_LLM_URL` | `https://api.anthropic.com` / `https://api.openai.com/v1` |
| `--llm-effort` | `HOLT_LLM_EFFORT` | *(unset; Anthropic only)* |
| `--llm-allow-insecure-http` | `HOLT_LLM_ALLOW_INSECURE_HTTP=1` | `false` |
| `--dry-run` | *(none)* | `false` |
| `--db` | `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` |
| `--token` | `MEMORY_SERVICE_TOKEN` | *(or `MEMORY_SERVICE_TOKEN_FILE`)* |
| `--format` / `--json` | *(none)* | `text` |
| `--dedup-threshold` | *(none)* | `0.85` |
| `--stale-days` | *(none)* | `30` |
| `--decay-factor` | *(none)* | `0.5` |
| `--prune-threshold` | *(none)* | `0.5` |

Memories that distill merges or prunes are archived to history first, so a bad merge can be read back.

How much distill finds depends on the model. In our own evaluation the default 9B local model added little, and larger hosted models added a lot more, so if outdated facts matter to you, point it at the strongest model you're comfortable with.

By default distill talks to a local Ollama and nothing leaves your machine. If you'd rather use a hosted model, set `--llm-provider anthropic` or `--llm-provider openai` (any OpenAI-compatible endpoint works through `--llm-url`). The API key is read from `HOLT_LLM_API_KEY`, then the file named by `HOLT_LLM_API_KEY_FILE`, then `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`. This sends memory content to that provider, so it is opt-in and distill prints where the content is going before it starts. `--llm-url` must be https unless it points at your own machine (pass `--llm-allow-insecure-http` if you really want plain http elsewhere), and redirects from the endpoint are treated as errors so the key can't be sent somewhere you didn't name.

```bash
HOLT_LLM_API_KEY=... ./holt distill --llm-provider anthropic --ollama-url "" --dry-run
```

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

| Tool | Access | Endpoint | Description |
| --- | --- | --- | --- |
| `memory_search` | Read-only | `GET /memories/search` | Search (`query`, `bucket`, `scope`, `limit`, `max_tokens`, `superseded`, `abstain`). Adds plain-text notes for weak evidence, conflicts, stale results, and the results listed in `replaces` |
| `memory_list` | Read-only | `GET /memories/search?q=` | Recent memories (`bucket`, `scope`, `limit`) |
| `memory_index` | Read-only | `GET /memories/index` | Lightweight summaries (`query`, `bucket`, `scope`, `tag`, `limit`, `offset`) |
| `memory_fetch` | Read-only | `POST /memories/batch` | Fetch full records by `ids` |
| `memory_history` | Read-only | `GET /memories/<id>/history` | Earlier versions of one memory |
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

Omit `id` to generate a 32-character lowercase hex ID (`201 Created`). Supply an existing `id` to update in place (`200 OK`); the previous version goes to history.

Optional fields:

| Field | Description |
| --- | --- |
| `expires_at` | RFC 3339 time after which the memory is ignored |
| `occurred_at` | When the thing happened, if that differs from when it was written down. Used by time-window queries |
| `authority` | `system`, `verified`, `user` (default), or `inferred`. `system` outranks `verified` and `user` (which are equal), and `inferred` is lowest. A fact from a lower authority never replaces one from a higher authority, the disagreement is reported as a conflict instead |
| `supersedes` | IDs of memories this one replaces outright. This is explicit and applies regardless of authority |

### Search memories

```bash
curl -s "http://127.0.0.1:8790/memories/search?q=ledger+api+port&bucket=team&limit=5" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

| Parameter | Description |
| --- | --- |
| `q` | Search text (empty returns most recent items with `mode: "recent"`) |
| `bucket` | Optional `personal` or `team` filter |
| `scope` | Optional scope filter |
| `limit` | 1..100, default 10 |
| `max_tokens` | Optional budget; results that don't fit are skipped |
| `superseded` | `demote` (default): outdated results stay, marked, behind their replacement. `exclude`: memories replaced in full are dropped unnamed; a result marked `outdated` is left out and listed in `replaces` on its replacement, unless the question asks why, a conflict involves either note, the rest of it holds the kind of value asked for, its replacement is itself marked, or one of its replacements is absent. `include`: outdated results stay in rank order, marked. In `demote` and `exclude`, when a search has a query, a memory replaced in full that would have made the list gives its place to its current replacement, unless that is already there or is dated after the time the question asks about. |
| `abstain` | `signal` (default), `strict`, or `off` |

Which mode to pick: `demote` puts the current memory first. `exclude` returns the least text. `include` keeps older memories in rank order, which is what questions about history need.

The response looks like so:

```json
{
  "query": "ledger api port",
  "mode": "fts5_only",
  "status": "ok",
  "count": 2,
  "estimated_tokens": 61,
  "arms": ["fts", "salience"],
  "results": [
    {"id": "b2...", "title": "Ledger API port moved", "content": "The ledger API port is 9200 now.", "score": 0.98},
    {
      "id": "a1...", "title": "Ledger API port", "content": "The ledger API port is 9100.", "score": 0.41,
      "stale_claims": [{"slot": "ledger api.port", "value": "9100", "current_value": "9200", "superseded_by": "b2..."}]
    }
  ]
}
```

`status` is `ok`, `weak` (results returned, but nothing stored mentions the distinctive terms of the query), `conflict` (see `conflicts` for the disagreeing values and their memory IDs), or `abstain` (nothing returned). `mode` is `hybrid` when embeddings are active and `fts5_only` otherwise. `causal_chain` lists linked memories when the query asks why something happened.

Every returned record increments `access_count`, updates `last_accessed_at`, and appends a `search` row to `access_log`.

### Two-phase recall

Phase 1 scans lightweight summaries without loading full `content`:

```bash
curl -s "http://127.0.0.1:8790/memories/index?bucket=team&scope=backend&tag=ops&limit=20&offset=0" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Query parameters: `q`, `bucket`, `scope`, `tag` (exact tag match), `limit` (default 50, clamped 1..200), and `offset` (default 0). Each item includes `id`, `bucket`, `scope`, `title`, `tags`, `summary` (160-rune preview), `source_harness`, `occurrence_count`, `access_count`, `updated_at`, and `score` when `q` is non-empty.

Phase 2 loads full content for one memory or a batch of up to 100 IDs:

```bash
curl -s http://127.0.0.1:8790/memories/<id> \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

curl -s -X POST http://127.0.0.1:8790/memories/batch \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"ids": ["id1", "id2"]}'
```

### History

```bash
curl -s "http://127.0.0.1:8790/memories/<id>/history?limit=20" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

Returns earlier versions of the memory, newest first, each with a `reason` (an overwrite, a dedup merge, a nightly merge or rewrite, a prune) and `superseded_by` when another memory absorbed it.

### Statement links

```bash
curl -s "http://127.0.0.1:8790/memories/<id>/links" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

curl -s -X DELETE "http://127.0.0.1:8790/memories/<id>/links/<link_id>" \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

The first lists every link the nightly job recorded for a memory, with its `state`: `active` (the statement was replaced), `conflict` (the 2 notes are from the same day or one is undated, so neither replaces the other), `held` (the later note has lower authority), or `rejected`. The second rejects one, which is how you undo a link the LLM got wrong: it stops affecting search at once and stays listed as `rejected`, and the 2 notes are not linked again until one of them changes.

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

Query parameters: `bucket`, `scope`, `since`, and `limit` (default 20, clamped 1..100). Returns `total_memories`, `total_accesses`, `by_bucket`, `by_scope`, `top_accessed`, `top_occurrences`, `recent_accesses`, and `lora_candidates` (the most reinforced memories with full `content`; the name is historical).

### WAL and snapshot sync

```bash
curl -s http://127.0.0.1:8790/sync/status \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

curl -s -o holt-snapshot.db http://127.0.0.1:8790/sync/snapshot \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"

curl -s -X POST http://127.0.0.1:8790/sync/checkpoint \
  -H "Authorization: Bearer $MEMORY_SERVICE_TOKEN"
```

`GET /sync/snapshot` streams a consistent point-in-time copy as `application/vnd.sqlite3` with `X-Holt-Memories-Count` and `X-Holt-Snapshot-Time` headers.

## Running with Ollama (optional)

For vector search, run [Ollama](https://ollama.com/) with an embedding model:

```bash
ollama pull nomic-embed-text
ollama serve
```

Holt connects to `http://127.0.0.1:11434/api/embed` by default. If Ollama is unreachable, writes store a null embedding and queries carry on without the vector signal.

## Deployment

### ensure.sh

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o holt ./cmd/holt
sh ensure.sh          # start if not running or unhealthy
sh ensure.sh restart  # stop and restart
```

### systemd

Build `holt`, install it to `/usr/local/bin/holt`, create `/etc/holt/holt.env` with `MEMORY_SERVICE_TOKEN=...` (mode `600`), and install [`examples/systemd/memory-service.service`](examples/systemd/memory-service.service).

## Tests

```bash
gofmt -l .
go vet ./...
CGO_ENABLED=0 go test ./...
```

The repository includes a small retrieval evaluation under `internal/eval`, with 5 query sets (`fresh` runs on a corpus nothing was tuned on, so it is the one to trust; `field` is mostly about facts that change; `heldout` shares its corpus with `dev`). The report covers `dev`, `heldout`, and `fresh`; set `HOLT_EVAL_SETS=field` to add `field`. To print it:

```bash
CGO_ENABLED=0 go test -v -run TestEvalReport ./internal/eval
```

Two more tests need `HOLT_EVAL_LLM=1` and an LLM key (`HOLT_LLM_API_KEY` or `HOLT_LLM_API_KEY_FILE`), and both call a model unless its replies are cached. `TestDistillEval` scores search after a nightly pass, then searches each store again with `superseded=exclude` and counts what that left out; `HOLT_EVAL_SUPERSEDED=exclude` (or `include`) runs its scored searches in that mode. `TestReaderEval` (also set `HOLT_EVAL_READER=1`) renders the `memory_search` output for each question under each of the three modes, plus two controls: `exclude` without the `replaces` trail, and `include` with every staleness mark stripped (replacements are still listed next to the notes they replace in that control). A model answers each question whose output differs between these arms, and a second call grades the answer, overall and by question class. It takes `HOLT_EVAL_READER_MODELS` (a comma list) and `HOLT_EVAL_JUDGE_MODEL`. Set `HOLT_EVAL_LLM_CACHE` to a directory to reuse replies between runs.

```bash
CGO_ENABLED=0 HOLT_EVAL_LLM=1 HOLT_EVAL_READER=1 HOLT_EVAL_LLM_CACHE=/tmp/holt-eval \
  go test -count=1 -timeout 0 -v -run '^TestReaderEval$' ./internal/eval
```

## Architecture

```
cmd/holt/main.go      Subcommands (serve, mcp, distill, version), flags, graceful shutdown
internal/
  api/                net/http router, bearer auth, JSON and snapshot handlers, webhooks
  mcp/                JSON-RPC 2.0 MCP stdio server
  store/              SQLite store: writes, dedup, history, facts, links, ranking, analytics
  extract/            Text rules for facts, entities, links, time windows, and query terms
  fusion/             Reciprocal rank fusion
  distill/            Nightly merge, LLM consolidation, enrichment, decay, and pruning
  embed/              Ollama embedding client with timeout and fallback
  vector/             Cosine similarity
  sync/               WAL status, checkpoint, and snapshots
  eval/               Retrieval evaluation harness and fixtures
examples/             systemd unit and a webhook-to-chat bridge
```

## Brand Assets

Holt brand assets live in [`brand/`](brand/) and follow the [Holt Brand Guide](brand/BRAND_GUIDE.md).

| Asset | Preview | File |
| --- | --- | --- |
| Full logo (512x512) | <img src="brand/logo.svg" alt="Holt full logo" width="96"/> | [`brand/logo.svg`](brand/logo.svg) |
| Logo mark (256x256) | <img src="brand/logo-mark.svg" alt="Holt logo mark" width="64"/> | [`brand/logo-mark.svg`](brand/logo-mark.svg) |
| README banner (1200x400) | Shown at top of this page | [`brand/banner.svg`](brand/banner.svg) |

## License

Holt is published under the [MIT License](LICENSE). You can use, copy, modify, self-host, distribute, and embed it in personal or commercial software. No Contributor License Agreement is required for contributions.

---

<p align="center">
  <sub>Built by <a href="https://github.com/0ttr-hq">0ttr</a></sub>
</p>
