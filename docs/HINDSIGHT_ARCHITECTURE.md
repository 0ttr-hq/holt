# Holt v2 Architecture: Learnings from Hindsight

Status: Proposed technical plan (ticket #17)
Date: 2026-12-24
Sources reviewed: `hindsightai/hindsight` (MIT, 76K stars, Python/Postgres), `arXiv:2512.12818` ("Hindsight is 20/20: Building Agent Memory that Retains, Recalls, and Reflects", 2025-12-14), and `https://hindsight.ai/oss/`.

## Executive Summary

Hindsight proves that structured memory, multi-strategy retrieval fused by rank, and evidence-grounded consolidation dramatically outperform flat vector-RAG on long-horizon benchmarks (LongMemEval-S: 94.6%, LoCoMo: 92.0%, BEAM 10M: 64.1%). Its stack, however, requires Python and PostgreSQL with `pgvector` (or embedded `pg0`), Oracle AI Database for enterprise, and cloud LLM calls by default.

Holt should **not** depend on Hindsight or adopt Postgres. Holt's core value is a single pure-Go binary backed by local SQLite (`modernc.org/sqlite`), WAL snapshot sync, zero-cost local inference on Ollama, and nightly LoRA consolidation from `access_log`. Instead, Holt v2 should adopt Hindsight's strongest architectural ideas natively inside SQLite.

## Baseline: What Holt v1 Already Has

From `internal/store/sqlite.go` (SchemaVersion 2), `internal/store/search.go`, and `internal/distill/distill.go`:

- Single pure-Go SQLite database (`modernc.org/sqlite`), WAL mode, `memories` table with `bucket` (`personal` / `team`), `scope`, `title`, `content`, `tags_json`, `source_harness`, `embedding_json`, `occurrence_count`, `access_count`, and timestamps.
- FTS5 virtual table `memories_fts` (`memory_id`, `title`, `content`, `tags`, `scope`) already providing BM25 keyword retrieval.
- In-memory cosine vector cache over `embedding_json` with passive write-time deduplication (`DefaultDedupThreshold = 0.92`).
- Two-phase recall (`GET /memories/index` then batch fetch), cutting prompt tokens before full reads.
- `access_log` recording searches, queries, callers, and timestamps to drive LoRA training data in `lora/`.
- Nightly `holt distill` running against local Ollama (`qwen3.5:9b` + `nomic-embed-text`): near-dup merges, topic merges, contradiction resolution (newer wins, older dropped), verbose rewrites, cross-cutting insights, staleness decay, and low-relevance pruning.

## Evaluation of Hindsight's Key Features

| Hindsight Feature | Adopt in Holt v2? | SQLite Strategy |
| --- | --- | --- |
| 4-way parallel retrieval (semantic, BM25, graph, temporal) | Yes | Run 4 SQLite/in-memory arms in goroutines; fuse with Reciprocal Rank Fusion (RRF) |
| RRF rank fusion instead of weighted score sum | Yes (Phase 1) | Pure Go, ~30 lines in `internal/store/search.go`; eliminates score-scale drift |
| Token-budget-aware recall | Yes (Phase 1) | Add `max_tokens` param alongside `limit`; greedy pack by RRF rank using rune/4 estimate |
| Temporal ranges (`occurred_start`, `occurred_end`) | Yes (Phase 2) | Two nullable RFC3339 columns + index + lightweight Go date parser |
| Entity graph linking (multi-hop) | Yes (Phase 2) | `entities` and `memory_entities` join table; 1-2 hop SQL expansion |
| Typed memory (`world`, `experience`, `observation`, `page`) | Yes (Phase 3) | Add `kind` column on `memories` (default `fact`) and preserve provenance links |
| Observation consolidation with evidence chains | Yes (Phase 3) | Add `memory_evidence` join table; replace destructive `holt distill` drops with `superseded_by` history |
| Decision models (small fast classifier) | Partial | Use existing local `qwen3.5:9b` (`think: false`) or tiny Go heuristics before calling larger LLMs |
| Pages (living wiki documents + filesystem mount) | Later (Phase 4) | `kind = 'page'` rows generated from observations, never from other pages; optional markdown export |
| Cross-encoder reranking | Optional (Phase 4) | Keep optional behind an interface (local Ollama/ONNX sidecar); never require a Python runtime |
| Opinion network / disposition sliders (`reflect`) | No for core | Keep `recall` strictly objective; let the calling agent apply persona and directives |

## Answers to Ticket Questions

### 1. Which Hindsight features can we adopt without Postgres?

Every core Hindsight retrieval and consolidation pattern maps cleanly to SQLite:

- **BM25**: Already exists in Holt via SQLite FTS5 (`memories_fts`).
- **Semantic vector search**: Already exists via Holt's in-memory `vecCache` cosine scan. For single-user and small-team banks (up to ~100K memories), an in-memory Go dot-product scan takes single-digit milliseconds without `pgvector` or CGO extensions.
- **Entity graph**: Standard relational join tables (`entities`, `memory_entities`) indexed on both foreign keys. Two-hop traversal takes one indexed self-join in SQLite.
- **Temporal filtering**: Two indexed ISO-8601 columns (`occurred_start`, `occurred_end`) plus a deterministic query parser for relative windows (`yesterday`, `last week`, `last spring`, `in 2026`, `YYYY-MM`).
- **RRF fusion and token-budget packing**: Pure Go, zero storage changes.
- **Observations and evidence chains**: One join table (`memory_evidence`) plus soft-superseding (`superseded_by` column) instead of hard deletes.
- **Pages**: A `kind = 'page'` memory row plus a `holt export --pages <dir>` command that writes plain markdown files so agents can `grep` them.

The only Hindsight features that are awkward in pure-Go SQLite are bundled Python cross-encoders and Oracle/Citus enterprise clustering, neither of which Holt needs.

### 2. Can we add BM25 + entity graph to SQLite with FTS5 and a join table?

Yes. Proposed additive DDL for SchemaVersion 3 and 4 (keeping `modernc.org/sqlite`, zero CGO):

```sql
-- SchemaVersion 3: temporal ranges, typed memories, non-destructive history
ALTER TABLE memories ADD COLUMN kind TEXT NOT NULL DEFAULT 'fact'
  CHECK (kind IN ('fact', 'experience', 'observation', 'page', 'insight'));
ALTER TABLE memories ADD COLUMN occurred_start TEXT;
ALTER TABLE memories ADD COLUMN occurred_end TEXT;
ALTER TABLE memories ADD COLUMN superseded_by TEXT REFERENCES memories(id) ON DELETE SET NULL;
ALTER TABLE memories ADD COLUMN confidence REAL NOT NULL DEFAULT 1.0;

CREATE INDEX IF NOT EXISTS idx_memories_kind ON memories(kind);
CREATE INDEX IF NOT EXISTS idx_memories_occurred ON memories(occurred_start, occurred_end);
CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(bucket, scope, superseded_by);

-- SchemaVersion 4: entity graph + evidence chains
CREATE TABLE IF NOT EXISTS entities (
  id TEXT PRIMARY KEY,
  bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
  canonical_name TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'unknown',
  created_at TEXT NOT NULL,
  UNIQUE(bucket, canonical_name)
);

CREATE TABLE IF NOT EXISTS memory_entities (
  memory_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
  entity_id TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
  role TEXT NOT NULL DEFAULT 'mention',
  PRIMARY KEY (memory_id, entity_id)
);
CREATE INDEX IF NOT EXISTS idx_memory_entities_entity ON memory_entities(entity_id);

CREATE TABLE IF NOT EXISTS memory_evidence (
  target_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
  source_id TEXT NOT NULL REFERENCES memories(id) ON DELETE CASCADE,
  relation TEXT NOT NULL CHECK (relation IN ('supports', 'contradicts', 'merged_from', 'derived_from')),
  created_at TEXT NOT NULL,
  PRIMARY KEY (target_id, source_id, relation)
);
CREATE INDEX IF NOT EXISTS idx_memory_evidence_source ON memory_evidence(source_id);
```

Notes:
- Entities can be extracted incrementally during `holt distill` (zero write-path latency) or via lightweight regex/dictionary extraction on `POST /memories` for known identifiers (repo names, URLs, hostnames, capitalized proper nouns).
- A 2-hop graph arm seeds from the top K entities matched by FTS/vector hits or query tokens, then walks `memory_entities -> entities -> memory_entities` within the same `bucket`.
- `memories_fts` stays unchanged in SchemaVersion 3, avoiding an expensive FTS rebuild on existing databases.

### 3. Is Hindsight's observation model better than flat compress-and-merge `holt distill`?

Yes, for long-horizon reliability. Today, `internal/distill/distill.go` performs three destructive mutations:

1. Topic merges delete merged rows after rewriting one row.
2. Contradiction resolution keeps the newer memory and drops the older one.
3. Verbose rewrites overwrite `content` in place.

That keeps the database small, but loses provenance, cannot explain *why* a belief changed, and risks irreversible information loss if the local 9B model misjudges a contradiction.

Hindsight's observation model fixes all three problems:

- **Raw facts stay immutable** (or are soft-retired with `superseded_by` rather than deleted during `distill`).
- **Observations** (`kind = 'observation'`) are synthesized from groups of related facts and carry `memory_evidence` rows (`supports`, `contradicts`, `derived_from`) with proof count (`COUNT(*)`) computed cleanly in SQL.
- **Freshness tracking**: When new `fact` rows share an entity with an existing `observation` whose `updated_at` is older than the new fact, recall flags the observation as `stale: true` and includes the newer raw facts.
- **Safer contradictions**: Instead of dropping the older memory, `distill` links both to the observation with `contradicts`, marks the older fact `superseded_by = new_id`, and excludes superseded rows from default recall while keeping them auditable and reversible.

We can still run hard pruning strictly on expired TTL rows or unaccessed noise below `PruneThreshold` after a retention window.

### 4. Could Holt use Hindsight as a backend or dependency instead of competing?

No. Using Hindsight as a backend would violate Holt's core constraints:

- **Runtime footprint**: Hindsight requires Python plus Postgres (`pgvector`/`pg0`). Holt compiles to a single static Go binary (`CGO_ENABLED=0`) that runs identically on Linux servers, laptops, and embedded sidecars.
- **Replication model**: Holt syncs snapshots across machines using SQLite WAL replication. Postgres breaks local-first single-file portability.
- **Weight-level learning**: Hindsight operates strictly at the database and prompt layer. Holt pairs the memory store with `access_log` analytics and nightly LoRA training (`lora/`) to internalize frequently used knowledge into local model weights.

If users migrate from Hindsight later, a small optional importer (`holt import --from-hindsight <url>`) is far better than taking a runtime dependency.

### 5. What is Holt's differentiation if we adopt Hindsight's patterns?

1. **Single static Go binary, zero Postgres**: Drop-in local-first memory with SQLite FTS5 + in-memory cosine + entity graph in one file.
2. **Weight-level learning (LoRA)**: `access_log` feeds nightly LoRA adapters on local GPUs so models internalize recurring patterns, not just retrieve text.
3. **$0 local-first consolidation**: `holt distill` runs nightly on consumer hardware (RTX 2080 Ti with `qwen3.5:9b` and `nomic-embed-text`), with no mandatory cloud LLM calls.
4. **Portable WAL snapshot sync**: Every agent harness can keep a fast local replica of the SQLite database.
5. **Two-phase recall + token budgeting**: Lightweight `/memories/index` plus token-budgeted `/memories/search` minimize context bloat.

## Phased Implementation Plan

### Phase 1: Retrieval Quality (Low Risk, No Schema Change)

- Replace linear weighted score blending in `internal/store/search.go` with Reciprocal Rank Fusion (`1 / (k + rank)`, `k = 60`).
- Add optional `max_tokens` parameter to `GET /memories/search` and the MCP search tool; pack highest-RRF items until the token budget is filled (using `len(text)/4` heuristic, always returning at least 1 hit if available).
- Keep existing `limit`, `fts_score`, and `vector_score` fields for backwards compatibility; add `rrf_score` and `estimated_tokens`.

### Phase 2: Temporal and Entity Graph Arms (SchemaVersion 3 and 4)

- Add `kind`, `occurred_start`, `occurred_end`, `superseded_by`, and `confidence` to `memories`.
- Add `entities`, `memory_entities`, and `memory_evidence` tables.
- Add a deterministic Go temporal parser for common relative expressions and ISO dates in queries.
- Run the 4 retrieval arms (semantic, BM25, 1-2 hop entity graph, temporal window) concurrently via goroutines with RRF fusion.
- Backfill entities for existing memories during `holt distill` using `qwen3.5:9b`.

### Phase 3: Non-Destructive Observation Distillation

- Update `internal/distill/distill.go` so contradiction handling writes `superseded_by` and `memory_evidence` instead of hard-deleting older rows.
- Emit `kind = 'observation'` rows during topic consolidation with `supports` / `derived_from` evidence links.
- Add `stale` detection on recall when raw facts newer than an observation share its entities.
- Expose `include_superseded=true` on search and list endpoints for auditability.
- Feed confirmed observation evidence counts into `lora/extract_memories.py` as training weight signals.

### Phase 4: Living Pages and Optional Reranking

- Add a `holt distill --pages` pass that compiles scoped `observation` rows into `kind = 'page'` markdown docs (never reading other pages as sources, preventing self-citation loops).
- Add `holt export --pages <dir>` to write plain markdown files to disk for standard `grep` and editor workflows.
- Define a Go `Reranker` interface with a default no-op implementation and an optional local HTTP adapter for teams that want cross-encoder reranking.

## Success Metrics

- Benchmark Holt v1 vs Holt v2 on a small reproducible LongMemEval-style eval suite (multi-hop entity, temporal window, contradiction update, and exact-identifier queries).
- Verify 4-way RRF recall latency stays under 50ms p95 at 10K memories on local SQLite.
- Verify zero silent data loss across nightly `holt distill` runs (all merges and contradictions traceable through `memory_evidence` and `superseded_by`).
- Keep `CGO_ENABLED=0` static binary builds and all existing API/MCP contracts intact.
