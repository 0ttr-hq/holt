#!/usr/bin/env python3
"""Tests for mcp_bridge.py against a real MemoryHTTPServer on a free port."""

from __future__ import annotations

import io
import json
import os
import sys
import tempfile
import threading
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import mcp_bridge  # noqa: E402
from server import MemoryHTTPServer, MemoryStore, OllamaEmbedder  # noqa: E402

TOKEN = "test-token"


def rpc(method, params=None, msg_id=1):
    msg = {"jsonrpc": "2.0", "method": method}
    if msg_id is not None:
        msg["id"] = msg_id
    if params is not None:
        msg["params"] = params
    return mcp_bridge.handle_request(msg)


def call(name, arguments):
    return rpc("tools/call", {"name": name, "arguments": arguments})["result"]


class BridgeTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        embedder = OllamaEmbedder(url="http://127.0.0.1:1/api/embed", model="x", timeout=0.2)
        store = MemoryStore(db_path=os.path.join(cls.tmp.name, "m.db"), embedder=embedder)
        cls.httpd = MemoryHTTPServer(("127.0.0.1", 0), store=store, auth_token=TOKEN)
        cls.thread = threading.Thread(target=cls.httpd.serve_forever, daemon=True)
        cls.thread.start()
        cls.url = f"http://127.0.0.1:{cls.httpd.server_address[1]}"

    @classmethod
    def tearDownClass(cls):
        cls.httpd.shutdown()
        cls.httpd.server_close()
        cls.tmp.cleanup()

    def setUp(self):
        env = {"MEMORY_SERVICE_URL": self.url, "MEMORY_SERVICE_TOKEN": TOKEN}
        patcher = mock.patch.dict(os.environ, env, clear=False)
        patcher.start()
        self.addCleanup(patcher.stop)
        os.environ.pop("MEMORY_MCP_ALLOW_WRITE", None)
        os.environ.pop("MEMORY_SERVICE_TOKEN_FILE", None)

    def seed(self, **kw):
        body = {"bucket": "team", "scope": "otterpilot", "title": "t", "content": "c",
                "source_harness": "test", **kw}
        self.httpd.store.upsert_memory(
            bucket=body["bucket"], scope=body["scope"], title=body["title"],
            content=body["content"], tags=[], source_harness="test", memory_id=None)

    def test_initialize_and_tools_list(self):
        init = rpc("initialize", {})["result"]
        self.assertEqual(init["serverInfo"]["name"], "memory-service")
        names = {t["name"] for t in rpc("tools/list")["result"]["tools"]}
        self.assertEqual(names, {"memory_search", "memory_list", "memory_add"})

    def test_notification_gets_no_response(self):
        self.assertIsNone(rpc("notifications/initialized", msg_id=None))

    def test_unknown_method_and_tool(self):
        self.assertEqual(rpc("bogus")["error"]["code"], -32601)
        self.assertEqual(rpc("tools/call", {"name": "nope"})["error"]["code"], -32602)

    def test_search_returns_stored_fact(self):
        self.seed(title="Zebra port", content="The zebrafish gateway listens on 9911.")
        res = call("memory_search", {"query": "zebrafish gateway"})
        self.assertNotIn("isError", res)
        payload = json.loads(res["content"][0]["text"])
        self.assertTrue(any("9911" in r["content"] for r in payload["results"]))

    def test_list_returns_recent_with_filters(self):
        self.seed(bucket="personal", scope="solo", title="Lonely", content="only personal fact")
        res = call("memory_list", {"bucket": "personal", "scope": "solo"})
        payload = json.loads(res["content"][0]["text"])
        self.assertEqual([r["title"] for r in payload["results"]], ["Lonely"])

    def test_search_requires_query(self):
        res = call("memory_search", {"query": "  "})
        self.assertTrue(res["isError"])

    def test_add_disabled_by_default_and_writes_nothing(self):
        before = self.httpd.store.count()
        res = call("memory_add", {"bucket": "team", "title": "x", "content": "y"})
        self.assertTrue(res["isError"])
        self.assertIn("read-only", res["content"][0]["text"])
        self.assertEqual(self.httpd.store.count(), before)

    def test_add_enabled_writes_with_harness(self):
        os.environ["MEMORY_MCP_ALLOW_WRITE"] = "1"
        os.environ["MEMORY_MCP_HARNESS"] = "claude"
        try:
            res = call("memory_add", {"bucket": "team", "scope": "otterpilot",
                                      "title": "Added", "content": "written via bridge"})
        finally:
            os.environ.pop("MEMORY_MCP_HARNESS", None)
        self.assertNotIn("isError", res)
        self.assertEqual(json.loads(res["content"][0]["text"])["source_harness"], "claude")

    def test_bad_token_reports_error(self):
        os.environ["MEMORY_SERVICE_TOKEN"] = "wrong"
        res = call("memory_search", {"query": "anything"})
        self.assertTrue(res["isError"])
        self.assertIn("401", res["content"][0]["text"])

    def test_token_file(self):
        os.environ.pop("MEMORY_SERVICE_TOKEN")
        with tempfile.NamedTemporaryFile("w", suffix=".tok") as fh:
            fh.write(TOKEN + "\n")
            fh.flush()
            os.environ["MEMORY_SERVICE_TOKEN_FILE"] = fh.name
            res = call("memory_list", {})
        self.assertNotIn("isError", res)

    def test_missing_token_reports_error(self):
        os.environ.pop("MEMORY_SERVICE_TOKEN")
        self.assertTrue(call("memory_list", {})["isError"])

    def test_unreachable_service(self):
        os.environ["MEMORY_SERVICE_URL"] = "http://127.0.0.1:1"
        res = call("memory_list", {})
        self.assertTrue(res["isError"])
        self.assertIn("unreachable", res["content"][0]["text"])

    def test_serve_loop_over_streams(self):
        lines = "\n".join([
            json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}}),
            json.dumps({"jsonrpc": "2.0", "method": "notifications/initialized"}),
            "not json",
            json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/list"}),
        ]) + "\n"
        out = io.StringIO()
        mcp_bridge.serve(io.StringIO(lines), out)
        replies = [json.loads(x) for x in out.getvalue().splitlines()]
        self.assertEqual(len(replies), 3)
        self.assertEqual(replies[1]["error"]["code"], -32700)
        self.assertEqual(len(replies[2]["result"]["tools"]), 3)


if __name__ == "__main__":
    unittest.main()