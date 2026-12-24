# Holt Open-Core Strategy

Holt defaults to open source. The single-binary Go memory engine, HTTP API, MCP server, hybrid search, `holt distill` CLI, SQLite WAL/snapshot sync primitives, and examples remain permanently MIT licensed to maximize developer adoption, community trust, and integration breadth. Commercial revenue comes from eliminating operational toil (managed LoRA fine-tuning compute and hosted sync) and delivering buyer-driven enterprise controls (SSO, RBAC, audit logs, and SLAs).

See [LICENSING.md](../LICENSING.md) for the developer-facing directory map and [LICENSE](../LICENSE) for the full MIT license text.

## Lessons from Open-Core Precedents

Four well-known infrastructure projects illustrate where open-core strategies succeed and where they lose developer trust.

| Company | Open vs. Commercial Line | Outcome | Lesson for Holt |
| --- | --- | --- | --- |
| **Redis** | Started BSD-3-Clause, added source-available modules (RSALv2), then relicensed the core server in 2024 to dual RSALv2/SSPLv1 (later adding AGPLv3). | Sharp developer backlash and rapid adoption of Linux Foundation-backed fork Valkey. | Never relicense a widely adopted core mid-stream. Keep Holt's core Go engine permanently MIT so users never fear a rug-pull. |
| **Supabase** | Kept the full core stack open source (Apache 2.0 / MIT) and self-hostable; monetized managed cloud hosting, backups, scaling, compliance, and support. | High developer goodwill, rapid GitHub adoption, and strong cloud conversion from teams offloading ops. | Make single-binary self-hosting effortless and earn revenue by running the hard infrastructure (cloud hosting, sync, and GPU training) for teams. |
| **Sentry** | Moved from BSD-3-Clause to BSL-1.1, then co-authored and adopted **FSL-1.1-MIT** (non-compete only, auto-converts each release to MIT after 2 years). | Higher developer trust than SSPL or vague BSL grants because internal use is unrestricted and every release becomes MIT on a fixed clock. | When commercial IP benefits from source visibility, choose FSL-1.1-MIT over BSL-1.1 or SSPL. |
| **GitLab** | Buyer-based open core: individual and small-team features stay MIT; executive-buyer governance, compliance, SSO, and multi-team controls sit in paid tiers. | Predictable feature placement that aligns free usage with developer adoption and paid tiers with organizational budgets. | Keep individual and single-node agent workflows MIT; monetize team governance, identity, auditability, and SLAs. |

### Key Takeaways for Holt

1. **Core trust is non-negotiable (Redis):** AI agent teams embed memory engines deep into their workflows. A permanent MIT core removes adoption friction and eliminates fork risk.
2. **Self-hosting is the growth engine (Supabase):** A zero-CGo static Go binary that runs on a laptop or a $5 VPS drives stars, word-of-mouth, and harness integrations far better than gated trials.
3. **Use FSL-1.1-MIT selectively (Sentry):** For future commercial modules that developers want to inspect or self-host internally (such as multi-tenant LoRA consolidation pipelines), FSL-1.1-MIT protects against hosted clone services while guaranteeing conversion to MIT after two years.
4. **Price by buyer, not by artificial limits (GitLab):** Do not cripple search quality, memory counts, or MCP tools in the open binary. Monetize capabilities that organizations buy once Holt is critical to a team.

## Holt Component Split

The table below defines the licensing boundary across current and planned Holt components, along with the strategic rationale and expected revenue impact.

| Component | Current License | Planned Tier | Rationale | Revenue Impact |
| --- | --- | --- | --- | --- |
| Core Go memory engine (`cmd/`, `internal/store`, `internal/vector`, `internal/embed`) | MIT | MIT (permanent) | Single-binary zero-CGo foundation; frictionless adoption drives stars and ecosystem trust. | Indirect (top-of-funnel adoption) |
| HTTP API, bearer auth, and two-phase recall (`internal/api`) | MIT | MIT (permanent) | Open protocol surface encourages third-party SDKs, scripts, and agent harnesses. | Indirect (ecosystem breadth) |
| Built-in MCP stdio server (`holt mcp`, `internal/mcp`) | MIT | MIT (permanent) | Primary interface for AI agent harnesses; gating MCP would block initial discovery. | Indirect (developer acquisition) |
| Hybrid FTS5 + Ollama search and inline passive dedup (`internal/store/search.go`, `sqlite.go`) | MIT | MIT (permanent) | Core memory quality must work out of the box to beat heavier vector databases. | Indirect (retention and advocacy) |
| `holt distill` nightly consolidation CLI (`internal/distill`) | MIT | MIT (permanent) | Gives single-node self-hosters durable memory hygiene and proves consolidation value locally. | Indirect (educates users for managed LoRA) |
| SQLite WAL and snapshot sync primitives (`internal/sync`) | MIT | MIT (permanent) | Guarantees data portability and clean backups, removing vendor lock-in concerns. | Indirect (foundation for hosted sync upsell) |
| Event webhooks, Fluxer bridge, and reference examples (`examples/`) | MIT | MIT (permanent) | Accelerates community integrations and operational visibility for self-hosters. | Indirect (community adoption) |
| Standalone single-node LoRA suite (`lora/` baseline) | MIT | MIT (existing baseline) | Already published publicly under MIT; lets individual users test weight-level memory consolidation locally. | Indirect (proves LoRA consolidation value) |
| Multi-tenant and managed automated LoRA consolidation pipelines | Not yet built | Source-available (`FSL-1.1-MIT` candidate) | High-value automation IP; source visibility aids debugging while blocking competing hosted services, converting to MIT after 2 years. | Medium-High (paid Pro / self-hosted commercial tier) |
| Production access-analytics-to-training schedulers | Not yet built | Source-available (`FSL-1.1-MIT` candidate) | Closed-loop scheduling that turns live recall telemetry into quality-gated training runs is specialized commercial IP. | Medium-High (upgrades teams beyond manual cron scripts) |
| Commercial hosted deployment and fleet tooling | Not yet built | Source-available (`FSL-1.1-MIT` candidate) | Multi-instance provisioning, rolling upgrades, and fleet health tooling serve commercial operators. | Medium (paid self-hosted operations) |
| Managed cloud hosting control plane and hosted sync | Not yet built | Private / commercial | Multi-tenant routing, automated backups, and continuous cross-device sync eliminate ops overhead. | High (recurring SaaS revenue) |
| Turnkey GPU fine-tuning compute orchestration | Not yet built | Private / commercial | Removes GPU provisioning, CUDA/PyTorch dependency management, `llama.cpp` builds, and model hosting toil. | High (recurring + usage-based margin) |
| Enterprise identity, governance, and compliance (SSO, RBAC, audit logs, billing, SLAs) | Not yet built | Private / commercial | Buyer-based organizational controls required by security, legal, and procurement teams. | High (annual enterprise contracts) |

## Why `lora/` Stays MIT Today

The standalone scripts under `lora/` (`extract_memories.py`, `train_lora.py`, `export_gguf.py`, `deploy_model.py`, `run_pipeline.py`, `nightly_cron.py`, `test_extract.py`, and `lora/README.md`) remain under the MIT License in this repository for three reasons:

1. **Prior public MIT release:** Those files are already published publicly under the root MIT `LICENSE`. MIT grants irrevocable rights to anyone who received those commits, so silently adding restrictive headers mid-commit neither revokes past rights nor builds goodwill.
2. **Clean version boundary:** Commercial packaging should happen through an intentional, announced boundary (new commercial modules or a dedicated release/repository) when managed LoRA features actually launch, keeping the existing single-node `lora/` baseline intact under MIT.
3. **Legal review first:** Introducing `FSL-1.1-MIT` or commercial license terms requires formal legal sign-off (Ally review) on license text, contributor terms, and copyright headers before publishing non-MIT code.

## Operational Recommendation

Execute Holt's open-core strategy in two reinforcing loops:

1. **Maximize self-hosted adoption with the MIT binary.** Keep the core `holt` binary fast, self-contained (`CGO_ENABLED=0`), and useful with zero paid dependencies. Every star, fork, and MCP integration lowers customer acquisition cost for commercial products.
2. **Monetize operational complexity and enterprise readiness.** Focus commercial engineering on three high-willingness-to-pay areas:
   - **Managed LoRA fine-tuning:** Most teams want agents that retain institutional knowledge in weights without provisioning GPUs, maintaining PyTorch and `bitsandbytes` stacks, compiling `llama.cpp`, or debugging nightly training failures.
   - **Hosted sync and cloud memory:** Running reliable cross-machine sync, point-in-time recovery, and high availability for distributed agent fleets is tedious to operate in house and straightforward to sell as a managed service.
   - **Team and enterprise features:** SSO (SAML/OIDC), fine-grained RBAC across buckets and scopes, audit logs, billing, and contractual SLAs unlock enterprise deals without restricting individual developers.
3. **Preserve clean architectural seams.** Keep `cmd/` and `internal/` free of proprietary dependencies. Build future FSL-1.1-MIT and private services on top of Holt's public HTTP API, `/analytics`, `/sync/*`, and webhook interfaces so the MIT core remains clean, testable, and independent.
