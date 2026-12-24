"""Unit tests for the zero-dependency Holt Python client."""

from __future__ import annotations

import json
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlparse

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from holt_client import (
    AuthError,
    HoltClient,
    NotFoundError,
    QuotaExceededError,
    RateLimitError,
)


class _MockHoltHandler(BaseHTTPRequestHandler):
    def log_message(self, format: str, *args: object) -> None:
        return

    def _send_json(self, status: int, body: dict, extra_headers: dict[str, str] | None = None) -> None:
        raw = json.dumps(body).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("X-RateLimit-Limit", "60")
        self.send_header("X-RateLimit-Remaining", "59")
        self.send_header("X-RateLimit-Reset", "1800000000")
        if extra_headers:
            for k, v in extra_headers.items():
                self.send_header(k, v)
        self.end_headers()
        self.wfile.write(raw)

    def _check_auth(self) -> bool:
        auth = self.headers.get("Authorization", "")
        if auth == "Bearer rate-limited":
            self._send_json(429, {"error": "rate limit exceeded"}, {"Retry-After": "12"})
            return False
        if auth == "Bearer over-quota":
            self._send_json(402, {"error": "memory quota exceeded", "limit": 1000, "current": 1000})
            return False
        if auth != "Bearer holt_sk_test":
            self._send_json(401, {"error": "unauthorized"})
            return False
        return True

    def do_GET(self) -> None:
        parsed = urlparse(self.path)
        if parsed.path == "/healthz":
            self._send_json(200, {"status": "ok", "mode": "multi-tenant"})
            return
        if not self._check_auth():
            return
        qs = parse_qs(parsed.query)
        if parsed.path == "/memories/search":
            self._send_json(200, {"results": [{"id": "m1", "title": "Hit", "query": qs.get("q", [""])[0]}]})
        elif parsed.path == "/memories/index":
            self._send_json(200, {"items": [{"id": "m1", "title": "Hit"}], "total": 1})
        elif parsed.path == "/memories/m1":
            self._send_json(200, {"id": "m1", "title": "Hit", "content": "Details"})
        elif parsed.path == "/memories/missing":
            self._send_json(404, {"error": "memory not found"})
        elif parsed.path == "/analytics":
            self._send_json(200, {"total_memories": 1})
        elif parsed.path == "/sync/status":
            self._send_json(200, {"journal_mode": "wal"})
        else:
            self._send_json(404, {"error": "not found"})

    def do_POST(self) -> None:
        if not self._check_auth():
            return
        length = int(self.headers.get("Content-Length", "0"))
        payload = json.loads(self.rfile.read(length).decode("utf-8")) if length else {}
        if self.path == "/memories":
            self._send_json(201, {"id": payload.get("id", "m1"), "title": payload["title"], "caller": self.headers.get("X-Holt-Caller")})
        elif self.path == "/memories/batch":
            self._send_json(200, {"memories": [{"id": mid} for mid in payload.get("ids", [])]})
        else:
            self._send_json(404, {"error": "not found"})

    def do_DELETE(self) -> None:
        if not self._check_auth():
            return
        if self.path == "/memories/m1":
            self._send_json(200, {"deleted": True, "id": "m1"})
        else:
            self._send_json(404, {"error": "memory not found"})


class TestHoltClient(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), _MockHoltHandler)
        cls.port = cls.server.server_address[1]
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.base_url = f"http://127.0.0.1:{cls.port}"

    @classmethod
    def tearDownClass(cls) -> None:
        cls.server.shutdown()
        cls.server.server_close()

    def test_happy_path_methods(self) -> None:
        client = HoltClient(self.base_url, token="holt_sk_test", caller="test-agent")
        self.assertEqual(client.healthz()["status"], "ok")

        created = client.add("Runbook", "Check tests first", bucket="team", tags=["ops"])
        self.assertEqual(created["id"], "m1")
        self.assertEqual(created["caller"], "test-agent")
        self.assertEqual(client.last_rate_limit["limit"], 60)

        self.assertEqual(client.get("m1")["content"], "Details")
        self.assertEqual(len(client.batch_get(["m1", "m2"])["memories"]), 2)
        self.assertEqual(client.index(bucket="team")["total"], 1)
        self.assertEqual(client.search("runbook", bucket="team")["results"][0]["query"], "runbook")
        self.assertEqual(client.analytics()["total_memories"], 1)
        self.assertEqual(client.sync_status()["journal_mode"], "wal")
        self.assertTrue(client.delete("m1")["deleted"])

    def test_error_classes(self) -> None:
        bad_auth = HoltClient(self.base_url, token="wrong")
        with self.assertRaises(AuthError):
            bad_auth.index()

        rl = HoltClient(self.base_url, token="rate-limited")
        with self.assertRaises(RateLimitError) as ctx:
            rl.search("q")
        self.assertEqual(ctx.exception.retry_after, 12)

        quota = HoltClient(self.base_url, token="over-quota")
        with self.assertRaises(QuotaExceededError):
            quota.add("t", "c")

        ok = HoltClient(self.base_url, token="holt_sk_test")
        with self.assertRaises(NotFoundError):
            ok.get("missing")


if __name__ == "__main__":
    unittest.main()
