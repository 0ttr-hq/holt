#!/usr/bin/env python3
"""Global Shared Memory Service v0.

Zero-dependency HTTP service providing SQLite FTS5 + Ollama nomic-embed-text
hybrid search across personal and team memory buckets.
"""

from __future__ import annotations

import argparse
import datetime
import hmac
import json
import math
import os
import re
import sqlite3
import threading
import urllib.error
import urllib.parse
import urllib.request
import uuid
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

VALID_BUCKETS = frozenset({"personal", "team"})
DEFAULT_HOST = "127.0.0.1"
DEFAULT_PORT = 8790
DEFAULT_DB_PATH = os.path.join(os.path.expanduser("~"), ".memory-service", "memory.db")
DEFAULT_OLLAMA_URL = "http://127.0.0.1:11434/api/embed"
DEFAULT_EMBED_MODEL = "nomic-embed-text"
DEFAULT_EMBED_TIMEOUT = 5.0
MAX_BODY_BYTES = 2 * 1024 * 1024
TOKEN_RE = re.compile(r"[0-9A-Za-z_]+")


def utc_now_iso() -> str:
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def cosine_similarity(vec_a: list[float], vec_b: list[float]) -> float:
    """Compute cosine similarity between two numeric vectors in pure Python."""
    if not vec_a or not vec_b or len(vec_a) != len(vec_b):
        return 0.0
    dot = 0.0
    norm_a = 0.0
    norm_b = 0.0
    for a, b in zip(vec_a, vec_b):
        dot += a * b
        norm_a += a * a
        norm_b += b * b
    if norm_a <= 0.0 or norm_b <= 0.0:
        return 0.0
    return dot / (math.sqrt(norm_a) * math.sqrt(norm_b))


def build_fts_query(raw_query: str) -> str:
    """Convert arbitrary user text into a safe SQLite FTS5 OR query."""
    tokens = TOKEN_RE.findall(raw_query)
    if not tokens:
        return ""
    deduped = list(dict.fromkeys(tokens))
    return " OR ".join(f'"{tok}"' for tok in deduped)


class OllamaEmbedder:
    """Minimal HTTP client for Ollama's /api/embed endpoint."""

    def __init__(
        self,
        url: str = DEFAULT_OLLAMA_URL,
        model: str = DEFAULT_EMBED_MODEL,
        timeout: float = DEFAULT_EMBED_TIMEOUT,
    ) -> None:
        self.url = url
        self.model = model
        self.timeout = timeout

    def embed(self, text: str) -> list[float] | None:
        if not self.url or not text.strip():
            return None
        payload = json.dumps({"model": self.model, "input": text}).encode("utf-8")
        req = urllib.request.Request(
            self.url,
            data=payload,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                if resp.status != 200:
                    return None
                data = json.loads(resp.read().decode("utf-8"))
        except (urllib.error.URLError, TimeoutError, OSError, ValueError):
            return None

        embeddings = data.get("embeddings")
        if isinstance(embeddings, list) and embeddings and isinstance(embeddings[0], list):
            vec = embeddings[0]
        elif isinstance(data.get("embedding"), list):
            vec = data["embedding"]
        else:
            return None

        try:
            return [float(x) for x in vec]
        except (TypeError, ValueError):
            return None


class MemoryStore:
    """Thread-safe SQLite + FTS5 + vector hybrid memory store."""

    def __init__(
        self,
        db_path: str = DEFAULT_DB_PATH,
        embedder: OllamaEmbedder | None = None,
    ) -> None:
        self.db_path = db_path
        self.embedder = embedder or OllamaEmbedder()
        self._lock = threading.RLock()

        if db_path != ":memory:":
            parent = os.path.dirname(os.path.abspath(db_path))
            if parent:
                os.makedirs(parent, exist_ok=True)

        self._conn = sqlite3.connect(db_path, check_same_thread=False)
        self._conn.row_factory = sqlite3.Row
        self._init_schema()

    def _init_schema(self) -> None:
        with self._lock:
            if self.db_path != ":memory:":
                self._conn.execute("PRAGMA journal_mode=WAL;")
            self._conn.execute("PRAGMA synchronous=NORMAL;")
            self._conn.execute(
                """
                CREATE TABLE IF NOT EXISTS memories (
                    id TEXT PRIMARY KEY,
                    bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
                    scope TEXT NOT NULL,
                    title TEXT NOT NULL,
                    content TEXT NOT NULL,
                    tags_json TEXT NOT NULL,
                    source_harness TEXT NOT NULL,
                    embedding_json TEXT,
                    created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL
                )
                """
            )
            self._conn.execute(
                """
                CREATE INDEX IF NOT EXISTS idx_memories_bucket_scope
                ON memories(bucket, scope)
                """
            )
            self._conn.execute(
                """
                CREATE INDEX IF NOT EXISTS idx_memories_updated_at
                ON memories(updated_at DESC)
                """
            )
            self._conn.execute(
                """
                CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
                    memory_id UNINDEXED,
                    title,
                    content,
                    tags,
                    scope
                )
                """
            )
            self._conn.commit()

    def close(self) -> None:
        with self._lock:
            self._conn.close()

    def count(self) -> int:
        with self._lock:
            row = self._conn.execute("SELECT COUNT(*) AS cnt FROM memories").fetchone()
            return int(row["cnt"]) if row else 0

    def upsert_memory(
        self,
        *,
        bucket: str,
        scope: str,
        title: str,
        content: str,
        tags: list[str] | None = None,
        source_harness: str = "unknown",
        memory_id: str | None = None,
    ) -> tuple[dict[str, Any], bool]:
        if bucket not in VALID_BUCKETS:
            raise ValueError("bucket must be 'personal' or 'team'")
        scope_clean = scope.strip() if isinstance(scope, str) else ""
        if not scope_clean:
            scope_clean = "global"
        title_clean = title.strip() if isinstance(title, str) else ""
        content_clean = content.strip() if isinstance(content, str) else ""
        if not title_clean or not content_clean:
            raise ValueError("title and content must be non-empty strings")

        tags_clean = [str(t).strip() for t in (tags or []) if str(t).strip()]
        harness_clean = source_harness.strip() if isinstance(source_harness, str) and source_harness.strip() else "unknown"
        mem_id = memory_id.strip() if isinstance(memory_id, str) and memory_id.strip() else uuid.uuid4().hex

        embed_text = f"{title_clean}\n\n{content_clean}"
        if tags_clean:
            embed_text += "\n\n" + " ".join(tags_clean)
        embedding = self.embedder.embed(embed_text)
        embedding_json = json.dumps(embedding) if embedding is not None else None
        tags_json = json.dumps(tags_clean)
        tags_text = " ".join(tags_clean)
        now = utc_now_iso()

        with self._lock:
            existing = self._conn.execute(
                "SELECT created_at FROM memories WHERE id = ?",
                (mem_id,),
            ).fetchone()
            created = existing is None
            created_at = now if created else str(existing["created_at"])

            self._conn.execute(
                """
                INSERT INTO memories (
                    id, bucket, scope, title, content, tags_json,
                    source_harness, embedding_json, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET
                    bucket = excluded.bucket,
                    scope = excluded.scope,
                    title = excluded.title,
                    content = excluded.content,
                    tags_json = excluded.tags_json,
                    source_harness = excluded.source_harness,
                    embedding_json = excluded.embedding_json,
                    updated_at = excluded.updated_at
                """,
                (
                    mem_id,
                    bucket,
                    scope_clean,
                    title_clean,
                    content_clean,
                    tags_json,
                    harness_clean,
                    embedding_json,
                    created_at,
                    now,
                ),
            )
            self._conn.execute("DELETE FROM memories_fts WHERE memory_id = ?", (mem_id,))
            self._conn.execute(
                """
                INSERT INTO memories_fts (memory_id, title, content, tags, scope)
                VALUES (?, ?, ?, ?, ?)
                """,
                (mem_id, title_clean, content_clean, tags_text, scope_clean),
            )
            self._conn.commit()

        record = {
            "id": mem_id,
            "bucket": bucket,
            "scope": scope_clean,
            "title": title_clean,
            "content": content_clean,
            "tags": tags_clean,
            "source_harness": harness_clean,
            "embedded": embedding is not None,
            "created_at": created_at,
            "updated_at": now,
        }
        return record, created

    def delete_memory(self, memory_id: str) -> bool:
        mem_id = memory_id.strip()
        if not mem_id:
            return False
        with self._lock:
            cur = self._conn.execute("DELETE FROM memories WHERE id = ?", (mem_id,))
            self._conn.execute("DELETE FROM memories_fts WHERE memory_id = ?", (mem_id,))
            self._conn.commit()
            return cur.rowcount > 0

    @staticmethod
    def _row_to_dict(row: sqlite3.Row) -> dict[str, Any]:
        return {
            "id": row["id"],
            "bucket": row["bucket"],
            "scope": row["scope"],
            "title": row["title"],
            "content": row["content"],
            "tags": json.loads(row["tags_json"]),
            "source_harness": row["source_harness"],
            "created_at": row["created_at"],
            "updated_at": row["updated_at"],
        }

    def search(
        self,
        *,
        query: str,
        bucket: str | None = None,
        scope: str | None = None,
        limit: int = 10,
    ) -> dict[str, Any]:
        if bucket is not None and bucket != "":
            if bucket not in VALID_BUCKETS:
                raise ValueError("bucket must be 'personal' or 'team'")
        else:
            bucket = None

        scope_clean = scope.strip() if isinstance(scope, str) and scope.strip() else None
        limit_clamped = max(1, min(int(limit), 100))
        q_clean = query.strip() if isinstance(query, str) else ""

        where_clauses: list[str] = []
        where_params: list[Any] = []
        if bucket is not None:
            where_clauses.append("m.bucket = ?")
            where_params.append(bucket)
        if scope_clean is not None:
            where_clauses.append("m.scope = ?")
            where_params.append(scope_clean)

        where_sql = (" AND " + " AND ".join(where_clauses)) if where_clauses else ""

        if not q_clean:
            sql = f"""
                SELECT m.*
                FROM memories m
                WHERE 1=1 {where_sql}
                ORDER BY m.updated_at DESC
                LIMIT ?
            """
            with self._lock:
                rows = self._conn.execute(sql, (*where_params, limit_clamped)).fetchall()
            results = []
            for row in rows:
                item = self._row_to_dict(row)
                item["score"] = 0.0
                item["fts_score"] = 0.0
                item["vector_score"] = 0.0
                results.append(item)
            return {
                "query": q_clean,
                "mode": "recent",
                "count": len(results),
                "results": results,
            }

        query_vec = self.embedder.embed(q_clean)
        fts_query = build_fts_query(q_clean)

        fts_scores: dict[str, float] = {}
        rows_by_id: dict[str, sqlite3.Row] = {}

        with self._lock:
            if fts_query:
                fts_sql = f"""
                    SELECT m.*, bm25(memories_fts) AS bm25_rank
                    FROM memories_fts
                    JOIN memories m ON m.id = memories_fts.memory_id
                    WHERE memories_fts MATCH ? {where_sql}
                    ORDER BY bm25_rank ASC
                    LIMIT ?
                """
                fts_limit = max(limit_clamped * 5, 50)
                fts_rows = self._conn.execute(
                    fts_sql,
                    (fts_query, *where_params, fts_limit),
                ).fetchall()
                for row in fts_rows:
                    mem_id = str(row["id"])
                    raw_bm25 = max(0.0, -float(row["bm25_rank"]))
                    fts_norm = raw_bm25 / (1.0 + raw_bm25)
                    fts_scores[mem_id] = fts_norm
                    rows_by_id[mem_id] = row

            vector_scores: dict[str, float] = {}
            if query_vec is not None:
                vec_sql = f"""
                    SELECT m.*
                    FROM memories m
                    WHERE m.embedding_json IS NOT NULL {where_sql}
                """
                vec_rows = self._conn.execute(vec_sql, where_params).fetchall()
                for row in vec_rows:
                    mem_id = str(row["id"])
                    try:
                        mem_vec = json.loads(row["embedding_json"])
                    except (TypeError, ValueError):
                        continue
                    sim = cosine_similarity(query_vec, mem_vec)
                    if sim > 0.0:
                        vector_scores[mem_id] = sim
                        rows_by_id.setdefault(mem_id, row)

        mode = "hybrid" if query_vec is not None else "fts5_only"
        scored: list[tuple[float, str, dict[str, Any]]] = []

        for mem_id, row in rows_by_id.items():
            f_score = fts_scores.get(mem_id, 0.0)
            v_score = vector_scores.get(mem_id, 0.0)
            if mode == "hybrid":
                combined = 0.5 * f_score + 0.5 * v_score
            else:
                combined = f_score
            if combined <= 0.0:
                continue
            item = self._row_to_dict(row)
            item["score"] = round(combined, 6)
            item["fts_score"] = round(f_score, 6)
            item["vector_score"] = round(v_score, 6)
            scored.append((combined, str(row["updated_at"]), item))

        scored.sort(key=lambda entry: (entry[0], entry[1]), reverse=True)
        top_results = [entry[2] for entry in scored[:limit_clamped]]

        return {
            "query": q_clean,
            "mode": mode,
            "count": len(top_results),
            "results": top_results,
        }


class MemoryHTTPServer(ThreadingHTTPServer):
    """ThreadingHTTPServer carrying the shared store and auth token."""

    def __init__(
        self,
        server_address: tuple[str, int],
        store: MemoryStore,
        auth_token: str,
    ) -> None:
        self.store = store
        self.auth_token = auth_token
        super().__init__(server_address, MemoryRequestHandler)


class MemoryRequestHandler(BaseHTTPRequestHandler):
    server: MemoryHTTPServer

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A003
        # Keep stdout/stderr clean during tests unless MEMORY_SERVICE_DEBUG=1.
        if os.environ.get("MEMORY_SERVICE_DEBUG") == "1":
            super().log_message(format, *args)

    def _send_json(self, status: int, payload: dict[str, Any]) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _require_auth(self) -> bool:
        expected = self.server.auth_token
        if not expected:
            self._send_json(
                HTTPStatus.UNAUTHORIZED,
                {"error": "MEMORY_SERVICE_TOKEN is not configured"},
            )
            return False
        auth_header = self.headers.get("Authorization", "")
        prefix = "Bearer "
        if not auth_header.startswith(prefix):
            self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "unauthorized"})
            return False
        provided = auth_header[len(prefix):]
        if not hmac.compare_digest(provided.encode("utf-8"), expected.encode("utf-8")):
            self._send_json(HTTPStatus.UNAUTHORIZED, {"error": "unauthorized"})
            return False
        return True

    def _read_json_body(self) -> dict[str, Any] | None:
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid Content-Length"})
            return None
        if length <= 0 or length > MAX_BODY_BYTES:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid request body size"})
            return None
        raw = self.rfile.read(length)
        try:
            data = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, ValueError):
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid JSON body"})
            return None
        if not isinstance(data, dict):
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "JSON body must be an object"})
            return None
        return data

    def do_GET(self) -> None:  # noqa: N802
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path.rstrip("/") or "/"

        if path == "/healthz":
            self._send_json(
                HTTPStatus.OK,
                {
                    "status": "ok",
                    "db": self.server.store.db_path,
                    "memories_count": self.server.store.count(),
                },
            )
            return

        if path == "/memories/search":
            if not self._require_auth():
                return
            params = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)
            query = params.get("q", [""])[0]
            bucket = params.get("bucket", [""])[0] or None
            scope = params.get("scope", [""])[0] or None
            limit_raw = params.get("limit", ["10"])[0]
            try:
                limit = int(limit_raw)
            except ValueError:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "limit must be an integer"})
                return
            try:
                result = self.server.store.search(
                    query=query,
                    bucket=bucket,
                    scope=scope,
                    limit=limit,
                )
            except ValueError as exc:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)})
                return
            self._send_json(HTTPStatus.OK, result)
            return

        self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path.rstrip("/") or "/"

        if path != "/memories":
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})
            return

        if not self._require_auth():
            return

        body = self._read_json_body()
        if body is None:
            return

        tags = body.get("tags", [])
        if not isinstance(tags, list):
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "tags must be a list of strings"})
            return

        try:
            record, created = self.server.store.upsert_memory(
                bucket=body.get("bucket", ""),
                scope=body.get("scope", "global"),
                title=body.get("title", ""),
                content=body.get("content", ""),
                tags=tags,
                source_harness=body.get("source_harness", "unknown"),
                memory_id=body.get("id"),
            )
        except ValueError as exc:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": str(exc)})
            return

        status = HTTPStatus.CREATED if created else HTTPStatus.OK
        self._send_json(status, record)

    def do_DELETE(self) -> None:  # noqa: N802
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path.rstrip("/")

        if not path.startswith("/memories/"):
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "not found"})
            return

        if not self._require_auth():
            return

        memory_id = urllib.parse.unquote(path[len("/memories/"):])
        if not memory_id or "/" in memory_id:
            self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid memory id"})
            return

        deleted = self.server.store.delete_memory(memory_id)
        if not deleted:
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "memory not found"})
            return

        self._send_json(HTTPStatus.OK, {"deleted": True, "id": memory_id})


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="Global Shared Memory Service v0")
    parser.add_argument("--host", default=os.environ.get("MEMORY_SERVICE_HOST", DEFAULT_HOST))
    parser.add_argument(
        "--port",
        type=int,
        default=int(os.environ.get("MEMORY_SERVICE_PORT", str(DEFAULT_PORT))),
    )
    parser.add_argument("--db", default=os.environ.get("MEMORY_SERVICE_DB", DEFAULT_DB_PATH))
    parser.add_argument(
        "--ollama-url",
        default=os.environ.get("OLLAMA_EMBED_URL", DEFAULT_OLLAMA_URL),
    )
    parser.add_argument(
        "--embed-model",
        default=os.environ.get("OLLAMA_EMBED_MODEL", DEFAULT_EMBED_MODEL),
    )
    parser.add_argument(
        "--embed-timeout",
        type=float,
        default=float(os.environ.get("OLLAMA_EMBED_TIMEOUT", str(DEFAULT_EMBED_TIMEOUT))),
    )
    parser.add_argument(
        "--token",
        default=os.environ.get("MEMORY_SERVICE_TOKEN", ""),
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> None:
    args = parse_args(argv)
    embedder = OllamaEmbedder(
        url=args.ollama_url,
        model=args.embed_model,
        timeout=args.embed_timeout,
    )
    store = MemoryStore(db_path=args.db, embedder=embedder)
    server = MemoryHTTPServer((args.host, args.port), store=store, auth_token=args.token)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        store.close()


if __name__ == "__main__":
    main()