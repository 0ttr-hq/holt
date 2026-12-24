# Holt Positioning and Messaging

This document defines how 0ttr positions Holt against existing agent memory tools. All copy follows the [Holt Brand Guide](BRAND_GUIDE.md): result first, short sentences, the Oxford comma, and concrete technical detail.

## Core Positioning

**Your data never leaves. Your model gets smarter.**

Holt is an open-source, single-binary memory engine for AI agents, built by 0ttr. It stores agent memories in a local pure-Go SQLite database, serves hybrid FTS5 and vector search over HTTP and MCP, distills entries nightly, and compiles recurring knowledge into LoRA adapters. You keep every memory in a file you control, and you can deploy trained adapters to local inference servers or hosted open-model providers.

## Tagline Options

### README hero

1. Your data never leaves. Your model gets smarter.
2. Single static Go binary for local-first AI agent memory, MCP recall, and nightly LoRA consolidation.

### GitHub description

3. Local-first memory engine for AI agents: single Go binary, SQLite FTS5 + Ollama hybrid search, built-in MCP server, and nightly LoRA consolidation.
4. Single static Go binary for shared AI agent memory with SQLite FTS5, optional Ollama vectors, MCP stdio, and nightly distillation.

### Social card

5. Your data never leaves. Your model gets smarter. Local-first agent memory in one Go binary.
6. One SQLite file. One static Go binary. Shared memory for AI agents over HTTP and MCP.

### HN and developer launch

7. Holt: a single-binary Go memory engine for AI agents with SQLite FTS5, built-in MCP, and nightly LoRA training.
8. Local-first memory for AI agents in one Go binary (SQLite WAL, hybrid search, MCP stdio, and nightly distillation).

## Elevator Pitches

### 1-sentence

Holt is a single static Go binary by 0ttr that gives AI agents local SQLite memory, hybrid FTS5 and vector search over HTTP and MCP, nightly distillation, and a LoRA consolidation pipeline.

### 2-sentence

Your data never leaves, and your model gets smarter. Holt packs pure-Go SQLite storage, hybrid FTS5 and optional Ollama vector search, a built-in MCP server, nightly distillation, and QLoRA training into an MIT-licensed memory engine that runs without external databases or cloud lock-in.

### 3-sentence

AI agents forget context across sessions, and most memory stacks force you into cloud APIs, external vector databases, or heavyweight Python runtimes. Holt solves this with a single static Go binary backed by pure-Go SQLite, serving 50/50 FTS5 and vector search with automatic FTS5-only fallback over HTTP and a built-in MCP stdio server. Nightly `holt distill` keeps the store clean, and the standalone `lora/` suite turns your most accessed memories into LoRA adapters you can deploy locally or to hosted open-model servers.

## Key Differentiators

### Single static Go binary with zero CGo dependencies

Holt compiles with `CGO_ENABLED=0` using `modernc.org/sqlite` and the Go standard library. You deploy one executable and one SQLite file in WAL mode, protected by constant-time bearer authentication on every endpoint except `GET /healthz`. Built-in snapshot endpoints (`GET /sync/status`, `GET /sync/snapshot`, and `POST /sync/checkpoint`) let you back up or sync state without external database tooling.

### Hybrid FTS5 and vector search with zero-dependency fallback

Queries blend SQLite FTS5 BM25 ranking with optional Ollama cosine-similarity vector search at a 50/50 weight. When Ollama is unreachable or disabled, Holt automatically falls back to FTS5-only search and writes null embeddings instead of failing requests. Memories stay organized across `personal` and `team` buckets with optional `scope` filtering.

### Built-in MCP server and two-phase recall

Run `holt mcp` to expose a pure-Go JSON-RPC 2.0 stdio MCP server with five tools: `memory_search`, `memory_list`, `memory_index`, `memory_fetch`, and write-gated `memory_add`. Two-phase recall (`GET /memories/index` followed by `GET /memories/<id>` or `POST /memories/batch`) lets agents scan compact summaries before fetching full memory bodies, keeping context windows lean.

### Passive deduplication, nightly distillation, and event webhooks

On write, inline passive deduplication detects entries with cosine similarity above `0.92`, merges into the existing memory, and increments `occurrence_count`. Nightly `holt distill` merges near-duplicates, compresses verbose entries with an Ollama LLM (default `qwen3.5:9b`), resolves contradictions, decays stale scores, and prunes low-relevance entries. Passing `--webhook-url` emits asynchronous JSON events for `create`, `update`, and `delete`.

### Access analytics and nightly LoRA consolidation

Every search and fetch increments `access_count`, updates `last_accessed_at`, and appends to `access_log`, exposed via `GET /analytics`. The standalone `lora/` suite extracts high-signal memories weighted by access and occurrence counts, runs 4-bit NF4 QLoRA fine-tuning, exports quantized GGUF models with `llama.cpp`, and deploys to `magnitude`, `ollama`, `llamacpp`, or OpenAI-compatible inference servers, including hosted open-model providers such as Together or Fireworks.

## Competitive Positioning

Holt focuses on architectural simplicity and local data ownership. Compare Holt to common alternatives by deployment model, storage dependencies, protocol support, and consolidation capabilities.

### Comparison Matrix

| Dimension | Holt | Mem0 | Zep | Letta (MemGPT) | chromem-go |
| --- | --- | --- | --- | --- | --- |
| **Deployment** | Single static Go binary (`CGO_ENABLED=0`) | Cloud SaaS by default; self-hosted needs multiple services | Server with external services (or Zep Cloud) | Full Python agent runtime and server | Embedded Go library (no server) |
| **Storage** | Pure-Go SQLite file (`modernc.org/sqlite`, WAL mode) | Hosted API or self-hosted external vector store | External services (such as Postgres and vector storage) | Database backend managed by Python runtime | In-process Go structs with optional file persistence |
| **Full-text + vector hybrid** | Built-in 50/50 SQLite FTS5 BM25 + optional Ollama vectors; automatic FTS5-only fallback | Vector-first; depends on external vector store and embeddings | Hybrid search via external service stack | Managed via agent memory blocks and external stores | Vector similarity only (no FTS5 full-text search) |
| **Built-in MCP server** | Built-in `holt mcp` JSON-RPC 2.0 stdio server (5 tools) | External integration or hosted tooling | External integration | Agent runtime tooling (not a standalone memory stdio bridge) | None |
| **Nightly distillation / LoRA pipeline** | Built-in `holt distill` + standalone `lora/` QLoRA, GGUF export, and deployment suite | Memory extraction API; no LoRA pipeline | Session summarization and extraction; no LoRA pipeline | Agent-driven memory edits; no LoRA pipeline | None |
| **Data locality** | Local-first by default; single SQLite file with WAL snapshot sync | Cloud-hosted by default; self-hosting adds external infra | Cloud or self-hosted multi-service stack | Local or self-hosted Python stack | Fully in-process inside your Go binary |
| **License** | MIT | Apache-2.0 (OSS) / Proprietary SaaS | Apache-2.0 (OSS) / Proprietary Cloud | Apache-2.0 | MIT |

### Mem0

Mem0 targets teams that want a hosted memory API out of the box, which makes it convenient if you are comfortable sending agent memories to a managed SaaS provider. Self-hosting Mem0 removes the cloud API dependency, but it still requires provisioning a separate vector store and supporting infrastructure. Holt takes the opposite architectural path: it runs locally by default as one static Go binary backed by a single SQLite file, with no cloud lock-in, built-in FTS5 fallback, native MCP stdio support, and an included nightly LoRA pipeline.

### Zep

Zep is built as a heavier memory service architecture that relies on external storage services, such as Postgres and vector backends, or its proprietary cloud offering. That design fits if you already run managed multi-service infrastructure and want Zep's hosted or external-service workflow. Holt avoids external database dependencies altogether by embedding pure-Go SQLite in WAL mode, adding native `holt mcp` access, two-phase recall, and nightly distillation plus LoRA consolidation in one MIT-licensed repository.

### Letta (MemGPT)

Letta (formerly MemGPT) is a full Python agent framework and stateful runtime rather than a lightweight memory-only service. It is a strong fit when you want to build your entire agent loop inside Letta's runtime and memory-editing architecture. Holt stays strictly focused on the memory layer: you drop a single static Go binary behind any existing agent harness, editor, or CLI tool over HTTP or MCP, without adopting a new Python framework or rewriting your orchestration code.

### chromem-go

chromem-go is an embedded Go vector database library designed to run directly inside a Go application with zero external servers. If you are writing a Go program that only needs in-process vector similarity search, chromem-go is a minimal library choice. Holt is a complete memory daemon and CLI: it adds SQLite FTS5 hybrid search with fallback, an authenticated HTTP API, two-phase recall, a built-in MCP server, two-bucket isolation, passive deduplication, webhooks, nightly distillation, access analytics, and a LoRA consolidation suite.

## When to Choose Holt

- You want your agent memories stored locally in a single SQLite file that never leaves your host unless you sync a snapshot.
- You run multiple AI agents, editors, or harnesses and need shared memory over HTTP and MCP with `personal` and `team` bucket isolation.
- You want hybrid keyword and semantic search that degrades cleanly to FTS5-only when Ollama is offline or omitted.
- You want built-in passive deduplication, nightly LLM distillation (`holt distill`), and a repeatable `lora/` pipeline to train adapters for local or hosted open models.
- You prefer deploying a single `CGO_ENABLED=0` static binary over maintaining Python environments, vector databases, and sidecar services.

## When Not to Choose Holt

- You want a fully managed, multi-tenant cloud SaaS with zero self-hosting operations (evaluate Mem0 Cloud or Zep Cloud).
- You want an all-in-one Python agent orchestration framework that owns the full agent execution loop (evaluate Letta).
- You only need an embedded in-process Go vector library without an HTTP server, MCP bridge, or persistence daemon (evaluate chromem-go).
- You need horizontally sharded, multi-node distributed vector search at cluster scale rather than single-file SQLite WAL storage.
- You want an architecture built around external Postgres or dedicated graph databases rather than embedded SQLite.
