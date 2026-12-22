#!/usr/bin/env python3
"""End-to-end orchestrator for Holt nightly LoRA consolidation.

Runs extraction locally, then executes train -> export -> deploy either on the
local host (default) or on a remote GPU host via SSH/SCP when GPU_SSH_HOST is set.
"""

from __future__ import annotations

import fcntl
import json
import os
import shlex
import subprocess
import sys
from contextlib import contextmanager
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Iterator

SCRIPT_DIR = Path(__file__).resolve().parent
FORWARDED_ENV_PREFIXES = (
    "BASE_MODEL",
    "BATCH_SIZE",
    "COMPUTE_DTYPE",
    "DATA_DIR",
    "DEPLOY_",
    "GGUF_",
    "GRAD_ACCUM",
    "INFERENCE_",
    "LEARNING_RATE",
    "LLAMA_CPP_",
    "LORA_",
    "MAGNITUDE_",
    "MAX_CPU_MEMORY_GIB",
    "MAX_GPU_MEMORY_MIB",
    "MAX_SEQ_LEN",
    "NUM_EPOCHS",
    "OLLAMA_CLI",
    "VERIFY_PROMPT",
)


def _env_str(name: str, default: str = "") -> str:
    val = os.environ.get(name, "").strip()
    return val if val else default


@contextmanager
def _file_lock(lock_path: Path) -> Iterator[None]:
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    with lock_path.open("a+", encoding="utf-8") as fh:
        try:
            fcntl.flock(fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError(f"Another pipeline run holds lock {lock_path}") from exc
        try:
            yield
        finally:
            fcntl.flock(fh.fileno(), fcntl.LOCK_UN)


def _run_shell_cmd(cmd: str, label: str) -> None:
    if not cmd:
        return
    print(f"[{label}] {cmd}", flush=True)
    subprocess.run(["sh", "-c", cmd], check=True)


def _verify_final_endpoint() -> dict[str, Any] | None:
    endpoint = _env_str("VERIFY_ENDPOINT_URL")
    if not endpoint:
        return None
    sys.path.insert(0, str(SCRIPT_DIR))
    import deploy_model  # noqa: PLC0415

    model = _env_str("DEPLOY_MODEL_NAME", "holt-memory")
    api_key = _env_str("INFERENCE_API_KEY")
    prompt = _env_str("VERIFY_PROMPT", deploy_model.DEFAULT_PROMPT)
    return deploy_model.verify_chat_completions(
        endpoint,
        model,
        api_key=api_key,
        prompt=prompt,
    )


def _run_local(python_bin: str) -> None:
    stop_cmd = _env_str("INFERENCE_SERVICE_STOP_CMD")
    start_cmd = _env_str("INFERENCE_SERVICE_START_CMD")
    try:
        _run_shell_cmd(stop_cmd, "stop-inference")
        for script in ("train_lora.py", "export_gguf.py", "deploy_model.py"):
            print(f"[local] Running {script}...", flush=True)
            subprocess.run([python_bin, str(SCRIPT_DIR / script)], check=True)
    finally:
        _run_shell_cmd(start_cmd, "start-inference")


def _ssh_base_args(host: str, user: str, port: str, key: str) -> tuple[list[str], str]:
    target = f"{user}@{host}" if user else host
    args: list[str] = []
    if port:
        args.extend(["-p", port])
    if key:
        args.extend(["-i", os.path.expanduser(key)])
    return args, target


def _collect_forwarded_env(remote_data_dir: str, remote_output_dir: str) -> dict[str, str]:
    env: dict[str, str] = {}
    for key, val in os.environ.items():
        if key in {"INFERENCE_SERVICE_STOP_CMD", "INFERENCE_SERVICE_START_CMD"}:
            continue
        if any(key == p or key.startswith(p) for p in FORWARDED_ENV_PREFIXES):
            env[key] = val
    env["DATA_DIR"] = remote_data_dir
    env["LORA_OUTPUT_DIR"] = remote_output_dir
    return env


def _run_remote(data_dir: Path, host: str) -> None:
    user = _env_str("GPU_SSH_USER")
    port = _env_str("GPU_SSH_PORT")
    key = _env_str("GPU_SSH_KEY")
    remote_dir = _env_str("GPU_REMOTE_DIR", "./holt-lora")
    remote_python = _env_str("GPU_PYTHON", "python3")
    stop_cmd = _env_str("INFERENCE_SERVICE_STOP_CMD")
    start_cmd = _env_str("INFERENCE_SERVICE_START_CMD")

    ssh_opts, target = _ssh_base_args(host, user, port, key)
    scp_opts: list[str] = []
    if port:
        scp_opts.extend(["-P", port])
    if key:
        scp_opts.extend(["-i", os.path.expanduser(key)])

    remote_data_dir = f"{remote_dir}/data"
    remote_output_dir = f"{remote_dir}/output"
    remote_scripts_dir = f"{remote_dir}/scripts"
    remote_lock = f"{remote_dir}/pipeline.lock"

    print(f"[remote] Preparing {target}:{remote_dir}...", flush=True)
    subprocess.run(
        [
            "ssh",
            *ssh_opts,
            target,
            f"mkdir -p {shlex.quote(remote_data_dir)} {shlex.quote(remote_output_dir)} {shlex.quote(remote_scripts_dir)}",
        ],
        check=True,
    )

    script_files = [
        str(SCRIPT_DIR / name)
        for name in ("train_lora.py", "export_gguf.py", "deploy_model.py")
    ]
    data_files = [str(data_dir / "training_pairs.jsonl"), str(data_dir / "stats.json")]
    subprocess.run(["scp", *scp_opts, *script_files, f"{target}:{remote_scripts_dir}/"], check=True)
    subprocess.run(["scp", *scp_opts, *data_files, f"{target}:{remote_data_dir}/"], check=True)

    forwarded = _collect_forwarded_env(remote_data_dir, remote_output_dir)
    exports = "\n".join(f"export {k}={shlex.quote(v)}" for k, v in sorted(forwarded.items()))

    cleanup_cmd = f"trap {shlex.quote(start_cmd)} EXIT" if start_cmd else ""
    stop_line = stop_cmd if stop_cmd else ""
    remote_script = "\n".join(
        part
        for part in [
            "set -eu",
            exports,
            f"exec 9>{shlex.quote(remote_lock)}",
            "flock -n 9 || { echo 'remote pipeline lock busy' >&2; exit 1; }",
            cleanup_cmd,
            stop_line,
            f"{shlex.quote(remote_python)} {shlex.quote(remote_scripts_dir + '/train_lora.py')}",
            f"{shlex.quote(remote_python)} {shlex.quote(remote_scripts_dir + '/export_gguf.py')}",
            f"{shlex.quote(remote_python)} {shlex.quote(remote_scripts_dir + '/deploy_model.py')}",
        ]
        if part
    )
    print(f"[remote] Running train -> export -> deploy on {target}...", flush=True)
    subprocess.run(["ssh", *ssh_opts, target, "sh", "-s"], input=remote_script, text=True, check=True)


def run_pipeline() -> dict[str, Any]:
    data_dir = Path(os.path.expanduser(_env_str("DATA_DIR", _env_str("OUTPUT_DIR", "./lora_data"))))
    output_dir = Path(os.path.expanduser(_env_str("LORA_OUTPUT_DIR", "./lora_output")))
    lock_file = Path(os.path.expanduser(_env_str("LORA_LOCK_FILE", str(output_dir / "pipeline.lock"))))
    python_bin = _env_str("PYTHON_BIN", sys.executable)
    ssh_host = _env_str("GPU_SSH_HOST")

    started_at = datetime.now(timezone.utc)
    status_path = output_dir / "pipeline_last_run.json"

    with _file_lock(lock_file):
        print("[extract] Extracting memories...", flush=True)
        extract_env = {**os.environ, "OUTPUT_DIR": str(data_dir), "DATA_DIR": str(data_dir)}
        subprocess.run(
            [python_bin, str(SCRIPT_DIR / "extract_memories.py")],
            env=extract_env,
            check=True,
        )

        stats_path = data_dir / "stats.json"
        stats = json.loads(stats_path.read_text(encoding="utf-8"))
        pairs_count = int(stats.get("pairs_count", 0))

        summary: dict[str, Any] = {
            "started_at": started_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
            "mode": "remote" if ssh_host else "local",
            "memories_count": int(stats.get("memories_count", 0)),
            "pairs_count": pairs_count,
            "skipped": False,
        }

        if pairs_count == 0:
            summary["skipped"] = True
            summary["reason"] = "no training pairs extracted"
        else:
            if ssh_host:
                _run_remote(data_dir, ssh_host)
            else:
                _run_local(python_bin)
            verify_res = _verify_final_endpoint()
            if verify_res is not None:
                summary["verify"] = verify_res

        finished_at = datetime.now(timezone.utc)
        summary["finished_at"] = finished_at.strftime("%Y-%m-%dT%H:%M:%SZ")
        summary["duration_seconds"] = round((finished_at - started_at).total_seconds(), 2)
        summary["ok"] = True

        output_dir.mkdir(parents=True, exist_ok=True)
        status_path.write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
        return summary


def main() -> int:
    try:
        summary = run_pipeline()
    except Exception as exc:
        print(f"run_pipeline failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(summary, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
