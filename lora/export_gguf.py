#!/usr/bin/env python3
"""Merge a Holt LoRA adapter on CPU, convert to GGUF, and quantize."""

from __future__ import annotations

import hashlib
import json
import os
import shutil
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


def _env_str(name: str, default: str) -> str:
    val = os.environ.get(name, "").strip()
    return val if val else default


def _env_bool(name: str, default: bool = False) -> bool:
    raw = os.environ.get(name)
    if raw is None or raw.strip() == "":
        return default
    return raw.strip().lower() not in {"0", "false", "no", "off"}


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _find_llama_cpp_converter(llama_cpp_src: Path, llama_cpp_dir: Path | None) -> Path:
    candidates = [llama_cpp_src / "convert_hf_to_gguf.py"]
    if llama_cpp_dir is not None:
        candidates.append(llama_cpp_dir / "convert_hf_to_gguf.py")
    for cand in candidates:
        if cand.is_file():
            return cand
    raise FileNotFoundError(
        f"convert_hf_to_gguf.py not found under {llama_cpp_src} (set LLAMA_CPP_SRC)"
    )


def _find_quantizer(llama_cpp_src: Path, llama_cpp_dir: Path | None) -> str:
    search_dirs: list[Path] = []
    if llama_cpp_dir is not None:
        search_dirs.append(llama_cpp_dir)
    search_dirs.extend([llama_cpp_src / "build" / "bin", llama_cpp_src])

    for directory in search_dirs:
        for name in ("llama-quantize", "quantize"):
            candidate = directory / name
            if candidate.is_file() and os.access(candidate, os.X_OK):
                return str(candidate)
    for name in ("llama-quantize", "quantize"):
        found = shutil.which(name)
        if found:
            return found
    raise FileNotFoundError(
        "llama-quantize binary not found (set LLAMA_CPP_DIR or install on PATH)"
    )


def export_gguf() -> dict[str, Any]:
    import torch
    from peft import PeftModel
    from transformers import AutoModelForCausalLM, AutoTokenizer

    output_dir = Path(os.path.expanduser(_env_str("LORA_OUTPUT_DIR", "./lora_output")))
    adapter_dir = output_dir / "lora_adapter"
    meta_path = output_dir / "training_meta.json"
    if not adapter_dir.is_dir():
        raise FileNotFoundError(f"LoRA adapter directory not found: {adapter_dir}")

    meta: dict[str, Any] = {}
    if meta_path.is_file():
        meta = json.loads(meta_path.read_text(encoding="utf-8"))

    base_model = _env_str("BASE_MODEL", str(meta.get("base_model", "Qwen/Qwen3.5-9B")))
    llama_cpp_src = Path(os.path.expanduser(_env_str("LLAMA_CPP_SRC", "./llama.cpp")))
    raw_llama_dir = os.environ.get("LLAMA_CPP_DIR", "").strip()
    llama_cpp_dir = Path(os.path.expanduser(raw_llama_dir)) if raw_llama_dir else None
    quant = _env_str("GGUF_QUANT", "Q4_K_M")
    gguf_name = _env_str("GGUF_NAME", "holt-memory-q4_k_m.gguf")
    outtype = _env_str("GGUF_OUTTYPE", "f16")
    keep_merged = _env_bool("KEEP_MERGED", False)

    converter = _find_llama_cpp_converter(llama_cpp_src, llama_cpp_dir)
    quantizer = _find_quantizer(llama_cpp_src, llama_cpp_dir)

    merged_dir = output_dir / "merged_hf"
    intermediate_gguf = output_dir / f".intermediate-{outtype}.gguf"
    final_gguf = output_dir / gguf_name

    output_dir.mkdir(parents=True, exist_ok=True)
    if merged_dir.exists():
        shutil.rmtree(merged_dir)

    try:
        print(f"Merging {adapter_dir} into {base_model} on CPU...", flush=True)
        tokenizer = AutoTokenizer.from_pretrained(base_model, trust_remote_code=True)
        base = AutoModelForCausalLM.from_pretrained(
            base_model,
            device_map={"": "cpu"},
            torch_dtype=torch.float16,
            low_cpu_mem_usage=True,
            trust_remote_code=True,
        )
        peft_model = PeftModel.from_pretrained(base, str(adapter_dir))
        merged = peft_model.merge_and_unload()
        merged_dir.mkdir(parents=True, exist_ok=True)
        merged.save_pretrained(str(merged_dir), safe_serialization=True)
        tokenizer.save_pretrained(str(merged_dir))
        del merged, peft_model, base

        print(f"Converting merged model via {converter} ({outtype})...", flush=True)
        subprocess.run(
            [
                sys.executable,
                str(converter),
                str(merged_dir),
                "--outfile",
                str(intermediate_gguf),
                "--outtype",
                outtype,
            ],
            check=True,
        )

        print(f"Quantizing to {quant} -> {final_gguf}...", flush=True)
        subprocess.run(
            [quantizer, str(intermediate_gguf), str(final_gguf), quant],
            check=True,
        )

        meta.update(
            {
                "base_model": base_model,
                "gguf_path": str(final_gguf),
                "gguf_name": gguf_name,
                "gguf_quant": quant,
                "gguf_size_bytes": final_gguf.stat().st_size,
                "gguf_sha256": _sha256_file(final_gguf),
                "exported_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            }
        )
        meta_path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
        return meta
    finally:
        if intermediate_gguf.exists():
            intermediate_gguf.unlink()
        if not keep_merged and merged_dir.exists():
            shutil.rmtree(merged_dir, ignore_errors=True)


def main() -> int:
    try:
        meta = export_gguf()
    except Exception as exc:
        print(f"export_gguf failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(meta, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
