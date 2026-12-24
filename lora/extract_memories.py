#!/usr/bin/env python3
"""Extract memories from Holt (HTTP API or SQLite fallback) into chat SFT pairs.

Stdlib only. Outputs `training_pairs.jsonl` and `stats.json` into OUTPUT_DIR.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sqlite3
import sys
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

DEFAULT_SYSTEM_PROMPT = (
    "You are a memory-augmented assistant with deep knowledge of the team, "
    "its infrastructure, conventions, and preferences. Answer questions "
    "accurately based on what you know."
)
DEFAULT_DB_PATH = "~/.memory-service/memory.db"
DEFAULT_OUTPUT_DIR = "./lora_data"
DEFAULT_CALLER = "lora-extract"
INDEX_PAGE_SIZE = 200
BATCH_SIZE = 50
HTTP_TIMEOUT = 30.0

_FRONTMATTER_RE = re.compile(r"\A---\r?\n.*?\r?\n---(?:\r?\n|\Z)", re.DOTALL)
_SECTION_RE = re.compile(r"^#{2,3}\s+(.+?)\s*$", re.MULTILINE)


def _first_env(*names: str, default: str = "") -> str:
    for name in names:
        val = os.environ.get(name, "").strip()
        if val:
            return val
    return default


def _env_bool(name: str, default: bool = True) -> bool:
    raw = os.environ.get(name)
    if raw is None or raw.strip() == "":
        return default
    return raw.strip().lower() not in {"0", "false", "no", "off"}


def _resolve_token(
    token: str | None = None,
    token_file: str | None = None,
) -> str:
    if token and token.strip():
        return token.strip()
    env_tok = _first_env("HOLT_TOKEN", "MEMORY_SERVICE_TOKEN")
    if env_tok:
        return env_tok
    path = (token_file or "").strip() or _first_env(
        "HOLT_TOKEN_FILE",
        "MEMORY_SERVICE_TOKEN_FILE",
    )
    if path:
        resolved = Path(os.path.expanduser(path))
        return resolved.read_text(encoding="utf-8").strip()
    return ""


def strip_frontmatter(text: str) -> str:
    """Remove a leading YAML frontmatter block while preserving internal rules."""
    if not text:
        return ""
    cleaned = _FRONTMATTER_RE.sub("", text.lstrip("\ufeff"), count=1)
    return cleaned.strip()


def _http_json(
    method: str,
    url: str,
    token: str,
    caller: str,
    body: dict[str, Any] | None = None,
    timeout: float = HTTP_TIMEOUT,
) -> dict[str, Any]:
    headers = {
        "X-Holt-Caller": caller,
        "X-Holt-No-Track": "1",
    }
    if token:
        headers["Authorization"] = f"Bearer {token}"
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8"))


def fetch_memories_http(
    base_url: str,
    token: str,
    *,
    bucket: str | None = None,
    scope: str | None = None,
    analytics_boost: bool = True,
    caller: str = DEFAULT_CALLER,
    timeout: float = HTTP_TIMEOUT,
) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    """Fetch memories via /analytics, paginated /memories/index, and /memories/batch."""
    base = base_url.rstrip("/")
    analytics_by_id: dict[str, dict[str, int]] = {}
    analytics_fetched = False

    if analytics_boost:
        params: dict[str, Any] = {"limit": 100}
        if bucket:
            params["bucket"] = bucket
        if scope:
            params["scope"] = scope
        analytics_url = f"{base}/analytics?{urllib.parse.urlencode(params)}"
        try:
            payload = _http_json("GET", analytics_url, token, caller, timeout=timeout)
            analytics_fetched = True
            for item in payload.get("lora_candidates", []):
                mid = str(item.get("id", "")).strip()
                if not mid:
                    continue
                analytics_by_id[mid] = {
                    "occurrence_count": int(item.get("occurrence_count", 1) or 1),
                    "access_count": int(item.get("access_count", 0) or 0),
                    "priority_score": int(item.get("priority_score", 0) or 0),
                }
            for item in payload.get("top_occurrences", []):
                mid = str(item.get("id", "")).strip()
                if not mid:
                    continue
                entry = analytics_by_id.setdefault(
                    mid,
                    {"occurrence_count": 1, "access_count": 0, "priority_score": 0},
                )
                entry["occurrence_count"] = max(
                    entry["occurrence_count"],
                    int(item.get("occurrence_count", 1) or 1),
                )
                entry["access_count"] = max(
                    entry["access_count"],
                    int(item.get("access_count", 0) or 0),
                )
        except (urllib.error.URLError, OSError, ValueError) as exc:
            if hasattr(exc, "close"):
                exc.close()
            print(f"warning: failed to fetch /analytics: {exc}", file=sys.stderr)

    all_ids: list[str] = []
    offset = 0
    while True:
        params = {"limit": INDEX_PAGE_SIZE, "offset": offset}
        if bucket:
            params["bucket"] = bucket
        if scope:
            params["scope"] = scope
        index_url = f"{base}/memories/index?{urllib.parse.urlencode(params)}"
        page = _http_json("GET", index_url, token, caller, timeout=timeout)
        items = page.get("items") or []
        if not items:
            break
        for item in items:
            mid = str(item.get("id", "")).strip()
            if mid:
                all_ids.append(mid)
        total = int(page.get("total", len(all_ids)) or 0)
        offset += len(items)
        if offset >= total:
            break

    # Deduplicate IDs while preserving order.
    seen: set[str] = set()
    unique_ids: list[str] = []
    for mid in all_ids:
        if mid not in seen:
            seen.add(mid)
            unique_ids.append(mid)

    memories: list[dict[str, Any]] = []
    for start in range(0, len(unique_ids), BATCH_SIZE):
        chunk = unique_ids[start : start + BATCH_SIZE]
        batch_url = f"{base}/memories/batch"
        resp = _http_json("POST", batch_url, token, caller, {"ids": chunk}, timeout=timeout)
        for mem in resp.get("memories") or []:
            mid = str(mem.get("id", "")).strip()
            if mid in analytics_by_id:
                boost = analytics_by_id[mid]
                mem["occurrence_count"] = max(
                    int(mem.get("occurrence_count", 1) or 1),
                    boost["occurrence_count"],
                )
                mem["access_count"] = max(
                    int(mem.get("access_count", 0) or 0),
                    boost["access_count"],
                )
                mem["priority_score"] = boost["priority_score"]
            else:
                mem.setdefault("occurrence_count", 1)
                mem.setdefault("access_count", 0)
                mem.setdefault(
                    "priority_score",
                    int(mem.get("occurrence_count", 1) or 1)
                    + int(mem.get("access_count", 0) or 0),
                )
            memories.append(mem)

    meta = {
        "source": "http",
        "url": base,
        "analytics_fetched": analytics_fetched,
        "analytics_candidates": len(analytics_by_id),
        "batch_size": BATCH_SIZE,
    }
    return memories, meta


def fetch_memories_sqlite(
    db_path: str,
    *,
    bucket: str | None = None,
    scope: str | None = None,
) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    """Read memories directly from a Holt SQLite database (v1 or v2 schema)."""
    resolved = os.path.expanduser(db_path)
    if not os.path.isfile(resolved):
        raise FileNotFoundError(f"SQLite database not found: {resolved}")

    conn = sqlite3.connect(f"file:{resolved}?mode=ro", uri=True)
    conn.row_factory = sqlite3.Row
    try:
        cols = {
            row["name"]
            for row in conn.execute("PRAGMA table_info(memories)").fetchall()
        }
        has_occ = "occurrence_count" in cols
        has_acc = "access_count" in cols

        select_cols = [
            "id",
            "bucket",
            "scope",
            "title",
            "content",
            "tags_json",
            "source_harness",
            "occurrence_count" if has_occ else "1 AS occurrence_count",
            "access_count" if has_acc else "0 AS access_count",
            "created_at",
            "updated_at",
        ]
        clauses: list[str] = []
        params: list[Any] = []
        if bucket:
            clauses.append("bucket = ?")
            params.append(bucket)
        if scope:
            clauses.append("scope = ?")
            params.append(scope)
        where = f" WHERE {' AND '.join(clauses)}" if clauses else ""
        sql = f"SELECT {', '.join(select_cols)} FROM memories{where} ORDER BY updated_at DESC"

        memories: list[dict[str, Any]] = []
        for row in conn.execute(sql, params).fetchall():
            try:
                tags = json.loads(row["tags_json"] or "[]")
                if not isinstance(tags, list):
                    tags = []
            except ValueError:
                tags = []
            occ = int(row["occurrence_count"] or 1)
            acc = int(row["access_count"] or 0)
            memories.append(
                {
                    "id": row["id"],
                    "bucket": row["bucket"],
                    "scope": row["scope"],
                    "title": row["title"],
                    "content": row["content"],
                    "tags": tags,
                    "source_harness": row["source_harness"],
                    "occurrence_count": occ,
                    "access_count": acc,
                    "priority_score": occ + acc,
                    "created_at": row["created_at"],
                    "updated_at": row["updated_at"],
                }
            )
    finally:
        conn.close()

    return memories, {"source": "sqlite", "db_path": resolved}


def compute_boost_level(
    memory: dict[str, Any],
    *,
    analytics_boost: bool = True,
    min_occurrences: int = 2,
    max_extra: int = 3,
) -> int:
    """Return number of extra reinforcement Q&A pairs for a memory."""
    if not analytics_boost or max_extra <= 0:
        return 0
    occ = int(memory.get("occurrence_count", 1) or 1)
    priority = int(memory.get("priority_score", occ) or occ)
    if occ < min_occurrences and priority < (min_occurrences * 2):
        return 0
    occ_extra = occ - min_occurrences + 1 if occ >= min_occurrences else 0
    prio_extra = 1 if priority >= (min_occurrences * 2) else 0
    return min(max_extra, max(1, occ_extra, prio_extra))


def _extract_sections(content: str) -> list[tuple[str, str]]:
    matches = list(_SECTION_RE.finditer(content))
    if not matches:
        return []
    sections: list[tuple[str, str]] = []
    for idx, match in enumerate(matches):
        heading = match.group(1).strip()
        start = match.end()
        end = matches[idx + 1].start() if idx + 1 < len(matches) else len(content)
        body = content[start:end].strip()
        if heading and len(body) >= 40:
            sections.append((heading, body))
    return sections


def _make_record(
    system_prompt: str,
    user_text: str,
    assistant_text: str,
    memory: dict[str, Any],
    kind: str,
) -> dict[str, Any]:
    return {
        "messages": [
            {"role": "system", "content": system_prompt},
            {"role": "user", "content": user_text},
            {"role": "assistant", "content": assistant_text},
        ],
        "metadata": {
            "memory_id": str(memory.get("id", "")),
            "bucket": str(memory.get("bucket", "")),
            "scope": str(memory.get("scope", "global")),
            "kind": kind,
            "occurrence_count": int(memory.get("occurrence_count", 1) or 1),
            "access_count": int(memory.get("access_count", 0) or 0),
        },
    }


def generate_pairs_for_memory(
    memory: dict[str, Any],
    system_prompt: str = DEFAULT_SYSTEM_PROMPT,
    boost_level: int = 0,
) -> list[dict[str, Any]]:
    """Generate chat-format SFT training pairs for one Holt memory record."""
    title = str(memory.get("title", "")).strip()
    content = strip_frontmatter(str(memory.get("content", "")))
    if not title or not content:
        return []

    scope = str(memory.get("scope", "global")).strip() or "global"
    tags_raw = memory.get("tags") or []
    tags = [str(t).strip() for t in tags_raw if str(t).strip()]

    pairs: list[dict[str, Any]] = [
        _make_record(
            system_prompt,
            f"What do you know about {title}?",
            content,
            memory,
            "primary",
        )
    ]

    if scope != "global":
        pairs.append(
            _make_record(
                system_prompt,
                f"In the {scope} scope, what are the notes for {title}?",
                content,
                memory,
                "scoped",
            )
        )

    if tags:
        tag_label = ", ".join(tags[:5])
        pairs.append(
            _make_record(
                system_prompt,
                f"Recall details about {title} (topics: {tag_label}).",
                content,
                memory,
                "tagged",
            )
        )

    for heading, section_body in _extract_sections(content):
        pairs.append(
            _make_record(
                system_prompt,
                f"Under {title}, explain {heading}.",
                section_body,
                memory,
                "section",
            )
        )

    reinforcement_templates = [
        f"Summarize the established facts regarding {title}.",
        f"Remind me of the key details for {title}.",
        f"What guidance or reference information is recorded for {title}?",
        f"Provide the stored reference for {title}.",
    ]
    for i in range(max(0, boost_level)):
        prompt = reinforcement_templates[i % len(reinforcement_templates)]
        pairs.append(
            _make_record(
                system_prompt,
                prompt,
                content,
                memory,
                "reinforcement",
            )
        )

    return pairs


def extract_memories(
    *,
    output_dir: str | Path = DEFAULT_OUTPUT_DIR,
    url: str | None = None,
    token: str | None = None,
    token_file: str | None = None,
    db_path: str | None = None,
    bucket: str | None = None,
    scope: str | None = None,
    system_prompt: str = DEFAULT_SYSTEM_PROMPT,
    analytics_boost: bool = True,
    min_occurrences: int = 2,
    max_extra: int = 3,
    caller: str = DEFAULT_CALLER,
) -> dict[str, Any]:
    """Fetch memories, generate chat SFT pairs, and write JSONL + stats.json."""
    if db_path:
        memories, source_meta = fetch_memories_sqlite(db_path, bucket=bucket, scope=scope)
    elif url:
        resolved_token = _resolve_token(token=token, token_file=token_file)
        memories, source_meta = fetch_memories_http(
            url,
            resolved_token,
            bucket=bucket,
            scope=scope,
            analytics_boost=analytics_boost,
            caller=caller,
        )
    else:
        fallback_db = _first_env("HOLT_DB", "MEMORY_DB", "MEMORY_SERVICE_DB", default=DEFAULT_DB_PATH)
        memories, source_meta = fetch_memories_sqlite(fallback_db, bucket=bucket, scope=scope)

    all_pairs: list[dict[str, Any]] = []
    boosted_memories = 0
    reinforcement_pairs = 0
    by_bucket: dict[str, int] = {}
    by_scope: dict[str, int] = {}
    by_kind: dict[str, int] = {}

    for mem in memories:
        b = str(mem.get("bucket", "unknown"))
        sc = str(mem.get("scope", "global"))
        by_bucket[b] = by_bucket.get(b, 0) + 1
        by_scope[sc] = by_scope.get(sc, 0) + 1

        boost_level = compute_boost_level(
            mem,
            analytics_boost=analytics_boost,
            min_occurrences=min_occurrences,
            max_extra=max_extra,
        )
        if boost_level > 0:
            boosted_memories += 1
        pairs = generate_pairs_for_memory(
            mem,
            system_prompt=system_prompt,
            boost_level=boost_level,
        )
        for pair in pairs:
            kind = pair["metadata"]["kind"]
            by_kind[kind] = by_kind.get(kind, 0) + 1
            if kind == "reinforcement":
                reinforcement_pairs += 1
        all_pairs.extend(pairs)

    out_path = Path(os.path.expanduser(str(output_dir)))
    out_path.mkdir(parents=True, exist_ok=True)
    pairs_file = out_path / "training_pairs.jsonl"
    stats_file = out_path / "stats.json"

    with pairs_file.open("w", encoding="utf-8") as fh:
        for record in all_pairs:
            fh.write(json.dumps(record, ensure_ascii=False) + "\n")

    stats = {
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "source": source_meta,
        "memories_count": len(memories),
        "pairs_count": len(all_pairs),
        "analytics_boost": analytics_boost,
        "boosted_memories": boosted_memories,
        "reinforcement_pairs": reinforcement_pairs,
        "by_bucket": by_bucket,
        "by_scope": by_scope,
        "by_kind": by_kind,
        "output_file": str(pairs_file),
    }
    stats_file.write_text(json.dumps(stats, indent=2) + "\n", encoding="utf-8")
    return stats


def _parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Extract Holt memories into LoRA SFT pairs.")
    parser.add_argument("--url", default=None, help="Holt HTTP base URL")
    parser.add_argument("--token", default=None, help="Bearer token for Holt HTTP API")
    parser.add_argument("--token-file", default=None, help="Path to Holt bearer token file")
    parser.add_argument("--db", default=None, help="Force direct SQLite extraction from this path")
    parser.add_argument("--bucket", default=_first_env("LORA_BUCKET") or None, help="Filter bucket")
    parser.add_argument("--scope", default=_first_env("LORA_SCOPE") or None, help="Filter scope")
    parser.add_argument(
        "--output-dir",
        default=_first_env("OUTPUT_DIR", "DATA_DIR", default=DEFAULT_OUTPUT_DIR),
        help="Output directory for training_pairs.jsonl and stats.json",
    )
    parser.add_argument(
        "--system-prompt",
        default=_first_env("LORA_SYSTEM_PROMPT", default=DEFAULT_SYSTEM_PROMPT),
        help="System prompt included in every chat example",
    )
    boost_group = parser.add_mutually_exclusive_group()
    boost_group.add_argument(
        "--analytics-boost",
        dest="analytics_boost",
        action="store_true",
        default=_env_bool("LORA_ANALYTICS_BOOST", True),
        help="Add extra reinforcement pairs for high-occurrence memories",
    )
    boost_group.add_argument(
        "--no-analytics-boost",
        dest="analytics_boost",
        action="store_false",
        help="Disable analytics-based reinforcement pairs",
    )
    parser.add_argument(
        "--min-occurrences",
        type=int,
        default=int(_first_env("LORA_BOOST_MIN_OCCURRENCES", default="2")),
        help="Minimum occurrence_count before reinforcement pairs are added",
    )
    parser.add_argument(
        "--max-extra",
        type=int,
        default=int(_first_env("LORA_BOOST_MAX_EXTRA", default="3")),
        help="Maximum extra reinforcement pairs per memory",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = _parse_args(argv)
    url = args.url if args.url is not None else (_first_env("HOLT_URL", "MEMORY_SERVICE_URL") or None)
    caller = _first_env("HOLT_CALLER", default=DEFAULT_CALLER)

    stats = extract_memories(
        output_dir=args.output_dir,
        url=None if args.db else url,
        token=args.token,
        token_file=args.token_file,
        db_path=args.db,
        bucket=args.bucket,
        scope=args.scope,
        system_prompt=args.system_prompt,
        analytics_boost=args.analytics_boost,
        min_occurrences=args.min_occurrences,
        max_extra=args.max_extra,
        caller=caller,
    )
    print(json.dumps(stats, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
