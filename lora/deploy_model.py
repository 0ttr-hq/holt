#!/usr/bin/env python3
"""Deploy and verify a quantized Holt GGUF model against a local inference server.

Supported INFERENCE_BACKEND values:
  magnitude (default)
  ollama
  llamacpp
  openai
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

DEFAULT_PROMPT = "Reply with OK if you are ready."
DEFAULT_CONTEXT_LENGTH = 65536


def _env_str(name: str, default: str) -> str:
    val = os.environ.get(name, "").strip()
    return val if val else default


def _env_int(name: str, default: int) -> int:
    val = os.environ.get(name, "").strip()
    return int(val) if val else default


def _default_inference_url(backend: str) -> str:
    if backend == "ollama":
        return "http://127.0.0.1:11434"
    return "http://127.0.0.1:8080"


def _resolve_gguf_path() -> Path:
    explicit = os.environ.get("GGUF_PATH", "").strip()
    if explicit:
        return Path(os.path.expanduser(explicit))
    output_dir = Path(os.path.expanduser(_env_str("LORA_OUTPUT_DIR", "./lora_output")))
    gguf_name = _env_str("GGUF_NAME", "holt-memory-q4_k_m.gguf")
    return output_dir / gguf_name


def _atomic_copy(src: Path, dst: Path) -> None:
    dst.parent.mkdir(parents=True, exist_ok=True)
    tmp = dst.with_suffix(dst.suffix + ".tmp")
    shutil.copy2(src, tmp)
    os.replace(tmp, dst)


def verify_chat_completions(
    endpoint_url: str,
    model: str,
    *,
    api_key: str = "",
    prompt: str = DEFAULT_PROMPT,
    timeout: float = 60.0,
) -> dict[str, Any]:
    """Send a chat completion probe to an OpenAI-compatible endpoint."""
    payload = {
        "model": model,
        "messages": [{"role": "user", "content": prompt}],
        "max_tokens": 32,
        "temperature": 0.0,
    }
    headers = {"Content-Type": "application/json"}
    if api_key:
        headers["Authorization"] = f"Bearer {api_key}"
    req = urllib.request.Request(
        endpoint_url,
        data=json.dumps(payload).encode("utf-8"),
        headers=headers,
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    choices = data.get("choices") or []
    reply = ""
    if choices:
        reply = str((choices[0].get("message") or {}).get("content", "")).strip()
    return {
        "endpoint": endpoint_url,
        "model": data.get("model", model),
        "reply": reply,
        "ok": bool(choices),
    }


def _run_json_cmd(args: list[str]) -> Any:
    proc = subprocess.run(args, capture_output=True, text=True, check=True)
    stdout = proc.stdout.strip()
    if not stdout:
        return None
    try:
        return json.loads(stdout)
    except ValueError:
        return stdout


def _extract_model_id(listing: Any, target_name: str, target_path: Path) -> str | None:
    entries: list[dict[str, Any]] = []
    if isinstance(listing, list):
        entries = [e for e in listing if isinstance(e, dict)]
    elif isinstance(listing, dict):
        for key in ("models", "items", "data"):
            val = listing.get(key)
            if isinstance(val, list):
                entries = [e for e in val if isinstance(e, dict)]
                break
    for entry in entries:
        model_id = str(entry.get("modelId") or entry.get("id") or "").strip()
        path_val = str(entry.get("path") or entry.get("filePath") or "")
        name_val = str(entry.get("name") or "")
        if not model_id:
            continue
        if target_path.name in path_val or target_name in model_id or target_name in name_val:
            return model_id
    return None


def _is_model_ready(status_payload: Any, model_id: str) -> bool:
    if isinstance(status_payload, str):
        return "ready" in status_payload.lower() and (not model_id or model_id in status_payload)
    if isinstance(status_payload, dict):
        state = str(status_payload.get("status") or status_payload.get("state") or "").lower()
        if state == "ready":
            return True
        models = status_payload.get("models")
        if isinstance(models, list):
            for entry in models:
                if not isinstance(entry, dict):
                    continue
                mid = str(entry.get("modelId") or entry.get("id") or "")
                mstate = str(entry.get("status") or entry.get("state") or "").lower()
                if mid == model_id and mstate == "ready":
                    return True
    return False


def deploy_magnitude(gguf_path: Path) -> dict[str, Any]:
    if not gguf_path.is_file():
        raise FileNotFoundError(f"GGUF file not found: {gguf_path}")

    deploy_dir = Path(os.path.expanduser(_env_str("DEPLOY_DIR", "./models")))
    cli = _env_str("MAGNITUDE_CLI", "magnitude")
    ctx_len = _env_int("DEPLOY_CONTEXT_LENGTH", DEFAULT_CONTEXT_LENGTH)
    discover_timeout = _env_int("MAGNITUDE_DISCOVER_TIMEOUT", 120)
    ready_timeout = _env_int("MAGNITUDE_READY_TIMEOUT", 180)
    inference_url = _env_str("INFERENCE_URL", _default_inference_url("magnitude")).rstrip("/")
    api_key = os.environ.get("INFERENCE_API_KEY", "").strip()
    prompt = _env_str("VERIFY_PROMPT", DEFAULT_PROMPT)

    dest = deploy_dir / gguf_path.name
    _atomic_copy(gguf_path, dest)

    subprocess.run([cli, "folders", "add", str(deploy_dir)], check=True)

    model_id: str | None = None
    deadline = time.monotonic() + discover_timeout
    while time.monotonic() < deadline:
        listing = _run_json_cmd([cli, "models", "list", "--json"])
        model_id = _extract_model_id(listing, gguf_path.stem, dest)
        if model_id:
            break
        time.sleep(3)
    if not model_id:
        raise TimeoutError(f"Timed out waiting for {cli} to discover {dest}")

    subprocess.run(
        [cli, "models", "configure", model_id, "--context-length", str(ctx_len)],
        check=True,
    )
    subprocess.run([cli, "models", "load", model_id], check=True)

    deadline = time.monotonic() + ready_timeout
    ready = False
    while time.monotonic() < deadline:
        status_payload = _run_json_cmd([cli, "models", "status", model_id, "--json"])
        if _is_model_ready(status_payload, model_id):
            ready = True
            break
        time.sleep(3)
    if not ready:
        raise TimeoutError(f"Timed out waiting for model {model_id} to reach Ready")

    verify = verify_chat_completions(
        f"{inference_url}/inference/v1/chat/completions",
        model_id,
        api_key=api_key,
        prompt=prompt,
    )
    return {
        "backend": "magnitude",
        "model_id": model_id,
        "deployed_gguf": str(dest),
        "context_length": ctx_len,
        "verify": verify,
    }


def build_ollama_modelfile(
    gguf_path: str | Path,
    context_length: int = DEFAULT_CONTEXT_LENGTH,
    system_prompt: str = "",
) -> str:
    """Build an Ollama Modelfile referencing the GGUF weights."""
    lines = [
        f"FROM {gguf_path}",
        f"PARAMETER num_ctx {int(context_length)}",
    ]
    if system_prompt.strip():
        escaped = system_prompt.replace('"""', '\\"\\"\\"')
        lines.append(f'SYSTEM """{escaped}"""')
    return "\n".join(lines) + "\n"


def deploy_ollama(gguf_path: Path) -> dict[str, Any]:
    if not gguf_path.is_file():
        raise FileNotFoundError(f"GGUF file not found: {gguf_path}")

    cli = _env_str("OLLAMA_CLI", "ollama")
    model_name = _env_str("DEPLOY_MODEL_NAME", "holt-memory")
    ctx_len = _env_int("DEPLOY_CONTEXT_LENGTH", DEFAULT_CONTEXT_LENGTH)
    system_prompt = os.environ.get("LORA_SYSTEM_PROMPT", "").strip()
    inference_url = _env_str("INFERENCE_URL", _default_inference_url("ollama")).rstrip("/")
    api_key = os.environ.get("INFERENCE_API_KEY", "").strip()
    prompt = _env_str("VERIFY_PROMPT", DEFAULT_PROMPT)

    modelfile_path = gguf_path.parent / "Modelfile"
    modelfile_path.write_text(
        build_ollama_modelfile(gguf_path, context_length=ctx_len, system_prompt=system_prompt),
        encoding="utf-8",
    )
    subprocess.run([cli, "create", model_name, "-f", str(modelfile_path)], check=True)

    verify = verify_chat_completions(
        f"{inference_url}/v1/chat/completions",
        model_name,
        api_key=api_key,
        prompt=prompt,
    )
    return {
        "backend": "ollama",
        "model_id": model_name,
        "deployed_gguf": str(gguf_path),
        "modelfile": str(modelfile_path),
        "context_length": ctx_len,
        "verify": verify,
    }


def deploy_openai_compatible(backend: str) -> dict[str, Any]:
    inference_url = _env_str("INFERENCE_URL", _default_inference_url(backend)).rstrip("/")
    model_name = _env_str("DEPLOY_MODEL_NAME", "holt-memory")
    api_key = os.environ.get("INFERENCE_API_KEY", "").strip()
    prompt = _env_str("VERIFY_PROMPT", DEFAULT_PROMPT)

    verify = verify_chat_completions(
        f"{inference_url}/v1/chat/completions",
        model_name,
        api_key=api_key,
        prompt=prompt,
    )
    return {
        "backend": backend,
        "model_id": verify["model"],
        "inference_url": inference_url,
        "verify": verify,
    }


def deploy() -> dict[str, Any]:
    backend = _env_str("INFERENCE_BACKEND", "magnitude").lower()
    output_dir = Path(os.path.expanduser(_env_str("LORA_OUTPUT_DIR", "./lora_output")))
    meta_path = Path(
        os.path.expanduser(_env_str("DEPLOY_META_PATH", str(output_dir / "deploy_meta.json")))
    )

    if backend == "magnitude":
        result = deploy_magnitude(_resolve_gguf_path())
    elif backend == "ollama":
        result = deploy_ollama(_resolve_gguf_path())
    elif backend in {"llamacpp", "openai"}:
        result = deploy_openai_compatible(backend)
    else:
        raise ValueError(
            f"Unsupported INFERENCE_BACKEND={backend!r}; expected magnitude, ollama, llamacpp, or openai"
        )

    result["deployed_at"] = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    meta_path.parent.mkdir(parents=True, exist_ok=True)
    meta_path.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    return result


def main() -> int:
    try:
        meta = deploy()
    except (Exception, urllib.error.URLError) as exc:
        print(f"deploy_model failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(meta, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
