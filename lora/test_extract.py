#!/usr/bin/env python3
"""Stdlib-only unit and integration tests for the Holt LoRA consolidation suite."""

from __future__ import annotations

import json
import os
import sqlite3
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlparse

LORA_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(LORA_DIR))

import deploy_model  # noqa: E402
import extract_memories  # noqa: E402


class MockHoltState:
    def __init__(self, memories: list[dict], token: str = "secret-token", fail_analytics: bool = False):
        self.memories = {m["id"]: m for m in memories}
        self.ordered_ids = [m["id"] for m in memories]
        self.token = token
        self.fail_analytics = fail_analytics
        self.analytics_calls = 0
        self.index_offsets: list[int] = []
        self.batch_sizes: list[int] = []
        self.seen_callers: set[str] = set()
        self.no_track_headers: list[tuple[str, str | None]] = []


def _start_mock_holt(state: MockHoltState) -> tuple[ThreadingHTTPServer, str]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format, *args):  # noqa: A002
            return

        def _send_json(self, code: int, payload: dict) -> None:
            raw = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def _authorized(self) -> bool:
            if self.headers.get("Authorization") != f"Bearer {state.token}":
                self._send_json(401, {"error": "unauthorized"})
                return False
            caller = self.headers.get("X-Holt-Caller", "")
            if caller:
                state.seen_callers.add(caller)
            state.no_track_headers.append(
                (urlparse(self.path).path, self.headers.get("X-Holt-No-Track"))
            )
            return True

        def do_GET(self):  # noqa: N802
            if not self._authorized():
                return
            parsed = urlparse(self.path)
            qs = parse_qs(parsed.query)
            if parsed.path == "/analytics":
                state.analytics_calls += 1
                if state.fail_analytics:
                    self._send_json(500, {"error": "analytics unavailable"})
                    return
                candidates = sorted(
                    state.memories.values(),
                    key=lambda m: m.get("occurrence_count", 1) + m.get("access_count", 0),
                    reverse=True,
                )
                self._send_json(
                    200,
                    {
                        "total_memories": len(state.memories),
                        "lora_candidates": [
                            {
                                "id": m["id"],
                                "occurrence_count": m.get("occurrence_count", 1),
                                "access_count": m.get("access_count", 0),
                                "priority_score": m.get("occurrence_count", 1)
                                + m.get("access_count", 0),
                            }
                            for m in candidates
                        ],
                        "top_occurrences": [],
                    },
                )
                return

            if parsed.path == "/memories/index":
                limit = int(qs.get("limit", ["50"])[0])
                offset = int(qs.get("offset", ["0"])[0])
                bucket = qs.get("bucket", [""])[0]
                scope = qs.get("scope", [""])[0]
                state.index_offsets.append(offset)
                filtered = [
                    state.memories[mid]
                    for mid in state.ordered_ids
                    if (not bucket or state.memories[mid]["bucket"] == bucket)
                    and (not scope or state.memories[mid]["scope"] == scope)
                ]
                page = filtered[offset : offset + limit]
                self._send_json(
                    200,
                    {
                        "total": len(filtered),
                        "count": len(page),
                        "offset": offset,
                        "limit": limit,
                        "items": [{"id": m["id"], "title": m["title"]} for m in page],
                    },
                )
                return

            self._send_json(404, {"error": "not found"})

        def do_POST(self):  # noqa: N802
            if not self._authorized():
                return
            if self.path == "/memories/batch":
                length = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(length).decode("utf-8"))
                ids = body.get("ids", [])
                state.batch_sizes.append(len(ids))
                found = [dict(state.memories[mid]) for mid in ids if mid in state.memories]
                missing = [mid for mid in ids if mid not in state.memories]
                self._send_json(
                    200,
                    {"count": len(found), "memories": found, "missing": missing},
                )
                return
            self._send_json(404, {"error": "not found"})

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    host, port = server.server_address
    return server, f"http://{host}:{port}"


class ExtractMemoriesTests(unittest.TestCase):
    def test_strip_frontmatter(self):
        with_fm = "---\ntitle: Demo\ntags: [a, b]\n---\n\nBody text\n\n---\n\nFooter rule"
        self.assertEqual(
            extract_memories.strip_frontmatter(with_fm),
            "Body text\n\n---\n\nFooter rule",
        )
        plain = "No frontmatter here.\n---\nStill kept."
        self.assertEqual(extract_memories.strip_frontmatter(plain), plain)
        self.assertEqual(extract_memories.strip_frontmatter(""), "")

    def test_generate_pairs_with_sections_and_boost(self):
        mem = {
            "id": "m1",
            "bucket": "team",
            "scope": "backend",
            "title": "Database Guide",
            "content": (
                "---\nauthor: ops\n---\n"
                "Always enable WAL mode for concurrent SQLite readers.\n\n"
                "## Checkpoints\n"
                "Run PRAGMA wal_checkpoint(TRUNCATE) during maintenance windows to reclaim disk space."
            ),
            "tags": ["sqlite", "wal"],
            "occurrence_count": 4,
            "access_count": 3,
        }
        custom_prompt = "Custom memory assistant prompt."
        pairs = extract_memories.generate_pairs_for_memory(
            mem,
            system_prompt=custom_prompt,
            boost_level=2,
        )
        kinds = [p["metadata"]["kind"] for p in pairs]
        self.assertEqual(
            kinds,
            ["primary", "scoped", "tagged", "section", "reinforcement", "reinforcement"],
        )
        for pair in pairs:
            self.assertEqual(pair["messages"][0], {"role": "system", "content": custom_prompt})
            self.assertNotIn("author: ops", pair["messages"][2]["content"])

        # Blank content yields no pairs.
        self.assertEqual(
            extract_memories.generate_pairs_for_memory(
                {"id": "empty", "title": "Empty", "content": "---\nk: v\n---\n  "}
            ),
            [],
        )

    def test_extract_from_sqlite_v2_and_legacy_v1(self):
        with tempfile.TemporaryDirectory() as tmp:
            v2_db = Path(tmp) / "v2.db"
            conn = sqlite3.connect(v2_db)
            conn.execute(
                """CREATE TABLE memories (
                    id TEXT PRIMARY KEY, bucket TEXT, scope TEXT, title TEXT,
                    content TEXT, tags_json TEXT, source_harness TEXT,
                    occurrence_count INTEGER, access_count INTEGER,
                    created_at TEXT, updated_at TEXT
                )"""
            )
            conn.execute(
                "INSERT INTO memories VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    "id-1",
                    "team",
                    "infra",
                    "Deploy Rule",
                    "---\ntemp: 1\n---\nRun migrations before swapping the service binary.",
                    json.dumps(["deploy"]),
                    "cli",
                    3,
                    2,
                    "2026-01-01T00:00:00Z",
                    "2026-01-02T00:00:00Z",
                ),
            )
            conn.execute(
                "INSERT INTO memories VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    "id-2",
                    "personal",
                    "global",
                    "Editor Tip",
                    "Use quick-open for navigation.",
                    json.dumps([]),
                    "cli",
                    1,
                    0,
                    "2026-01-01T00:00:00Z",
                    "2026-01-01T00:00:00Z",
                ),
            )
            conn.commit()
            conn.close()

            out_dir = Path(tmp) / "out_v2"
            stats = extract_memories.extract_memories(
                output_dir=out_dir,
                db_path=str(v2_db),
                bucket="team",
                analytics_boost=True,
            )
            self.assertEqual(stats["source"]["source"], "sqlite")
            self.assertEqual(stats["memories_count"], 1)
            self.assertEqual(stats["boosted_memories"], 1)
            self.assertGreater(stats["reinforcement_pairs"], 0)
            lines = (out_dir / "training_pairs.jsonl").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), stats["pairs_count"])
            saved_stats = json.loads((out_dir / "stats.json").read_text(encoding="utf-8"))
            self.assertEqual(saved_stats["pairs_count"], stats["pairs_count"])

            # Legacy v1 schema (no occurrence_count or access_count columns).
            v1_db = Path(tmp) / "v1.db"
            conn = sqlite3.connect(v1_db)
            conn.execute(
                """CREATE TABLE memories (
                    id TEXT PRIMARY KEY, bucket TEXT, scope TEXT, title TEXT,
                    content TEXT, tags_json TEXT, source_harness TEXT,
                    created_at TEXT, updated_at TEXT
                )"""
            )
            conn.execute(
                "INSERT INTO memories VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
                (
                    "legacy-1",
                    "team",
                    "global",
                    "Legacy Fact",
                    "Old database rows still extract cleanly.",
                    json.dumps(["legacy"]),
                    "cli",
                    "2025-01-01T00:00:00Z",
                    "2025-01-01T00:00:00Z",
                ),
            )
            conn.commit()
            conn.close()

            out_v1 = Path(tmp) / "out_v1"
            stats_v1 = extract_memories.extract_memories(
                output_dir=out_v1,
                db_path=str(v1_db),
                analytics_boost=True,
            )
            self.assertEqual(stats_v1["memories_count"], 1)
            self.assertEqual(stats_v1["reinforcement_pairs"], 0)

    def test_extract_from_http_pagination_batching_and_boost(self):
        # 215 memories forces 2 index pages (200 + 15) and 5 batch calls (<= 50 each).
        memories = []
        for i in range(215):
            occ = 4 if i == 0 else 1
            acc = 5 if i == 0 else 0
            memories.append(
                {
                    "id": f"mem-{i:03d}",
                    "bucket": "team",
                    "scope": "global",
                    "title": f"Fact {i}",
                    "content": f"Stored reference fact number {i}.",
                    "tags": [],
                    "source_harness": "seed",
                    "occurrence_count": occ,
                    "access_count": acc,
                }
            )
        state = MockHoltState(memories, token="http-tok")
        server, base_url = _start_mock_holt(state)
        self.addCleanup(server.shutdown)
        self.addCleanup(server.server_close)

        with tempfile.TemporaryDirectory() as tmp:
            tok_file = Path(tmp) / "holt.tok"
            tok_file.write_text("http-tok\n", encoding="utf-8")

            boosted_out = Path(tmp) / "boosted"
            boosted_stats = extract_memories.extract_memories(
                output_dir=boosted_out,
                url=base_url,
                token_file=str(tok_file),
                analytics_boost=True,
            )
            self.assertEqual(boosted_stats["source"]["source"], "http")
            self.assertTrue(boosted_stats["source"]["analytics_fetched"])
            self.assertEqual(state.analytics_calls, 1)
            self.assertEqual(state.index_offsets, [0, 200])
            self.assertEqual(state.batch_sizes, [50, 50, 50, 50, 15])
            self.assertIn("lora-extract", state.seen_callers)
            self.assertTrue(state.no_track_headers)
            for req_path, no_track in state.no_track_headers:
                self.assertEqual(
                    no_track,
                    "1",
                    f"expected X-Holt-No-Track: 1 on {req_path}, got {no_track!r}",
                )
            self.assertEqual(boosted_stats["memories_count"], 215)
            self.assertEqual(boosted_stats["boosted_memories"], 1)
            self.assertEqual(boosted_stats["reinforcement_pairs"], 3)

            plain_out = Path(tmp) / "plain"
            plain_stats = extract_memories.extract_memories(
                output_dir=plain_out,
                url=base_url,
                token="http-tok",
                analytics_boost=False,
            )
            self.assertEqual(state.analytics_calls, 1)
            self.assertEqual(plain_stats["boosted_memories"], 0)
            self.assertEqual(plain_stats["reinforcement_pairs"], 0)
            self.assertLess(plain_stats["pairs_count"], boosted_stats["pairs_count"])

    def test_extract_http_tolerates_analytics_failure(self):
        state = MockHoltState(
            [
                {
                    "id": "mem-1",
                    "bucket": "team",
                    "scope": "global",
                    "title": "Only Fact",
                    "content": "Still extracted when analytics returns 500.",
                    "tags": ["resilience"],
                    "source_harness": "seed",
                    "occurrence_count": 2,
                    "access_count": 0,
                }
            ],
            token="tok",
            fail_analytics=True,
        )
        server, base_url = _start_mock_holt(state)
        self.addCleanup(server.shutdown)
        self.addCleanup(server.server_close)

        with tempfile.TemporaryDirectory() as tmp:
            stats = extract_memories.extract_memories(
                output_dir=Path(tmp) / "out",
                url=base_url,
                token="tok",
                analytics_boost=True,
            )
            self.assertFalse(stats["source"]["analytics_fetched"])
            self.assertEqual(stats["memories_count"], 1)
            self.assertEqual(stats["reinforcement_pairs"], 1)


class DeployModelHelperTests(unittest.TestCase):
    def test_build_ollama_modelfile(self):
        content = deploy_model.build_ollama_modelfile(
            "/models/holt-memory-q4_k_m.gguf",
            context_length=32768,
            system_prompt="Answer concisely.",
        )
        self.assertIn("FROM /models/holt-memory-q4_k_m.gguf", content)
        self.assertIn("PARAMETER num_ctx 32768", content)
        self.assertIn('SYSTEM """Answer concisely."""', content)

    def test_verify_chat_completions(self):
        captured: dict = {}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):  # noqa: A002
                return

            def do_POST(self):  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                captured["auth"] = self.headers.get("Authorization")
                captured["path"] = self.path
                captured["body"] = json.loads(self.rfile.read(length).decode("utf-8"))
                raw = json.dumps(
                    {
                        "model": captured["body"]["model"],
                        "choices": [{"message": {"content": "OK"}}],
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.shutdown)
        self.addCleanup(server.server_close)
        host, port = server.server_address

        res = deploy_model.verify_chat_completions(
            f"http://{host}:{port}/v1/chat/completions",
            "holt-memory",
            api_key="probe-key",
        )
        self.assertTrue(res["ok"])
        self.assertEqual(res["reply"], "OK")
        self.assertEqual(captured["auth"], "Bearer probe-key")
        self.assertEqual(captured["path"], "/v1/chat/completions")
        self.assertEqual(captured["body"]["model"], "holt-memory")


if __name__ == "__main__":
    unittest.main()
