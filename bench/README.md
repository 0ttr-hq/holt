# Holt Offline Benchmark Harness

This directory contains a self-contained, offline, zero-cost Go benchmark suite for `holt`. It builds a static `holt` binary and measures binary size, cold-start latency, zero-LLM write throughput, hybrid and FTS5-only retrieval latency, peak resident memory (RSS), and SQLite database size across configurable corpus scales.

No external API keys, remote servers, or local LLM/Ollama processes are required. The only network traffic is loopback HTTP (`127.0.0.1`) to check `/healthz` during the server cold-start measurement.

## Quick Start

Run the full default suite (1,000, 10,000, and 100,000 records) from the repository root:

```bash
CGO_ENABLED=0 go run ./bench --json-out bench-results.json --md-out bench-results.md
```

Or run the Makefile target:

```bash
make bench
```

Write hardware-labeled JSON directly to stdout:

```bash
CGO_ENABLED=0 go run ./bench --json-out -
```

Run a fast smoke check across a smaller scale:

```bash
CGO_ENABLED=0 go run ./bench --scales 1000 --queries 50 --write-ops 200 --cold-start-runs 5
```

## CLI Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--scales` | `1000,10000,100000` | Comma-separated corpus sizes to benchmark in isolated worker subprocesses. |
| `--queries` | `200` | Number of measured search queries per retrieval mode (hybrid and FTS5-only) at each scale. |
| `--warmup` | `10` | Number of discarded warmup iterations before timed search and write phases. |
| `--write-ops` | `1000` | Number of measured `store.UpsertMemory` writes per scale with `embedder = nil`. |
| `--cold-start-runs` | `10` | Number of measured cold-start runs for both CLI and HTTP server (after 1 discarded warmup run). |
| `--dim` | `768` | Embedding dimensionality for the deterministic offline embedder (matches `nomic-embed-text`). |
| `--seed` | `42` | Deterministic PRNG seed for corpus generation, embeddings, writes, and queries. |
| `--json-out` | `""` | File path for hardware-labeled JSON output (use `-` to write JSON to stdout). |
| `--md-out` | `""` | File path for Markdown table output (use `-` to write Markdown to stdout). |
| `--quiet` | `false` | Suppress printing the Markdown report to stdout. |

## What Is Measured

1. **Static Binary Size**: Builds `./cmd/holt` with `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"` (matching `Makefile` `smoke`) into a temporary directory and records its exact byte size and MiB size.
2. **Cold-Start Latency**:
   - **CLI**: Spawns `holt version` and measures process start to exit across `--cold-start-runs` runs after 1 discarded warmup run.
   - **Server**: Spawns `holt serve --host 127.0.0.1 --port <ephemeral> --db <tmp.db> --ollama-url "" --token bench-token` and polls `http://127.0.0.1:<ephemeral>/healthz` until HTTP 200 across `--cold-start-runs` runs after 1 discarded warmup run.
   - Reports p50, p95, p99, min, mean, and max in milliseconds.
3. **Isolated Scale Benchmarks (1,000, 10,000, and 100,000 records)**:
   - Each scale runs in a fresh worker subprocess (`--worker --scale N`) so peak RSS, Go heap state, and SQLite page caches never bleed across scales.
   - **Seeding**: Initializes the database with `store.Open(dbPath, nil)` so Holt creates its real schema, indexes, pragmas, and FTS5 virtual table, then bulk-inserts `N` realistic records into `memories` and `memories_fts` with deterministic 768-dim unit-normalized embeddings and verifies both row counts equal `N`.
   - **Zero-LLM Write Throughput**: Copies the checkpointed database to a separate temporary file, opens it with `store.Open(writeDB, nil)` and `SetDedupThreshold(0)`, runs warmup writes, invokes `runtime.GC()`, and measures `--write-ops` sequential `UpsertMemory` calls (writes/sec plus p50/p95/p99 latency in ms).
   - **FTS5-Only Retrieval**: Opens the untouched `N`-record database with `embedder = nil`, runs `--warmup` discarded queries, invokes `runtime.GC()`, and times `--queries` deterministic `store.Search` calls (`Bucket: "team", Limit: 10, NoTrack: true`), asserting `Mode == "fts5_only"` and `Count > 0`.
   - **Hybrid FTS5 + Vector Retrieval**: Opens the untouched `N`-record database with a deterministic offline 768-dim `embed.Embedder`, warms the in-memory `vecCache` with `--warmup` discarded queries, invokes `runtime.GC()`, and times `--queries` deterministic `store.Search` calls, asserting `Mode == "hybrid"` and `Count > 0`.
   - **Peak RSS and DB Size**: Captures worker process peak RSS via `syscall.Getrusage(RUSAGE_SELF)` (KiB on Linux cross-checked with `/proc/self/status` `VmHWM`, bytes on macOS) and measures on-disk SQLite size after WAL truncation checkpoint.

## Reproducibility Notes

- All random choices (corpus records, vectors, write payloads, and search queries) derive from `--seed` using `math/rand/v2` PCG and FNV-1a/SplitMix64 hashing.
- Run on an idle machine with consistent power/CPU governor settings to keep p50/p95/p99 and write throughput variance under 10% across back-to-back runs.
- Output metadata records OS, architecture, CPU model, core count, total RAM, Go version, Holt version, short git commit, and UTC timestamp. Hostnames, usernames, and local filesystem paths are never collected or emitted.

## Running Harness Tests

```bash
CGO_ENABLED=0 go test -v ./bench/...
```
