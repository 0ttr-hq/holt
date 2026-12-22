# Holt Brand Guide

Holt is 0ttr's open-source memory engine for AI agents. The name comes from the word for an otter's den: a sheltered burrow near water where an otter stores what matters. That maps directly to what the software does (store, retrieve, and consolidate an agent's memories) and ties back to 0ttr's otter identity.

## Name

**Holt** (noun): an otter's den or shelter, typically a burrow under tree roots on a riverbank.

Usage:
- Product: Holt
- Full reference: Holt by 0ttr
- CLI and package: holt
- Repository: 0ttr-hq/holt
- Never: HOLT (in body text), holt.ai, HoltAI

## Logo

The logo is an arch (the den entrance) containing the zero-stone from 0ttr's mascot. Three dots below the stone represent memory nodes. The arch has concentric inner rings that suggest depth, layered recall, and long-term consolidation.

Variants:
- `brand/logo.svg`: Full logo with wordmark (512x512, for social, docs, and presentations)
- `brand/logo-mark.svg`: Mark only, no wordmark (256x256, for favicons, badges, and small contexts)
- `brand/banner.svg`: README header banner (1200x400)

## Color Palette

| Role | Name | Hex | Usage |
| --- | --- | --- | --- |
| Background | Void | `#09070E` | Dark surfaces, code blocks, terminal backgrounds |
| Primary | Cyan | `#2DE2E6` | Arches, zero-stone, data dots, links, accents |
| Accent | Coral | `#FF3B8D` | 0ttr badge, warnings, highlights |
| Text | Mist | `#E8E6ED` | Headings, primary body text on dark |
| Muted text | Drift | `#8A8694` | Secondary text, descriptions, timestamps |
| Cyan dark | Deep Cyan | `#1BA8AB` | Gradient endpoints, hover states |
| Surface | Charcoal | `#0F0D16` | Cards, elevated surfaces on Void background |

These colors inherit from the 0ttr palette (Void background, Cyan accent, Coral from the otter mascot). Holt does not introduce new hues; it uses the parent palette to stay visually unified across 0ttr projects.

## Typography

- **Headings and code:** SF Mono, Fira Code, JetBrains Mono, or any monospace fallback.
- **Body text:** Inter, Helvetica Neue, Segoe UI, or system sans-serif fallback.
- **Weight:** 700 for headings, 400 for body. No light weights below 400.
- **Letter spacing:** 8px to 10px tracking on the HOLT wordmark only. Standard tracking elsewhere.

## Tone and Voice

Holt copy follows the 0ttr voice:
- Result first, then explanation.
- Short sentences and the Oxford comma.
- No em-dashes, no emoji, and no buzzwords.
- Technical, concrete, and direct. Say what it does rather than vague claims about capabilities.
- Use "you" for the reader, "Holt" for the product, and "0ttr" for the studio.

Examples:
- Good: "Holt stores agent memories in SQLite and serves hybrid FTS5 and vector search over HTTP and MCP."
- Bad: "Holt brings modern memory solutions to your AI agents."

## Spacing and Layout Rules

- Logo mark minimum clear space: half the mark's width on all sides.
- Never place the logo on a background lighter than `#1A1825`.
- The banner is designed for dark-mode README headers. On light backgrounds, keep the rounded Void container fill.
- Never rotate, skew, or recolor the arch outside the defined palette.

## GitHub Social Preview

GitHub does not expose an API for uploading a repository social preview image. To set the Open Graph card for `0ttr-hq/holt`:

1. Render a 1280x640 PNG (at least 1280x640, under 1 MB) on a Void (`#09070E`) background with `brand/banner.svg` centered and at least 80px of safe margin on every side so GitHub's rounded crop never clips the arch or wordmark.
2. Open `https://github.com/0ttr-hq/holt/settings` and upload the PNG under **Social preview**.

## Relationship to 0ttr

Holt is a product of 0ttr. The connection is made through:
1. The zero-stone (the cyan `0` from the 0ttr mascot) centered in the arch.
2. The shared color palette (Void, Cyan, and Coral).
3. The "by 0ttr" badge in the banner.

The 0ttr otter mascot does not appear in Holt's own mark. The zero-stone is the bridge between the two.
