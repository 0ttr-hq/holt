#!/usr/bin/env python3
"""Unit and HTTP integration tests for Global Shared Memory Service v0."""

from __future__ import annotations

import json
import os
import socket
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer
from typing import Any

# Ensure sibling server.py is importable regardless of working directory.
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from server import (  # noqa: E402
    MemoryHTTPServer,
    MemoryStore,
    OllamaEmbedder,
    build_fts_query,
    cosine_similarity,
)


def _mock_vector_for_text(text: str) -> list[float]:
    """Deterministic 4D semantic vector mapping for tests.

    Dimension 0: database / sqlite / storage concepts
    Dimension 1: deploy / infrastructure / terraform concepts
    Dimension 2: thai / language / phonics concepts
    Dimension 3: billing / finance / invoice concepts
    """
    lower = text.lower()
    vec = [0.05, 0.05, 0.05, 0.05]
    if any(w in lower for w in ("sqlite", "database", "storage", "fts5", "index", "sql")):
        vec[0] += 1.0
    if any(w in lower for w in ("deploy", "terraform", "infra", "server", "vps", "docker")):
        vec[1] += 1.0
    if any(w in lower for w in ("thai", "tone", "phonics", "pronunciation", "speech")):
        vec[2] += 1.0
    if any(w in lower for w in ("invoice", "billing", "revenue", "stripe", "budget")):
        vec[3] += 1.0
    return vec


class _MockOllamaHandler(BaseHTTPRequestHandler):
    def log_message(self, format: str, *args: Any) -> None:  # noqa: A003
        return

    def do_POST(self) -> None:  # noqa: N802
        if self.path != "/api/embed":
            self.send_response(404)
            self.end_headers()
            return
        length = int(self.headers.get("Content-Length", "0"))
        payload = json.loads(self.rfile.read(length).decode("utf-8"))
        text = str(payload.get("input", ""))
        vec = _mock_vector_for_text(text)
        body = json.dumps({"model": payload.get("model"), "embeddings": [vec]}).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def _find_unused_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


class TestMathAndHelpers(unittest.TestCase):
    def test_cosine_similarity(self) -> None:
        self.assertAlmostEqual(cosine_similarity([1.0, 0.0], [1.0, 0.0]), 1.0)
        self.assertAlmostEqual(cosine_similarity([1.0, 0.0], [0.0, 1.0]), 0.0)
        self.assertAlmostEqual(cosine_similarity([1.0, 0.0], [-1.0, 0.0]), -1.0)
        self.assertEqual(cosine_similarity([0.0, 0.0], [1.0, 1.0]), 0.0)
        self.assertEqual(cosine_similarity([1.0], [1.0, 2.0]), 0.0)

    def test_build_fts_query_sanitizes_punctuation(self) -> None:
        q = build_fts_query("thai-speaking-lab: OR NOT (test)")
        self.assertEqual(q, '"thai" OR "speaking" OR "lab" OR "OR" OR "NOT" OR "test"')
        self.assertEqual(build_fts_query("   !!!   "), "")


class TestMemoryServiceHTTP(unittest.TestCase):
    def setUp(self) -> None:
        self.token = "test-secret-token-12345"
        self.tempdir = tempfile.TemporaryDirectory()
        self.db_path = os.path.join(self.tempdir.name, "test_memory.db")

        self.ollama_server = HTTPServer(("127.0.0.1", 0), _MockOllamaHandler)
        self.ollama_port = self.ollama_server.server_address[1]
        self.ollama_thread = threading.Thread(
            target=self.ollama_server.serve_forever,
            kwargs={"poll_interval": 0.05},
            daemon=True,
        )
        self.ollama_thread.start()

        embedder = OllamaEmbedder(
            url=f"http://127.0.0.1:{self.ollama_port}/api/embed",
            model="nomic-embed-text",
            timeout=2.0,
        )
        self.store = MemoryStore(db_path=self.db_path, embedder=embedder)
        self.http_server = MemoryHTTPServer(("127.0.0.1", 0), store=self.store, auth_token=self.token)
        self.port = self.http_server.server_address[1]
        self.server_thread = threading.Thread(
            target=self.http_server.serve_forever,
            kwargs={"poll_interval": 0.05},
            daemon=True,
        )
        self.server_thread.start()

    def tearDown(self) -> None:
        self.http_server.shutdown()
        self.http_server.server_close()
        self.store.close()
        self.ollama_server.shutdown()
        self.ollama_server.server_close()
        self.tempdir.cleanup()

    def _request(
        self,
        method: str,
        path: str,
        body: dict[str, Any] | None = None,
        token: str | None = None,
        include_auth: bool = True,
    ) -> tuple[int, dict[str, Any]]:
        url = f"http://127.0.0.1:{self.port}{path}"
        headers: dict[str, str] = {}
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        if include_auth:
            tok = self.token if token is None else token
            headers["Authorization"] = f"Bearer {tok}"

        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=5.0) as resp:
                return resp.status, json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as err:
            try:
                return err.code, json.loads(err.read().decode("utf-8"))
            finally:
                err.close()

    def test_healthz_unauthenticated(self) -> None:
        status, data = self._request("GET", "/healthz", include_auth=False)
        self.assertEqual(status, 200)
        self.assertEqual(data["status"], "ok")
        self.assertEqual(data["memories_count"], 0)

    def test_auth_rejection(self) -> None:
        # Missing Authorization header
        status, _ = self._request(
            "POST",
            "/memories",
            body={"bucket": "team", "scope": "otterpilot", "title": "T", "content": "C"},
            include_auth=False,
        )
        self.assertEqual(status, 401)

        # Wrong token on search
        status, _ = self._request("GET", "/memories/search?q=test", token="wrong-token")
        self.assertEqual(status, 401)

        # Wrong token on delete
        status, _ = self._request("DELETE", "/memories/nonexistent", token="wrong-token")
        self.assertEqual(status, 401)

    def test_validation_errors(self) -> None:
        status, data = self._request(
            "POST",
            "/memories",
            body={"bucket": "public", "scope": "global", "title": "Bad", "content": "Bucket"},
        )
        self.assertEqual(status, 400)
        self.assertIn("bucket", data["error"])

        status, _ = self._request("GET", "/memories/search?q=hi&bucket=invalid")
        self.assertEqual(status, 400)

    def test_personal_vs_team_bucket_isolation_and_scope(self) -> None:
        s1, _ = self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-personal-1",
                "bucket": "personal",
                "scope": "global",
                "title": "Personal sqlite note",
                "content": "Prefer WAL mode for personal sqlite notes.",
                "tags": ["sqlite", "prefs"],
                "source_harness": "claude",
            },
        )
        self.assertEqual(s1, 201)

        s2, _ = self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-team-1",
                "bucket": "team",
                "scope": "otterpilot",
                "title": "Team sqlite runbook",
                "content": "Otterpilot uses sqlite FTS5 for shared memory.",
                "tags": ["sqlite", "ops"],
                "source_harness": "hermes",
            },
        )
        self.assertEqual(s2, 201)

        s3, _ = self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-team-2",
                "bucket": "team",
                "scope": "thai-speaking-lab",
                "title": "Thai tone drill",
                "content": "Practice falling and rising tones with sqlite drill logs.",
                "tags": ["thai", "phonics"],
                "source_harness": "codex",
            },
        )
        self.assertEqual(s3, 201)

        # Personal bucket only sees personal memory
        status, res_personal = self._request("GET", "/memories/search?q=sqlite&bucket=personal")
        self.assertEqual(status, 200)
        self.assertEqual([r["id"] for r in res_personal["results"]], ["mem-personal-1"])

        # Team bucket only sees team memories
        status, res_team = self._request("GET", "/memories/search?q=sqlite&bucket=team")
        self.assertEqual(status, 200)
        team_ids = {r["id"] for r in res_team["results"]}
        self.assertEqual(team_ids, {"mem-team-1", "mem-team-2"})

        # Team + scope filters down to thai-speaking-lab
        status, res_scoped = self._request(
            "GET",
            "/memories/search?q=sqlite&bucket=team&scope=thai-speaking-lab",
        )
        self.assertEqual(status, 200)
        self.assertEqual([r["id"] for r in res_scoped["results"]], ["mem-team-2"])

    def test_hybrid_vector_and_fts5_ranking(self) -> None:
        # Memory A: strong vector match AND lexical match for "thai pronunciation"
        self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-both",
                "bucket": "team",
                "scope": "thai-speaking-lab",
                "title": "Thai pronunciation guide",
                "content": "Thai pronunciation and tone contour reference.",
                "tags": ["thai"],
                "source_harness": "hermes",
            },
        )
        # Memory B: semantic match (shares tone/phonics vector dimension) with zero lexical overlap
        self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-semantic-only",
                "bucket": "team",
                "scope": "thai-speaking-lab",
                "title": "Phonics tone contours",
                "content": "Speech rhythm and five tone marks.",
                "tags": ["phonics"],
                "source_harness": "agy",
            },
        )
        # Memory C: unrelated domain (billing)
        self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-unrelated",
                "bucket": "team",
                "scope": "dimecreek",
                "title": "Monthly Stripe invoice",
                "content": "Billing reconciliation and revenue report.",
                "tags": ["billing"],
                "source_harness": "aoe",
            },
        )

        q = urllib.parse.quote("thai pronunciation")
        status, data = self._request("GET", f"/memories/search?q={q}&bucket=team&limit=5")
        self.assertEqual(status, 200)
        self.assertEqual(data["mode"], "hybrid")
        ids = [r["id"] for r in data["results"]]
        self.assertEqual(ids[0], "mem-both")
        self.assertIn("mem-semantic-only", ids)
        self.assertGreater(data["results"][0]["fts_score"], 0.0)
        self.assertGreater(data["results"][0]["vector_score"], 0.9)
        # Semantic-only match beats unrelated billing record
        self.assertLess(ids.index("mem-semantic-only"), ids.index("mem-unrelated"))

    def test_upsert_and_delete(self) -> None:
        status, created = self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-edit",
                "bucket": "team",
                "scope": "otterpilot",
                "title": "Initial title",
                "content": "Original deployment checklist.",
                "tags": ["deploy"],
                "source_harness": "hermes",
            },
        )
        self.assertEqual(status, 201)
        self.assertTrue(created["embedded"])

        # Upsert same ID updates content and preserves created_at
        status, updated = self._request(
            "POST",
            "/memories",
            body={
                "id": "mem-edit",
                "bucket": "team",
                "scope": "otterpilot",
                "title": "Updated title",
                "content": "Revised terraform deployment checklist.",
                "tags": ["terraform"],
                "source_harness": "codex",
            },
        )
        self.assertEqual(status, 200)
        self.assertEqual(updated["created_at"], created["created_at"])
        self.assertEqual(updated["source_harness"], "codex")

        # Search finds new term and not old removed term
        status, found = self._request("GET", "/memories/search?q=terraform&bucket=team")
        self.assertEqual(status, 200)
        self.assertEqual(found["results"][0]["id"], "mem-edit")

        # Delete removes from DB and FTS5
        status, del_resp = self._request("DELETE", "/memories/mem-edit")
        self.assertEqual(status, 200)
        self.assertTrue(del_resp["deleted"])

        # Deleting again returns 404
        status, _ = self._request("DELETE", "/memories/mem-edit")
        self.assertEqual(status, 404)

        # Search no longer returns deleted memory
        status, after_del = self._request("GET", "/memories/search?q=terraform&bucket=team")
        self.assertEqual(status, 200)
        self.assertEqual(after_del["count"], 0)


class TestOllamaFallback(unittest.TestCase):
    def test_fts5_fallback_when_ollama_unreachable(self) -> None:
        dead_port = _find_unused_port()
        embedder = OllamaEmbedder(
            url=f"http://127.0.0.1:{dead_port}/api/embed",
            model="nomic-embed-text",
            timeout=0.5,
        )
        store = MemoryStore(db_path=":memory:", embedder=embedder)
        try:
            rec, created = store.upsert_memory(
                bucket="team",
                scope="otterpilot",
                title="Fallback check",
                content="SQLite FTS5 still serves queries when Ollama is offline.",
                tags=["sqlite", "resilience"],
                source_harness="hermes",
            )
            self.assertTrue(created)
            self.assertFalse(rec["embedded"])

            result = store.search(query="offline resilience", bucket="team", limit=5)
            self.assertEqual(result["mode"], "fts5_only")
            self.assertEqual(result["count"], 1)
            self.assertEqual(result["results"][0]["id"], rec["id"])
            self.assertGreater(result["results"][0]["fts_score"], 0.0)
            self.assertEqual(result["results"][0]["vector_score"], 0.0)
        finally:
            store.close()


if __name__ == "__main__":
    unittest.main()