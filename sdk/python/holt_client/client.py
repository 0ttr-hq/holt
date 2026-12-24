"""Stdlib-only HTTP client for the Holt memory engine."""

from __future__ import annotations

import json
import urllib.error
import urllib.parse
import urllib.request
from typing import Any


class HoltError(Exception):
    """Base error returned by a Holt server."""

    def __init__(self, message: str, status_code: int | None = None, payload: Any = None) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.payload = payload


class AuthError(HoltError):
    """Raised on HTTP 401 unauthorized responses."""


class QuotaExceededError(HoltError):
    """Raised on HTTP 402 memory quota exceeded responses."""


class NotFoundError(HoltError):
    """Raised on HTTP 404 not found responses."""


class RateLimitError(HoltError):
    """Raised on HTTP 429 rate limit exceeded responses."""

    def __init__(
        self,
        message: str,
        status_code: int = 429,
        payload: Any = None,
        retry_after: int | None = None,
    ) -> None:
        super().__init__(message, status_code=status_code, payload=payload)
        self.retry_after = retry_after


class HoltClient:
    """Client for single-tenant and multi-tenant Holt HTTP servers."""

    def __init__(
        self,
        base_url: str,
        token: str = "",
        timeout: float = 10.0,
        caller: str | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout
        self.caller = caller
        self.last_rate_limit: dict[str, int] = {}

    def _request(
        self,
        method: str,
        path: str,
        params: dict[str, Any] | None = None,
        body: dict[str, Any] | None = None,
        auth: bool = True,
    ) -> dict[str, Any]:
        url = f"{self.base_url}{path}"
        if params:
            filtered = {k: str(v) for k, v in params.items() if v is not None and v != ""}
            if filtered:
                url = f"{url}?{urllib.parse.urlencode(filtered)}"

        headers: dict[str, str] = {"Accept": "application/json"}
        if auth and self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        if self.caller:
            headers["X-Holt-Caller"] = self.caller

        data: bytes | None = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"

        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                self._capture_rate_limit(resp.headers)
                raw = resp.read().decode("utf-8")
                return json.loads(raw) if raw else {}
        except urllib.error.HTTPError as exc:
            self._capture_rate_limit(exc.headers)
            try:
                raw = exc.read().decode("utf-8", errors="replace")
            finally:
                exc.close()
            try:
                payload = json.loads(raw) if raw else {}
            except json.JSONDecodeError:
                payload = {"error": raw}
            msg = payload.get("error", f"HTTP {exc.code}") if isinstance(payload, dict) else str(payload)
            if exc.code == 401:
                raise AuthError(msg, status_code=401, payload=payload) from exc
            if exc.code == 402:
                raise QuotaExceededError(msg, status_code=402, payload=payload) from exc
            if exc.code == 404:
                raise NotFoundError(msg, status_code=404, payload=payload) from exc
            if exc.code == 429:
                retry_hdr = exc.headers.get("Retry-After") if exc.headers else None
                retry_after = int(retry_hdr) if retry_hdr and retry_hdr.isdigit() else None
                raise RateLimitError(msg, status_code=429, payload=payload, retry_after=retry_after) from exc
            raise HoltError(msg, status_code=exc.code, payload=payload) from exc

    def _capture_rate_limit(self, headers: Any) -> None:
        if not headers:
            return
        parsed: dict[str, int] = {}
        for key, target in (
            ("X-RateLimit-Limit", "limit"),
            ("X-RateLimit-Remaining", "remaining"),
            ("X-RateLimit-Reset", "reset"),
        ):
            val = headers.get(key)
            if val is not None and str(val).isdigit():
                parsed[target] = int(val)
        if parsed:
            self.last_rate_limit = parsed

    def healthz(self) -> dict[str, Any]:
        return self._request("GET", "/healthz", auth=False)

    def add(
        self,
        title: str,
        content: str,
        bucket: str = "personal",
        scope: str = "global",
        tags: list[str] | None = None,
        source_harness: str | None = None,
        memory_id: str | None = None,
        ttl_seconds: int | None = None,
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "title": title,
            "content": content,
            "bucket": bucket,
            "scope": scope,
            "tags": tags or [],
        }
        if source_harness is not None:
            payload["source_harness"] = source_harness
        if memory_id is not None:
            payload["id"] = memory_id
        if ttl_seconds is not None:
            payload["ttl_seconds"] = ttl_seconds
        return self._request("POST", "/memories", body=payload)

    def get(self, memory_id: str) -> dict[str, Any]:
        return self._request("GET", f"/memories/{urllib.parse.quote(memory_id, safe='')}")

    def batch_get(self, ids: list[str]) -> dict[str, Any]:
        return self._request("POST", "/memories/batch", body={"ids": ids})

    def index(
        self,
        bucket: str | None = None,
        scope: str | None = None,
        limit: int = 50,
        offset: int = 0,
    ) -> dict[str, Any]:
        return self._request(
            "GET",
            "/memories/index",
            params={"bucket": bucket, "scope": scope, "limit": limit, "offset": offset},
        )

    def search(
        self,
        query: str,
        bucket: str | None = None,
        scope: str | None = None,
        limit: int = 10,
        mode: str = "hybrid",
    ) -> dict[str, Any]:
        return self._request(
            "GET",
            "/memories/search",
            params={"q": query, "bucket": bucket, "scope": scope, "limit": limit, "mode": mode},
        )

    def delete(self, memory_id: str) -> dict[str, Any]:
        return self._request("DELETE", f"/memories/{urllib.parse.quote(memory_id, safe='')}")

    def analytics(self, bucket: str | None = None) -> dict[str, Any]:
        return self._request("GET", "/analytics", params={"bucket": bucket})

    def sync_status(self) -> dict[str, Any]:
        return self._request("GET", "/sync/status")
