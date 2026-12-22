#!/usr/bin/env python3
"""Thin cron wrapper invoking lora/run_pipeline.py with a configurable timeout."""

from __future__ import annotations

import os
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path

DEFAULT_TIMEOUT_SECONDS = 7200
SCRIPT_DIR = Path(__file__).resolve().parent


def main(argv: list[str] | None = None) -> int:
    raw_timeout = os.environ.get("LORA_PIPELINE_TIMEOUT", "").strip()
    timeout = int(raw_timeout) if raw_timeout else DEFAULT_TIMEOUT_SECONDS
    log_file = os.environ.get("LORA_LOG_FILE", "").strip()
    cmd = [sys.executable, str(SCRIPT_DIR / "run_pipeline.py"), *(argv or [])]
    ts = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")

    def _run(stdout_fh, stderr_fh) -> int:
        print(f"[{ts}] starting Holt LoRA pipeline (timeout={timeout}s)", file=stdout_fh, flush=True)
        try:
            proc = subprocess.run(cmd, stdout=stdout_fh, stderr=stderr_fh, timeout=timeout)
            return proc.returncode
        except subprocess.TimeoutExpired:
            print(f"[{ts}] pipeline timed out after {timeout}s", file=stderr_fh, flush=True)
            return 124

    if log_file:
        path = Path(os.path.expanduser(log_file))
        path.parent.mkdir(parents=True, exist_ok=True)
        with path.open("a", encoding="utf-8") as fh:
            return _run(fh, fh)
    return _run(sys.stdout, sys.stderr)


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
