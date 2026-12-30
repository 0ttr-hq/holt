---
title: "Holt Pricing and Self-Hosted TCO: OSS Binary vs. Holt Cloud"
description: "Compare the free MIT-licensed Holt Go binary against Holt Cloud Free ($0/month), Pro ($5/month), and Team ($25/month flat) plans across usage caps, setup time, multi-device MCP sync, backups, and verified VPS costs."
slug: "pricing"
canonical: "https://holt.0ttr.com/pricing/"
---

# Holt Pricing and Self-Hosted TCO

Holt is open-source under the MIT License and free to run on your own machine forever. When you want shared AI agent memory across multiple devices with HTTPS, scoped API keys, and automated off-site backups, Holt Cloud Pro ($5/month) costs less than running a dedicated $5 VPS with backups enabled and requires under two minutes to set up.

- **Self-host the binary:** [Get Holt on GitHub](https://github.com/0ttr-hq/holt)
- **Start hosted for free:** [Create a Holt Cloud account](https://holt-cloud.0ttr.com/signup)
- **Review hosted plans:** [Visit Holt Cloud](https://holt-cloud.0ttr.com/)

## Plans at a glance

| Plan | Monthly Price | Best For | Primary CTA |
| --- | --- | --- | --- |
| **Holt OSS (Self-Hosted)** | $0/month (MIT; you pay your own host) | Single-machine local agents, air-gapped setups, and teams with existing Linux ops | [Install from GitHub](https://github.com/0ttr-hq/holt) |
| **Holt Cloud Free** | $0/month (no credit card required) | Testing hosted MCP sync with one agent across devices | [Create a free account](https://holt-cloud.0ttr.com/signup) |
| **Holt Cloud Pro** | $5/month | Solo developers syncing up to 10 agents across laptop, desktop, and remote hosts | [Start Pro ($5/mo)](https://holt-cloud.0ttr.com/signup) |
| **Holt Cloud Team** | $25/month (flat) | Engineering teams running unlimited agents with 10 GB of storage and no per-seat tax | [Start Team ($25/mo)](https://holt-cloud.0ttr.com/signup) |

## Feature and usage-cap comparison

Every Holt Cloud account gets an isolated per-tenant SQLite database with FTS5 full-text search, vector search, a built-in MCP memory endpoint over HTTPS, an HTTP API, and full data export. Plans are billed at flat monthly rates with clear usage caps, zero per-write LLM extraction fees, and zero surprise overage bills.

| Dimension | Holt OSS (Self-Hosted) | Holt Cloud Free ($0/mo) | Holt Cloud Pro ($5/mo) | Holt Cloud Team ($25/mo) |
| --- | --- | --- | --- | --- |
| **Monthly price** | $0 (MIT) | $0/month | $5/month | $25/month (flat) |
| **Agents (API keys)** | Unlimited (self-managed) | 1 | 10 | Unlimited |
| **Memories** | Unlimited (disk-bounded) | 1,000 | Unlimited | Unlimited |
| **Requests / UTC day** | Unlimited (local host) | 100 | 10,000 | 100,000 |
| **Storage** | Limited by your disk | 10 MB | 2 GB | 10 GB |
| **Automated off-site backups** | Self-managed | Included (automated daily snapshots) | Included (automated daily snapshots) | Included (automated daily snapshots) |
| **Multi-device HTTPS MCP sync** | Self-configured proxy and TLS | Included | Included | Included |
| **Per-write LLM extraction fees** | $0.00 | $0.00 | $0.00 | $0.00 |
| **Data portability** | Local SQLite file | Export SQLite anytime | Export SQLite anytime | Export SQLite anytime |

Note on memories and storage: Free accounts include up to 1,000 memories within the 10 MB SQLite storage cap. Pro and Team accounts have unlimited memory counts inside their 2 GB and 10 GB storage caps.

## Why $5/month hosted beats running a dedicated $5 VPS

Running Holt locally on your laptop costs $0 and takes two minutes. The cost changes as soon as you want the same memory store reachable from your laptop, desktop, and remote devboxes over HTTPS with automated off-site backups.

### Verified VPS cost baselines (checked December 2026)

Public list prices for entry-level virtual private servers with automated backups enabled, before domain registration or maintenance time:

| Provider and Plan | Specs | Base Compute | Automated Backups | Monthly Cash Total | Verified Source |
| --- | --- | --- | --- | --- | --- |
| **DigitalOcean Basic Droplet (512 MiB)** | 1 vCPU, 512 MiB RAM, 10 GiB SSD | $4.00/mo | +$1.20/mo (30% daily) | **$5.20/mo** | [digitalocean.com/pricing/droplets](https://www.digitalocean.com/pricing/droplets) |
| **DigitalOcean Basic Droplet (1 GiB)** | 1 vCPU, 1 GiB RAM, 25 GiB SSD | $6.00/mo | +$1.80/mo (30% daily) | **$7.80/mo** | [digitalocean.com/pricing/droplets](https://www.digitalocean.com/pricing/droplets) |
| **Vultr Cloud Compute Regular** | 1 vCPU, 1 GB RAM, 25 GB SSD | $5.00/mo | +$1.00/mo (20% auto) | **$6.00/mo** | [vultr.com/pricing](https://www.vultr.com/pricing/) |
| **Akamai Cloud (Linode) Nanode 1 GB** | 1 vCPU, 1 GB RAM, 25 GB SSD | $5.00/mo | +$2.00/mo (up to 14-day retention) | **$7.00/mo** | [akamai.com/cloud/pricing](https://www.akamai.com/cloud/pricing) |
| **Hetzner Cloud CX23 (EU, incl. IPv4)** | 2 shared vCPU, 4 GB RAM, 40 GB NVMe | EUR 5.99/mo (excl. VAT) | +EUR 1.20/mo (20%, 7 daily slots) | **EUR 7.19/mo** (~$7.80/mo excl. VAT) | [hetzner.com/cloud](https://www.hetzner.com/cloud/) |

### Total cost of ownership: Dedicated $5 VPS vs. Holt Cloud Pro

| Cost or Operational Factor | Dedicated $5 VPS (Self-Hosted Remote) | Holt Cloud Pro ($5/mo) |
| --- | --- | --- |
| **Server plus automated backups** | $5.20 to $7.80/month | Included ($5.00/month total) |
| **Custom domain for HTTPS endpoint** | ~$1.00/month (~$10 to $15/year) if you do not reuse an existing domain | Included (`holt-cloud.0ttr.com`) |
| **Initial setup time** | 45 to 90 minutes (SSH hardening, firewall, systemd unit, Caddy or Nginx TLS, and WAL-safe backup script) | Under 2 minutes (sign up, copy MCP snippet, or run `holt login && holt sync`) |
| **Multi-device MCP sync** | Configure reverse proxy, bearer tokens, TLS renewal, and client URLs yourself | Built-in HTTPS MCP endpoint and scoped API keys for up to 10 agents |
| **Automated off-site backups** | Disk snapshots can catch inconsistent SQLite WAL state unless you script `sqlite3 .backup` or Litestream to object storage | Automated daily off-site snapshots included |
| **Ongoing monthly maintenance** | 30 to 60 minutes/month (OS security patches, Holt binary upgrades, disk, and backup checks) | 0 minutes/month |
| **Monthly cash spend** | **$5.20 to $8.80/month** | **$5.00/month** |
| **Effective monthly TCO (including 30 min/mo ops at $50/hr)** | **$30.20 to $33.80/month** | **$5.00/month** |

Even if you value your own operations time at $0 per hour, a $5 VPS with automated backups already costs $6.00 to $7.80/month in raw hosting fees. Holt Cloud Pro costs $5.00/month flat, includes automated daily off-site backups and multi-device MCP sync out of the box, and leaves you zero server maintenance.

## When to self-host vs. when to use Holt Cloud

Choose **Holt OSS (self-hosted)** when:

- Your agents run on one workstation and never need remote multi-device sync.
- Compliance, client policy, or air-gapped networks require every byte to stay on your own hardware.
- You already run and maintain a Linux server with automated off-site backups and spare disk capacity.
- You want to embed or modify the MIT-licensed Go codebase directly.

Choose **Holt Cloud** when:

- You switch between a laptop, desktop, and remote devbox and want one shared memory store across Claude Code, Cursor, Windsurf, and Codex CLI.
- You want automated daily off-site backups, scoped per-agent API keys, and HTTPS MCP sync without managing a VPS.
- Your team needs unlimited agents, 100,000 daily requests, and 10 GB of storage at a flat $25/month rate with no per-seat billing.

## Start local, promote to cloud in two commands

Holt uses the same SQLite-backed Go engine locally and in Holt Cloud. You can start with the free local binary today and promote your existing database to Holt Cloud whenever you need multi-device sync:

```bash
holt login
holt sync
```

`holt sync` uploads your local SQLite memories idempotently and verifies FTS5 and vector search parity. You can export your database back to a local SQLite file at any time with zero lock-in.

## Frequently asked questions

### Does Holt charge per-write LLM extraction fees?

No. Holt writes directly to SQLite with zero server-side LLM calls on the write or read path. Your monthly cost stays fixed at $0, $5, or $25.

### Are there surprise overage charges on Holt Cloud?

No. Holt Cloud plans use flat monthly pricing ($0, $5, or $25/month) with clear caps on agents, memories, daily requests, and storage. There are no metered credits, per-write LLM charges, or automatic overage bills.

### Does Holt Cloud Team charge per seat?

No. Holt Cloud Team is a flat $25/month and includes unlimited agents (API keys), unlimited memories up to 10 GB of SQLite storage, and 100,000 requests per UTC day. You do not pay a per-seat tax as your team grows.

### Can I move back to self-hosted Holt later?

Yes. Holt is MIT-licensed and stores data in standard SQLite. You can export your Holt Cloud data and run it locally with the open-source `holt` binary at any time.
