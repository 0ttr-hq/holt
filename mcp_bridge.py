#!/usr/bin/env python3
"""MCP stdio bridge for the Global Shared Memory Service.

Zero dependencies. Speaks newline-delimited JSON-RPC 2.0 (MCP stdio transport)
and forwards to the HTTP service in server.py.

Tools:
  memory_search  hybrid search (read-only)
  memory_list    recent memories, optionally by bucket and scope (read-only)
  memory_add     create or upsert a memory (DISABLED unless MEMORY_MCP_ALLOW_WRITE=1)

Environment:
  MEMORY_SERVICE_URL         default http://127.0.0.1:8790
  MEMORY_SERVICE_TOKEN       bearer token, or
  MEMORY_SERVICE_TOKEN_FILE  path to a file holding the token
  MEMORY_MCP_ALLOW_WRITE     "1" enables memory_add
  MEMORY_MCP_HARNESS         source_harness stamped on writes (default "mcp")
"""

from __future__ import annotations

import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

PROTOCOL_VERSION = "2024-11-05"
SERVER_INFO = {"name": "memory-service", "version": "0.1.0"}
DEFAULT_URL = "http://127.0.0.1:8790"
HTTP_TIMEOUT = 15.0

_BUCKET = {"type": "string", "enum": ["personal", "team"], "description": "Memory bucket"}
_SCOPE = {"type": "string", "description": "Scope such as global, otterpilot, dimecreek"}

TOOLS: list[dict[str, Any]] = [
    {
        "name": "memory_search",
        "description": "Search shared memories (FTS5 plus embeddings). Read-only.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "query": {"type": "string", "description": "Search text"},
                "bucket": _BUCKET,
                "scope": _SCOPE,
                "limit": {"type": "integer", "minimum": 1, "maximum": 100, "default": 10},
            },
            "required": ["query"],
        },
    },
    {
        "name": "memory_list",
        "description": "List the most recent memories. Read-only.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "bucket": _BUCKET,
                "scope": _SCOPE,
                "limit": {"type": "integer", "minimum": 1, "maximum": 100, "default": 20},
            },
        },
    },
    {
        "name": "memory_add",
        "description": (
            "Store or update a memory. Disabled unless the bridge runs with "
            "MEMORY_MCP_ALLOW_WRITE=1."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "bucket": _BUCKET,
                "scope": _SCOPE,
                "title": {"type": "string"},
                "content": {"type": "string"},
                "tags": {"type": "array", "items": {"type": "string"}},
                "id": {"type": "string", "description": "Existing id to update in place"},
            },
            "required": ["bucket", "title", "content"],
        },
    },
]


class BridgeError(Exception):
    """Tool-level failure reported to the model as isError content."""


def load_token() -> str:
    token = os.environ.get("MEMORY_SERVICE_TOKEN", "").strip()
    if token:
        return token
    path = os.environ.get("MEMORY_SERVICE_TOKEN_FILE", "").strip()
    if path:
        try:
            with open(path, "r", encoding="utf-8") as fh:
                return fh.read().strip()
        except OSError as exc:
            raise BridgeError(f"cannot read token file: {exc.strerror}") from exc
    raise BridgeError("MEMORY_SERVICE_TOKEN or MEMORY_SERVICE_TOKEN_FILE is not set")


def http_call(method: str, path: str, body: dict[str, Any] | None = None) -> Any:
    base = os.environ.get("MEMORY_SERVICE_URL", DEFAULT_URL).rstrip("/")
    headers = {"Authorization": f"Bearer {load_token()}"}
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(base + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as exc:
        try:
            detail = json.loads(exc.read().decode("utf-8")).get("error", "")
        except (ValueError, UnicodeDecodeError):
            detail = ""
        raise BridgeError(f"service returned {exc.code}: {detail}") from exc
    except (urllib.error.URLError, OSError) as exc:
        raise BridgeError(f"service unreachable at {base}: {exc}") from exc


def _query(args: dict[str, Any], default_limit: int) -> str:
    params: dict[str, Any] = {"q": args.get("query", ""), "limit": args.get("limit", default_limit)}
    for key in ("bucket", "scope"):
        if args.get(key):
            params[key] = args[key]
    return "/memories/search?" + urllib.parse.urlencode(params)


def tool_search(args: dict[str, Any]) -> Any:
    if not str(args.get("query", "")).strip():
        raise BridgeError("query is required; use memory_list for recent items")
    return http_call("GET", _query(args, 10))


def tool_list(args: dict[str, Any]) -> Any:
    args = {**args, "query": ""}
    return http_call("GET", _query(args, 20))


def tool_add(args: dict[str, Any]) -> Any:
    if os.environ.get("MEMORY_MCP_ALLOW_WRITE") != "1":
        raise BridgeError(
            "memory_add is disabled: this bridge is read-only until the write token "
            "path is reviewed (set MEMORY_MCP_ALLOW_WRITE=1 to enable)"
        )
    body = {
        "bucket": args.get("bucket", ""),
        "scope": args.get("scope", "global"),
        "title": args.get("title", ""),
        "content": args.get("content", ""),
        "tags": args.get("tags", []),
        "source_harness": os.environ.get("MEMORY_MCP_HARNESS", "mcp"),
    }
    if args.get("id"):
        body["id"] = args["id"]
    return http_call("POST", "/memories", body)


HANDLERS = {"memory_search": tool_search, "memory_list": tool_list, "memory_add": tool_add}


def handle_request(msg: dict[str, Any]) -> dict[str, Any] | None:
    """Return a JSON-RPC response, or None for notifications."""
    method = msg.get("method")
    msg_id = msg.get("id")
    is_notification = "id" not in msg

    def ok(result: Any) -> dict[str, Any]:
        return {"jsonrpc": "2.0", "id": msg_id, "result": result}

    def err(code: int, text: str) -> dict[str, Any]:
        return {"jsonrpc": "2.0", "id": msg_id, "error": {"code": code, "message": text}}

    if method == "initialize":
        return ok(
            {
                "protocolVersion": PROTOCOL_VERSION,
                "capabilities": {"tools": {}},
                "serverInfo": SERVER_INFO,
            }
        )
    if method == "ping":
        return ok({})
    if method == "tools/list":
        return ok({"tools": TOOLS})
    if method == "tools/call":
        params = msg.get("params") or {}
        handler = HANDLERS.get(params.get("name", ""))
        if handler is None:
            return err(-32602, f"unknown tool: {params.get('name')}")
        arguments = params.get("arguments") or {}
        if not isinstance(arguments, dict):
            return err(-32602, "arguments must be an object")
        try:
            payload = handler(arguments)
            return ok({"content": [{"type": "text", "text": json.dumps(payload, indent=2)}]})
        except BridgeError as exc:
            return ok({"content": [{"type": "text", "text": str(exc)}], "isError": True})
    if is_notification:
        return None
    return err(-32601, f"method not found: {method}")


def serve(stdin=sys.stdin, stdout=sys.stdout) -> None:
    for line in stdin:
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
        except ValueError:
            stdout.write(json.dumps({"jsonrpc": "2.0", "id": None,
                                     "error": {"code": -32700, "message": "parse error"}}) + "\n")
            stdout.flush()
            continue
        if not isinstance(msg, dict):
            continue
        response = handle_request(msg)
        if response is not None:
            stdout.write(json.dumps(response) + "\n")
            stdout.flush()


if __name__ == "__main__":
    serve()