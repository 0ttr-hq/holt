#!/usr/bin/env python3
"""Generate self-hosted SVG terminal walkthroughs and 1200x630 Open Graph PNG cards for holt.0ttr.com.

Uses only Python stdlib + Pillow (for PNG rasterization) and local system fonts.
Zero external CDN or network dependencies.
"""

from __future__ import annotations

import html
import math
from dataclasses import dataclass
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont

REPO_ROOT = Path(__file__).resolve().parent.parent
STATIC_ROOT = REPO_ROOT / "internal" / "sitegen" / "static"
DEMOS_DIR = STATIC_ROOT / "assets" / "demos"
OG_DIR = STATIC_ROOT / "assets" / "og"

# Canonical Holt / 0ttr palette (WCAG AA/AAA verified on Void #09070E)
VOID = "#09070E"
CHARCOAL = "#0F0D16"
ELEVATED = "#181523"
BORDER = "#2B263B"
BORDER_STRONG = "#413B56"
MIST = "#E8E6ED"
MIST_SECONDARY = "#C4C0CF"
MUTED = "#A5A1B2"
CYAN = "#2DE2E6"
CYAN_DEEP = "#1BA8AB"
CYAN_BG = "#112B30"
CORAL = "#FF3B8D"
CORAL_LIGHT = "#FF6BA8"
CORAL_BG = "#2B101E"
OK = "#4ADE80"
WARN = "#FBBF24"

FONT_MONO_BOLD = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono-Bold.ttf"
FONT_MONO_REG = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf"
FONT_SANS_BOLD = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf"
FONT_SANS_REG = "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"


def hex_to_rgba(color: str, alpha: int = 255) -> tuple[int, int, int, int]:
    h = color.lstrip("#")
    return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16), alpha)


@dataclass(frozen=True)
class TermSpan:
    text: str
    cls: str = "t-fg"


@dataclass(frozen=True)
class TermLine:
    step: int
    spans: tuple[TermSpan, ...]


def render_terminal_svg(
    title: str,
    badge: str,
    footer_note: str,
    lines: list[TermLine],
    width: int = 880,
    line_height: int = 22,
    duration_s: float = 16.0,
) -> str:
    """Render an animated, CSP-safe SVG terminal walkthrough legible in both light and dark modes."""
    header_h = 44
    pad_top = 20
    pad_bottom = 44
    body_h = pad_top + len(lines) * line_height + pad_bottom
    height = header_h + body_h

    max_step = max((ln.step for ln in lines), default=1)
    # Build CSS keyframes for each step so lines appear sequentially, hold for reading, then loop.
    # Under prefers-reduced-motion: reduce, all lines stay visible at opacity 1.
    step_css_parts: list[str] = []
    # Start with the full walkthrough visible at t=0 (0%..38%) so first paint and static
    # previewers never show an empty terminal, then replay steps 1..N sequentially (42%..84%)
    # and hold the complete output again (84%..100%).
    for step in range(1, max_step + 1):
        reveal_start = 42.0 + (step - 1) * (38.0 / max(max_step, 1))
        reveal_end = min(reveal_start + 2.5, 86.0)
        step_css_parts.append(
            f"@keyframes step-{step} {{\n"
            f"  0%, 38% {{ opacity: 1; }}\n"
            f"  40%, {reveal_start:.1f}% {{ opacity: 0; }}\n"
            f"  {reveal_end:.1f}%, 100% {{ opacity: 1; }}\n"
            f"}}\n"
            f".s-{step} {{ animation: step-{step} {duration_s:.1f}s linear infinite; }}"
        )

    step_css = "\n".join(step_css_parts)

    svg_lines: list[str] = []
    y = header_h + pad_top + 14
    for ln in lines:
        if not ln.spans:
            y += line_height
            continue
        tspan_parts: list[str] = []
        for sp in ln.spans:
            escaped = html.escape(sp.text, quote=False)
            tspan_parts.append(f'<tspan class="{sp.cls}">{escaped}</tspan>')
        joined = "".join(tspan_parts)
        svg_lines.append(
            f'    <text x="24" y="{y}" class="term-line s-{ln.step}" xml:space="preserve">{joined}</text>'
        )
        y += line_height

    lines_markup = "\n".join(svg_lines)
    bar_y = height - 26
    progress_w = width - 48

    return f'''<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {width} {height}" width="{width}" height="{height}" role="img" aria-labelledby="term-title term-desc">
  <title id="term-title">{html.escape(title)}</title>
  <desc id="term-desc">{html.escape(footer_note)}</desc>
  <style>
    .frame-bg {{ fill: {VOID}; }}
    .frame-border {{ fill: none; stroke: {BORDER_STRONG}; stroke-width: 1.5; }}
    .titlebar-bg {{ fill: {CHARCOAL}; }}
    .titlebar-sep {{ stroke: {BORDER}; stroke-width: 1; }}
    .title-text {{ font-family: "SF Mono", "JetBrains Mono", "Fira Code", "DejaVu Sans Mono", ui-monospace, Menlo, Consolas, monospace; font-size: 13px; font-weight: 700; fill: {MIST}; }}
    .badge-bg {{ fill: {CYAN_BG}; stroke: {CYAN_DEEP}; stroke-width: 1; }}
    .badge-text {{ font-family: "SF Mono", "JetBrains Mono", "Fira Code", "DejaVu Sans Mono", ui-monospace, Menlo, Consolas, monospace; font-size: 11px; font-weight: 700; fill: {CYAN}; }}
    .term-line {{ font-family: "SF Mono", "JetBrains Mono", "Fira Code", "DejaVu Sans Mono", ui-monospace, Menlo, Consolas, monospace; font-size: 13.5px; font-weight: 400; }}
    .t-prompt {{ fill: {CYAN}; font-weight: 700; }}
    .t-cmd {{ fill: {MIST}; font-weight: 700; }}
    .t-fg {{ fill: {MIST}; }}
    .t-sec {{ fill: {MIST_SECONDARY}; }}
    .t-muted {{ fill: {MUTED}; }}
    .t-cyan {{ fill: {CYAN}; }}
    .t-ok {{ fill: {OK}; font-weight: 700; }}
    .t-warn {{ fill: {WARN}; font-weight: 700; }}
    .t-coral {{ fill: {CORAL_LIGHT}; font-weight: 700; }}
    .footer-text {{ font-family: "SF Mono", "JetBrains Mono", "Fira Code", "DejaVu Sans Mono", ui-monospace, Menlo, Consolas, monospace; font-size: 11.5px; fill: {MUTED}; }}
    .prog-track {{ fill: {ELEVATED}; }}
    .prog-fill {{ fill: {CYAN}; transform-box: fill-box; transform-origin: left center; animation: progress-bar {duration_s:.1f}s linear infinite; }}
    @keyframes progress-bar {{
      0%, 38% {{ transform: scaleX(1); }}
      40% {{ transform: scaleX(0); }}
      84%, 100% {{ transform: scaleX(1); }}
    }}
{step_css}
    @media (prefers-color-scheme: light) {{
      .frame-border {{ stroke: #9E98AE; stroke-width: 2; }}
    }}
    @media (prefers-reduced-motion: reduce) {{
      .term-line {{ animation: none !important; opacity: 1 !important; }}
      .prog-fill {{ animation: none !important; transform: scaleX(1) !important; }}
    }}
  </style>
  <defs>
    <clipPath id="term-clip">
      <rect x="1" y="1" width="{width - 2}" height="{height - 2}" rx="11"/>
    </clipPath>
  </defs>
  <g clip-path="url(#term-clip)">
    <rect x="0" y="0" width="{width}" height="{height}" class="frame-bg"/>
    <rect x="0" y="0" width="{width}" height="{header_h}" class="titlebar-bg"/>
    <line x1="0" y1="{header_h}" x2="{width}" y2="{header_h}" class="titlebar-sep"/>
    <circle cx="24" cy="22" r="5.5" fill="{CORAL}"/>
    <circle cx="42" cy="22" r="5.5" fill="{WARN}"/>
    <circle cx="60" cy="22" r="5.5" fill="{OK}"/>
    <text x="82" y="26" class="title-text">{html.escape(title)}</text>
    <rect x="{width - 178}" y="11" width="158" height="22" rx="11" class="badge-bg"/>
    <text x="{width - 99}" y="26" text-anchor="middle" class="badge-text">{html.escape(badge)}</text>
{lines_markup}
    <rect x="24" y="{bar_y}" width="{progress_w}" height="3" rx="1.5" class="prog-track"/>
    <rect x="24" y="{bar_y}" width="{progress_w}" height="3" rx="1.5" class="prog-fill"/>
    <text x="24" y="{height - 9}" class="footer-text">{html.escape(footer_note)}</text>
  </g>
  <rect x="1" y="1" width="{width - 2}" height="{height - 2}" rx="11" class="frame-border"/>
</svg>
'''


def generate_demos() -> list[Path]:
    DEMOS_DIR.mkdir(parents=True, exist_ok=True)
    written: list[Path] = []

    # Demo 1: Single-binary install and zero-LLM memory writes
    demo1_lines = [
        TermLine(1, (TermSpan("# 1. Install the static Go binary (SHA-256 verified)", "t-muted"),)),
        TermLine(1, (TermSpan("$ ", "t-prompt"), TermSpan("curl -fsSL https://raw.githubusercontent.com/0ttr-hq/holt/main/install.sh | sh", "t-cmd"))),
        TermLine(2, (TermSpan("Downloading holt v1.0.0 (linux/amd64)...", "t-sec"),)),
        TermLine(2, (TermSpan("OK ", "t-ok"), TermSpan("SHA-256 verified: holt_1.0.0_linux_amd64.tar.gz", "t-fg"))),
        TermLine(2, (TermSpan("OK ", "t-ok"), TermSpan("Installed /usr/local/bin/holt (12 MB static binary, CGO_ENABLED=0)", "t-fg"))),
        TermLine(2, ()),
        TermLine(3, (TermSpan("# 2. Start Holt locally with one SQLite file (zero Docker, zero Python)", "t-muted"),)),
        TermLine(3, (TermSpan("$ ", "t-prompt"), TermSpan('export HOLT_TOKEN="$(openssl rand -base64 32)"', "t-cmd"))),
        TermLine(3, (TermSpan("$ ", "t-prompt"), TermSpan('holt serve --db ~/.holt/memory.db --ollama-url ""', "t-cmd"))),
        TermLine(4, (TermSpan("holt 1.0.0 listening on 127.0.0.1:8790 ", "t-cyan"), TermSpan("(SQLite WAL, FTS5 ready)", "t-sec"))),
        TermLine(4, ()),
        TermLine(5, (TermSpan("$ ", "t-prompt"), TermSpan("curl -s http://127.0.0.1:8790/healthz", "t-cmd"))),
        TermLine(5, (TermSpan('{"db":"~/.holt/memory.db","memories_count":0,', "t-sec"), TermSpan('"status":"ok"', "t-ok"), TermSpan("}", "t-sec"))),
        TermLine(5, ()),
        TermLine(6, (TermSpan("# 3. Write a memory directly to SQLite (0 LLM calls, deterministic claims)", "t-muted"),)),
        TermLine(6, (TermSpan("$ ", "t-prompt"), TermSpan("curl -s -X POST http://127.0.0.1:8790/memories \\", "t-cmd"))),
        TermLine(6, (TermSpan('    -H "Authorization: Bearer $HOLT_TOKEN" \\', "t-sec"),)),
        TermLine(6, (TermSpan('    -d \'{"bucket":"team","scope":"team","title":"Billing API runtime",', "t-sec"),)),
        TermLine(6, (TermSpan('         "content":"Billing API listens on port 8080 and runs on PostgreSQL 15.",', "t-sec"),)),
        TermLine(6, (TermSpan('         "tags":["billing","postgres"]}\'', "t-sec"),)),
        TermLine(7, (TermSpan("{", "t-sec"),)),
        TermLine(7, (TermSpan('  "id": ', "t-cyan"), TermSpan('"ffef7c3c689f342e6282b59e5a4d9a97"', "t-fg"), TermSpan(', "tier": ', "t-cyan"), TermSpan('"world-fact"', "t-ok"), TermSpan(",", "t-sec"))),
        TermLine(7, (TermSpan('  "mentions": ', "t-cyan"), TermSpan('["PostgreSQL"]', "t-fg"), TermSpan(', "occurrence_count": ', "t-cyan"), TermSpan("1", "t-ok"), TermSpan(', "embedded": ', "t-cyan"), TermSpan("false", "t-sec"))),
        TermLine(7, (TermSpan("}", "t-sec"),)),
    ]

    demo1_svg = render_terminal_svg(
        title="holt: single-binary install and zero-LLM writes",
        badge="0 LLM WRITE CALLS",
        footer_note="holt.0ttr.com | Single static Go binary (CGO_ENABLED=0) | Pure-Go SQLite WAL",
        lines=demo1_lines,
        duration_s=15.0,
    )
    p1 = DEMOS_DIR / "install-and-write.svg"
    p1.write_text(demo1_svg, encoding="utf-8")
    written.append(p1)

    # Demo 2: Temporal supersession and hybrid MCP retrieval
    demo2_lines = [
        TermLine(1, (TermSpan("# 1. Record a newer state change (deterministic claim reconciliation)", "t-muted"),)),
        TermLine(1, (TermSpan("$ ", "t-prompt"), TermSpan("curl -s -X POST http://127.0.0.1:8790/memories \\", "t-cmd"))),
        TermLine(1, (TermSpan('    -H "Authorization: Bearer $HOLT_TOKEN" \\', "t-sec"),)),
        TermLine(1, (TermSpan('    -d \'{"bucket":"team","scope":"team","title":"Billing API migrated to port 9090",', "t-sec"),)),
        TermLine(1, (TermSpan('         "content":"Billing API moved from port 8080 to port 9090 on PostgreSQL 16."}\'', "t-sec"),)),
        TermLine(2, (TermSpan('{"id":"6a71623c898e2b31","tier":', "t-sec"), TermSpan('"world-fact"', "t-ok"), TermSpan(',"valid_at":"2026-12-30T10:15:00Z"}', "t-sec"))),
        TermLine(2, ()),
        TermLine(3, (TermSpan("# 2. Query through built-in MCP stdio server (hybrid FTS5 + vector RRF)", "t-muted"),)),
        TermLine(3, (TermSpan("$ ", "t-prompt"), TermSpan('echo \'{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{', "t-cmd"))),
        TermLine(3, (TermSpan('    "name":"memory_search","arguments":{"query":"Billing API port","bucket":"team"}}}\' \\', "t-sec"),)),
        TermLine(3, (TermSpan("  | holt mcp", "t-cmd"),)),
        TermLine(4, (TermSpan("{", "t-sec"),)),
        TermLine(4, (TermSpan('  "mode": ', "t-cyan"), TermSpan('"hybrid"', "t-ok"), TermSpan(', "status": ', "t-cyan"), TermSpan('"ok"', "t-ok"), TermSpan(', "count": ', "t-cyan"), TermSpan("2", "t-fg"), TermSpan(",", "t-sec"))),
        TermLine(4, (TermSpan('  "results": [', "t-cyan"),)),
        TermLine(5, (TermSpan("    { ", "t-sec"), TermSpan('"id": "6a71623c898e2b31"', "t-fg"), TermSpan(', "title": ', "t-cyan"), TermSpan('"Billing API migrated to port 9090"', "t-ok"), TermSpan(",", "t-sec"))),
        TermLine(5, (TermSpan('      "score": ', "t-cyan"), TermSpan("0.0328", "t-fg"), TermSpan(', "fts_score": ', "t-cyan"), TermSpan("0.0164", "t-fg"), TermSpan(', "vector_score": ', "t-cyan"), TermSpan("0.0164", "t-fg"), TermSpan(" },", "t-sec"))),
        TermLine(6, (TermSpan("    { ", "t-sec"), TermSpan('"id": "ffef7c3c689f342e"', "t-fg"), TermSpan(', "title": ', "t-cyan"), TermSpan('"Billing API runtime"', "t-sec"), TermSpan(",", "t-sec"))),
        TermLine(6, (TermSpan('      "superseded": ', "t-cyan"), TermSpan("true", "t-coral"), TermSpan(', "superseded_by": ', "t-cyan"), TermSpan('"6a71623c898e2b31"', "t-fg"), TermSpan(",", "t-sec"))),
        TermLine(7, (TermSpan('      "stale_claims": [{', "t-warn"),)),
        TermLine(7, (TermSpan('        "slot": ', "t-cyan"), TermSpan('"billing api.port"', "t-fg"), TermSpan(', "value": ', "t-cyan"), TermSpan('"8080"', "t-coral"), TermSpan(', "current_value": ', "t-cyan"), TermSpan('"9090"', "t-ok"))),
        TermLine(7, (TermSpan("      }] }", "t-warn"),)),
        TermLine(7, (TermSpan("  ]", "t-cyan"),)),
        TermLine(7, (TermSpan("}", "t-sec"),)),
    ]

    demo2_svg = render_terminal_svg(
        title="holt: temporal supersession and hybrid MCP retrieval",
        badge="MCP JSON-RPC 2.0",
        footer_note="holt.0ttr.com | Stale claims annotated automatically | Hybrid BM25 + vector RRF",
        lines=demo2_lines,
        duration_s=16.0,
    )
    p2 = DEMOS_DIR / "supersession-and-mcp.svg"
    p2.write_text(demo2_svg, encoding="utf-8")
    written.append(p2)

    return written


@dataclass(frozen=True)
class OGCardSpec:
    filename: str
    eyebrow: str
    headline: tuple[str, ...]
    subcopy: tuple[str, ...]
    pills: tuple[str, ...]
    route_label: str


OG_CARDS: tuple[OGCardSpec, ...] = (
    OGCardSpec(
        filename="home.png",
        eyebrow="OPEN-SOURCE AGENT MEMORY ENGINE",
        headline=("Single-Binary SQLite", "Memory for AI Agents"),
        subcopy=(
            "Pure-Go SQLite FTS5, optional Ollama vector RRF, temporal",
            "supersession, and a built-in MCP stdio server.",
        ),
        pills=("0 LLM write calls", "0.9299 Hybrid MRR", "MIT License"),
        route_label="holt.0ttr.com",
    ),
    OGCardSpec(
        filename="docs.png",
        eyebrow="TECHNICAL DOCUMENTATION",
        headline=("Install, CLI, MCP Stdio,", "and HTTP API Reference"),
        subcopy=(
            "Deploy one static Go binary with zero Docker or Python and",
            "connect Claude Code, Cursor, or Codex CLI via holt mcp.",
        ),
        pills=("CGO_ENABLED=0", "holt mcp", "Two-phase recall"),
        route_label="holt.0ttr.com/docs/",
    ),
    OGCardSpec(
        filename="migrate-mem0.png",
        eyebrow="MIGRATION GUIDE",
        headline=("Migrate from Mem0 to", "Self-Hosted Holt"),
        subcopy=(
            "Export Mem0 memories to JSON, import into one local SQLite",
            "file, and verify search recall parity with zero write tokens.",
        ),
        pills=("$0 local writes", "SQLite WAL", "Recall parity"),
        route_label="holt.0ttr.com/docs/migrate-from-mem0/",
    ),
    OGCardSpec(
        filename="migrate-markdown.png",
        eyebrow="MIGRATION GUIDE",
        headline=("Migrate Markdown Notes", "to Ranked Holt Recall"),
        subcopy=(
            "Turn flat .md folders into indexed FTS5 + vector memory",
            "with deterministic supersession and two-phase recall.",
        ),
        pills=("FTS5 + RRF", "Stale-claim tracking", "Single file"),
        route_label="holt.0ttr.com/docs/migrate-from-markdown/",
    ),
    OGCardSpec(
        filename="compare.png",
        eyebrow="ARCHITECTURE COMPARISON",
        headline=("Holt vs. Mem0, Zep,", "and Flat-File Markdown"),
        subcopy=(
            "Side-by-side comparison across deployment, storage engine,",
            "write-path LLM cost, hybrid search, MCP, and pricing.",
        ),
        pills=("Single binary", "Zero lock-in", "Full matrix"),
        route_label="holt.0ttr.com/compare/",
    ),
    OGCardSpec(
        filename="compare-mem0.png",
        eyebrow="ARCHITECTURE COMPARISON",
        headline=("Holt vs. Mem0:", "Local SQLite vs. SaaS"),
        subcopy=(
            "Compare zero-LLM local writes and single-file ownership",
            "against hosted vector stores and metered extraction calls.",
        ),
        pills=("0 write tokens", "1 SQLite file", "MIT Open Source"),
        route_label="holt.0ttr.com/compare/holt-vs-mem0/",
    ),
    OGCardSpec(
        filename="compare-zep.png",
        eyebrow="ARCHITECTURE COMPARISON",
        headline=("Holt vs. Zep / Graphiti:", "Binary vs. Graph Stack"),
        subcopy=(
            "Deterministic bi-temporal claim supersession in SQLite vs.",
            "external Neo4j, FalkorDB, and Postgres service clusters.",
        ),
        pills=("No graph DB needed", "Claim supersession", "~2.3 ms search"),
        route_label="holt.0ttr.com/compare/holt-vs-zep/",
    ),
    OGCardSpec(
        filename="compare-markdown.png",
        eyebrow="ARCHITECTURE COMPARISON",
        headline=("Holt vs. Flat-File", "Markdown Memory"),
        subcopy=(
            "Ranked hybrid FTS5 + vector recall, token-efficient index",
            "scans, and access analytics vs. unindexed .md files.",
        ),
        pills=("Two-phase recall", "Access analytics", "Nightly distill"),
        route_label="holt.0ttr.com/compare/holt-vs-markdown/",
    ),
    OGCardSpec(
        filename="benchmarks.png",
        eyebrow="REPRODUCIBLE BENCHMARKS",
        headline=("Search Quality and", "Latency Benchmarks"),
        subcopy=(
            "0.9299 Hybrid MRR, 0.9706 Recall@5 on 34 golden queries,",
            "and ~2.3 ms hybrid search over 600 cached vectors.",
        ),
        pills=("34 golden queries", "Go testing.B", "make test"),
        route_label="holt.0ttr.com/benchmarks/",
    ),
)


def draw_holt_mark(draw: ImageDraw.ImageDraw, x: int, y: int, size: int, scale: int = 1) -> None:
    """Draw the Holt arch + zero-stone + 3 memory dots mark cleanly at (x, y) with given size."""
    s = size
    # Rounded Void container
    r = int(s * 0.16)
    draw.rounded_rectangle(
        [x, y, x + s, y + s],
        radius=r,
        fill=hex_to_rgba(VOID),
        outline=hex_to_rgba(CYAN_DEEP, 140),
        width=max(2, int(2 * scale)),
    )

    # Arch geometry (proportional to brand/logo-mark.svg 256x256 viewBox)
    def px(v: float) -> float:
        return x + (v / 256.0) * s

    def py(v: float) -> float:
        return y + (v / 256.0) * s

    # Outer arch
    w_outer = max(3, int((8.5 / 256.0) * s))
    draw.arc([px(60), py(47), px(196), py(177)], start=180, end=0, fill=hex_to_rgba(CYAN), width=w_outer)
    draw.line([px(60), py(112), px(60), py(204)], fill=hex_to_rgba(CYAN), width=w_outer)
    draw.line([px(196), py(112), px(196), py(204)], fill=hex_to_rgba(CYAN), width=w_outer)

    # Mid arch
    w_mid = max(2, int((4.2 / 256.0) * s))
    draw.arc([px(76), py(68), px(180), py(168)], start=180, end=0, fill=hex_to_rgba(CYAN, 155), width=w_mid)
    draw.line([px(76), py(118), px(76), py(200)], fill=hex_to_rgba(CYAN, 155), width=w_mid)
    draw.line([px(180), py(118), px(180), py(200)], fill=hex_to_rgba(CYAN, 155), width=w_mid)

    # Waterline
    w_line = max(2, int((3.0 / 256.0) * s))
    draw.line([px(38), py(204), px(218), py(204)], fill=hex_to_rgba(CYAN_DEEP, 200), width=w_line)

    # Zero-stone capsule
    draw.rounded_rectangle(
        [px(111), py(107), px(145), py(158)],
        radius=int((17.0 / 256.0) * s),
        fill=hex_to_rgba(CYAN),
    )
    draw.rounded_rectangle(
        [px(119.5), py(115.5), px(136.5), py(149.5)],
        radius=int((8.5 / 256.0) * s),
        fill=hex_to_rgba(VOID),
    )

    # Three memory dots
    for cx, cy, rad in ((102, 180, 4.5), (128, 189, 5.2), (154, 180, 4.5)):
        dr = (rad / 256.0) * s
        draw.ellipse([px(cx) - dr, py(cy) - dr, px(cx) + dr, py(cy) + dr], fill=hex_to_rgba(CYAN))


def draw_watermark_arch(img: Image.Image) -> None:
    """Draw a subtle, crisp decorative Holt arch motif on the right side of the 2x OG canvas."""
    w, h = img.size
    overlay = Image.new("RGBA", (w, h), (0, 0, 0, 0))
    d = ImageDraw.Draw(overlay)

    # Soft cyan aura in right third
    cx, cy = int(w * 0.84), int(h * 0.48)
    for step in range(28, 0, -1):
        rad = int(step * 17)
        alpha = int((1.0 - step / 29.0) * 14)
        d.ellipse([cx - rad, cy - rad, cx + rad, cy + rad], fill=hex_to_rgba(CYAN, alpha))

    # Concentric arch lines (subtle)
    for idx, (rx, ry, stroke_a, stroke_w) in enumerate(
        (
            (196, 188, 56, 8),
            (150, 144, 34, 5),
            (104, 100, 22, 4),
        )
    ):
        top_y = cy - ry
        bot_y = cy + 198
        d.arc([cx - rx, top_y, cx + rx, cy + ry], start=180, end=0, fill=hex_to_rgba(CYAN, stroke_a), width=stroke_w)
        d.line([cx - rx, cy, cx - rx, bot_y], fill=hex_to_rgba(CYAN, stroke_a), width=stroke_w)
        d.line([cx + rx, cy, cx + rx, bot_y], fill=hex_to_rgba(CYAN, stroke_a), width=stroke_w)

    # Waterline (kept well inside right border)
    d.line([cx - 220, cy + 198, cx + 220, cy + 198], fill=hex_to_rgba(CYAN_DEEP, 50), width=4)

    # Subtle zero-stone
    d.rounded_rectangle([cx - 44, cy - 28, cx + 44, cy + 100], radius=44, outline=hex_to_rgba(CYAN, 65), width=14)

    # Three memory dots
    for dx, dy, r in ((-68, 144, 10), (0, 166, 12), (68, 144, 10)):
        d.ellipse([cx + dx - r, cy + dy - r, cx + dx + r, cy + dy + r], fill=hex_to_rgba(CYAN, 75))

    img.alpha_composite(overlay)


def render_og_card(spec: OGCardSpec, out_path: Path) -> None:
    """Render a 1200x630 PNG Open Graph card at 2x supersampling for crisp typography."""
    scale = 2
    w, h = 1200 * scale, 630 * scale
    img = Image.new("RGBA", (w, h), hex_to_rgba(VOID))
    draw_watermark_arch(img)

    # Clip top cyan accent bar seamlessly to the rounded card frame without erasing the watermark
    pad = 24 * scale
    card_radius = 20 * scale
    mask = Image.new("L", (w, h), 0)
    md = ImageDraw.Draw(mask)
    md.rounded_rectangle([pad, pad, w - pad, h - pad], radius=card_radius, fill=255)
    bar_alpha = Image.new("L", (w, h), 0)
    ba_draw = ImageDraw.Draw(bar_alpha)
    ba_draw.rectangle([pad, pad, w - pad, pad + 8 * scale], fill=255)
    # Intersect bar strip with rounded card mask
    from PIL import ImageChops
    clipped_bar_mask = ImageChops.multiply(mask, bar_alpha)
    cyan_fill = Image.new("RGBA", (w, h), hex_to_rgba(CYAN))
    img.paste(cyan_fill, (0, 0), clipped_bar_mask)

    d = ImageDraw.Draw(img)

    # Outer card border
    d.rounded_rectangle(
        [pad, pad, w - pad, h - pad],
        radius=card_radius,
        fill=None,
        outline=hex_to_rgba(BORDER_STRONG),
        width=2 * scale,
    )

    # Fonts (scaled 2x)
    f_wordmark = ImageFont.truetype(FONT_MONO_BOLD, 28 * scale)
    f_badge = ImageFont.truetype(FONT_MONO_BOLD, 18 * scale)
    f_eyebrow = ImageFont.truetype(FONT_MONO_BOLD, 22 * scale)
    f_headline = ImageFont.truetype(FONT_MONO_BOLD, 54 * scale)
    f_subcopy = ImageFont.truetype(FONT_SANS_REG, 26 * scale)
    f_pill = ImageFont.truetype(FONT_MONO_BOLD, 20 * scale)
    f_route = ImageFont.truetype(FONT_MONO_BOLD, 20 * scale)

    left = 72 * scale
    top_y = 66 * scale

    # Brand lockup: Holt mark + spaced HOLT wordmark + "by 0ttr" coral badge
    mark_size = 54 * scale
    draw_holt_mark(d, left, top_y, mark_size, scale=scale)

    wm_x = left + mark_size + 18 * scale
    wm_y = top_y + 11 * scale
    # Letter-spaced HOLT wordmark
    cur_x = wm_x
    for ch in "HOLT":
        d.text((cur_x, wm_y), ch, font=f_wordmark, fill=hex_to_rgba(MIST))
        bbox = d.textbbox((0, 0), ch, font=f_wordmark)
        cur_x += (bbox[2] - bbox[0]) + 8 * scale

    # "by 0ttr" coral badge
    badge_text = "by 0ttr"
    b_box = d.textbbox((0, 0), badge_text, font=f_badge)
    b_w = (b_box[2] - b_box[0]) + 22 * scale
    b_h = 32 * scale
    b_x = cur_x + 12 * scale
    b_y = top_y + 11 * scale
    d.rounded_rectangle(
        [b_x, b_y, b_x + b_w, b_y + b_h],
        radius=8 * scale,
        fill=hex_to_rgba(CORAL_BG),
        outline=hex_to_rgba(CORAL, 190),
        width=2 * scale,
    )
    d.text((b_x + 11 * scale, b_y + 5 * scale), badge_text, font=f_badge, fill=hex_to_rgba(CORAL_LIGHT))

    # Eyebrow
    eyebrow_y = 158 * scale
    d.text((left, eyebrow_y), spec.eyebrow, font=f_eyebrow, fill=hex_to_rgba(CYAN))

    # Headline (2 bold lines, high contrast, readable at small thumbnail sizes)
    hl_y = 204 * scale
    hl_step = 68 * scale
    for line in spec.headline:
        d.text((left, hl_y), line, font=f_headline, fill=hex_to_rgba(MIST))
        hl_y += hl_step

    # Subcopy
    sub_y = hl_y + 18 * scale
    sub_step = 36 * scale
    for line in spec.subcopy:
        d.text((left, sub_y), line, font=f_subcopy, fill=hex_to_rgba(MIST_SECONDARY))
        sub_y += sub_step

    # Bottom divider line
    div_y = 486 * scale
    d.line([left, div_y, w - left, div_y], fill=hex_to_rgba(BORDER), width=2 * scale)

    # Bottom pills
    pill_y = 512 * scale
    pill_h = 42 * scale
    px = left
    for pill in spec.pills:
        p_box = d.textbbox((0, 0), pill, font=f_pill)
        p_w = (p_box[2] - p_box[0]) + 28 * scale
        d.rounded_rectangle(
            [px, pill_y, px + p_w, pill_y + pill_h],
            radius=10 * scale,
            fill=hex_to_rgba(CYAN_BG),
            outline=hex_to_rgba(CYAN_DEEP),
            width=2 * scale,
        )
        d.text((px + 14 * scale, pill_y + 9 * scale), pill, font=f_pill, fill=hex_to_rgba(CYAN))
        px += p_w + 14 * scale

    # Route label bottom-right (or aligned below if tight)
    r_box = d.textbbox((0, 0), spec.route_label, font=f_route)
    r_w = r_box[2] - r_box[0]
    r_x = w - left - r_w
    # Ensure route label never overlaps pills
    if r_x < px + 16 * scale:
        # Place route label at top-right opposite brand lockup
        d.text((w - left - r_w, top_y + 15 * scale), spec.route_label, font=f_route, fill=hex_to_rgba(MUTED))
    else:
        d.text((r_x, pill_y + 9 * scale), spec.route_label, font=f_route, fill=hex_to_rgba(MUTED))

    # Downsample 2x -> 1200x630 with LANCZOS and save as optimized RGB PNG
    final_img = img.convert("RGB").resize((1200, 630), Image.Resampling.LANCZOS)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    final_img.save(out_path, format="PNG", optimize=True)


def generate_og_cards() -> list[Path]:
    OG_DIR.mkdir(parents=True, exist_ok=True)
    written: list[Path] = []
    for spec in OG_CARDS:
        out_path = OG_DIR / spec.filename
        render_og_card(spec, out_path)
        written.append(out_path)
    return written


def main() -> None:
    demos = generate_demos()
    cards = generate_og_cards()
    print("Generated SVG terminal walkthroughs:")
    for p in demos:
        print(f"  {p.relative_to(REPO_ROOT)} ({p.stat().st_size:,} bytes)")
    print("Generated 1200x630 Open Graph PNG cards:")
    for p in cards:
        print(f"  {p.relative_to(REPO_ROOT)} ({p.stat().st_size:,} bytes)")


if __name__ == "__main__":
    main()
