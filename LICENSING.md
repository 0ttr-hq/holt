# Holt Licensing

The entire `0ttr-hq/holt` repository is currently published under the [MIT License](LICENSE). You can use, copy, modify, self-host, distribute, and embed everything in this repository in personal or commercial software under MIT terms today.

Holt defaults to open source. This document maps every top-level directory in the repository, defines the planned open-core boundary for future commercial features, and explains what self-hosters, contributors, and commercial teams can expect as Holt grows.

For the full strategy rationale and industry comparison, see [docs/OPEN_CORE.md](docs/OPEN_CORE.md).

## Repository License Map

Every file currently in this repository is licensed under [MIT](LICENSE). The table below shows both the current license and the planned long-term licensing tier for each top-level area.

| Path | Current License | Planned Long-Term Tier | Contents |
| --- | --- | --- | --- |
| `cmd/` | MIT | MIT (permanent) | CLI entrypoints (`serve`, `mcp`, `distill`, `version`), configuration flags, and graceful shutdown (`cmd/holt/`). |
| `internal/` | MIT | MIT (permanent) | Core Go memory engine: HTTP API, constant-time bearer auth, webhooks, pure-Go SQLite FTS5 and Ollama vector hybrid search, two-phase recall, passive dedup, `holt distill` consolidation, analytics telemetry, and WAL/snapshot sync. |
| `examples/` | MIT | MIT (permanent) | Reference integrations and deployment units, including the Fluxer webhook bridge (`examples/webhook-bridge/`) and `systemd` service unit (`examples/systemd/`). |
| `brand/` | MIT | MIT (with brand usage norms) | Holt logos (`logo.svg`, `logo-mark.svg`), README banner (`banner.svg`), and the [Holt Brand Guide](brand/BRAND_GUIDE.md). |
| `lora/` | MIT | MIT for the existing standalone baseline; future multi-tenant/managed extensions are FSL-1.1-MIT candidates | Standalone nightly QLoRA memory extraction, training, GGUF export, deployment, cron wrapper, and tests. |
| `docs/` | MIT | MIT (permanent) | Architecture, licensing, and open-core strategy documentation. |
| Root build and ops files (`go.mod`, `go.sum`, `ensure.sh`, `README.md`, `LICENSE`) | MIT | MIT (permanent) | Go module manifest, dependency checksums, idempotent watchdog script, and repository documentation. |

### Notes on `lora/` and `brand/`

- **Existing `lora/` files stay MIT:** All scripts already published under `lora/` remain under the MIT License. MIT permissions granted on published commits are irrevocable. Any future commercial or source-available LoRA features will be introduced cleanly in new modules or at an intentional, announced version boundary with legal sign-off, never silently mid-commit.
- **Brand usage:** The SVG assets and guidelines in `brand/` are published in this repository under MIT. When distributing forks or hosted services built on Holt, follow [brand/BRAND_GUIDE.md](brand/BRAND_GUIDE.md) and do not use Holt or 0ttr marks in a way that implies official 0ttr endorsement.

## Planned Open-Core Boundary

Holt's core memory engine is permanently open source. Future commercial work by 0ttr is divided into three clear tiers so users and contributors know where the line sits before building on Holt.

### 1. MIT (stays permanently open)

These components remain under the MIT License permanently:

- Core Go memory engine (`cmd/`, `internal/`), compiled as a single static binary with `CGO_ENABLED=0`
- HTTP API and constant-time bearer token authentication
- Built-in MCP JSON-RPC 2.0 stdio server (`holt mcp`)
- Pure-Go SQLite FTS5 and Ollama vector hybrid search
- Two-phase recall (`/memories/index`, `/memories/<id>`, `/memories/batch`)
- Inline passive deduplication and access analytics endpoints (`/analytics`)
- `holt distill` nightly consolidation CLI (near-duplicate merge, LLM distillation, decay, and pruning)
- SQLite WAL and snapshot sync endpoints (`/sync/status`, `/sync/snapshot`, `/sync/checkpoint`) and open WAL replication primitives
- Event webhooks, the webhook bridge, and all reference integrations in `examples/`

### 2. Source-available / commercial candidate (`FSL-1.1-MIT`)

For future commercial tooling where source visibility helps developers audit, debug, and self-host internally without enabling drop-in hosted competitors, 0ttr recommends the [Functional Source License 1.1 with MIT future conversion (FSL-1.1-MIT)](https://fsl.software/) over BSL-1.1. FSL-1.1-MIT has a single, plain commercial non-compete rule, permits internal production use and modification, and automatically converts every version to MIT two years after release.

Candidate features for future FSL-1.1-MIT packages (not yet in this repository):

- Multi-tenant and managed automated LoRA consolidation pipelines
- Production access-analytics-to-training schedulers and adaptive training triggers
- Commercial hosted deployment and fleet management tooling

### 3. Private / commercial

Hosted infrastructure and enterprise governance features remain proprietary to 0ttr's commercial offerings:

- Managed cloud hosting control plane (hosted Holt instances and managed sync)
- Enterprise identity and governance: SSO (SAML/OIDC), RBAC, and audit logs
- Usage metering, billing, and multi-tenant provisioning
- Enterprise SLAs and dedicated support
- Turnkey fine-tuning GPU compute orchestration and managed model serving

## Guidance by Audience

### Self-hosters

You can compile and run Holt, its MCP server, `holt distill`, the webhook bridge, and the standalone `lora/` pipeline on your own machines or cloud infrastructure for personal or internal company use at no cost under MIT. Self-hosting the core engine will remain free and MIT licensed permanently.

### Contributors

All contributions to `0ttr-hq/holt` are submitted and accepted under the [MIT License](LICENSE). Holt does not require a Contributor License Agreement (CLA) for MIT contributions. If 0ttr introduces separate FSL-1.1-MIT modules in the future, those modules will be clearly separated by directory or repository with explicit license files before accepting external contributions.

### Commercial teams

You can run Holt in production, embed the Holt binary or Go packages inside commercial products, build custom connectors, and offer services on top of Holt today under MIT terms. You only need to preserve the copyright and permission notice from [LICENSE](LICENSE).

You do not need a commercial license to use anything in this repository. Future paid plans from 0ttr are designed for teams that prefer managed hosting, hosted multi-device sync, turnkey GPU LoRA fine-tuning, SSO/RBAC, audit logs, and SLAs over operating that infrastructure in house.

## Third-Party Dependencies

- **Go engine:** Holt compiles against the Go standard library and `modernc.org/sqlite` (BSD-3-Clause) along with its transitive dependencies listed in `go.mod`.
- **Optional `lora/` training host:** Extraction, deployment, orchestration, and tests use the Python standard library only. GPU training and GGUF export rely on external third-party packages (`torch`, `transformers`, `datasets`, `peft`, `trl`, `bitsandbytes`) and `llama.cpp`, each governed by its own license.
