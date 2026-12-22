#!/usr/bin/env python3
"""QLoRA fine-tuning (4-bit NF4) for consolidated Holt memory pairs.

Requires GPU ML dependencies: torch, transformers, datasets, peft, trl, bitsandbytes.
"""

from __future__ import annotations

import inspect
import json
import os
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any


def _env_str(name: str, default: str) -> str:
    val = os.environ.get(name, "").strip()
    return val if val else default


def _env_int(name: str, default: int) -> int:
    val = os.environ.get(name, "").strip()
    return int(val) if val else default


def _env_float(name: str, default: float) -> float:
    val = os.environ.get(name, "").strip()
    return float(val) if val else default


def load_config() -> dict[str, Any]:
    compute_dtype = _env_str("COMPUTE_DTYPE", "bf16").lower()
    if compute_dtype not in {"fp16", "bf16"}:
        raise ValueError(f"COMPUTE_DTYPE must be 'fp16' or 'bf16', got {compute_dtype!r}")
    targets = [
        m.strip()
        for m in _env_str(
            "LORA_TARGET_MODULES",
            "q_proj,k_proj,v_proj,o_proj,gate_proj,up_proj,down_proj",
        ).split(",")
        if m.strip()
    ]
    return {
        "base_model": _env_str("BASE_MODEL", "Qwen/Qwen3.5-9B"),
        "data_dir": Path(os.path.expanduser(_env_str("DATA_DIR", "./lora_data"))),
        "output_dir": Path(os.path.expanduser(_env_str("LORA_OUTPUT_DIR", "./lora_output"))),
        "lora_r": _env_int("LORA_R", 8),
        "lora_alpha": _env_int("LORA_ALPHA", 16),
        "lora_dropout": _env_float("LORA_DROPOUT", 0.05),
        "learning_rate": _env_float("LEARNING_RATE", 2e-4),
        "num_epochs": _env_float("NUM_EPOCHS", 3),
        "batch_size": _env_int("BATCH_SIZE", 1),
        "grad_accum": _env_int("GRAD_ACCUM", 8),
        "max_seq_len": _env_int("MAX_SEQ_LEN", 512),
        "max_gpu_memory_mib": _env_int("MAX_GPU_MEMORY_MIB", 9500),
        "max_cpu_memory_gib": _env_int("MAX_CPU_MEMORY_GIB", 32),
        "compute_dtype": compute_dtype,
        "target_modules": targets,
    }


def _render_example(messages: list[dict[str, str]], tokenizer: Any) -> str:
    if hasattr(tokenizer, "apply_chat_template"):
        try:
            return tokenizer.apply_chat_template(
                messages,
                tokenize=False,
                add_generation_prompt=False,
            )
        except Exception:
            pass
    parts: list[str] = []
    for msg in messages:
        role = msg.get("role", "user").upper()
        content = msg.get("content", "")
        parts.append(f"<|{role}|>\n{content}\n")
    return "\n".join(parts)


def train(cfg: dict[str, Any]) -> dict[str, Any]:
    import torch
    from datasets import Dataset
    from peft import LoraConfig, get_peft_model, prepare_model_for_kbit_training
    from transformers import AutoModelForCausalLM, AutoTokenizer, BitsAndBytesConfig
    from trl import SFTConfig, SFTTrainer

    pairs_path = cfg["data_dir"] / "training_pairs.jsonl"
    if not pairs_path.is_file():
        raise FileNotFoundError(f"Training data not found: {pairs_path}")

    raw_records: list[dict[str, Any]] = []
    with pairs_path.open("r", encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            raw_records.append(json.loads(line))
    if not raw_records:
        raise ValueError(f"No training examples found in {pairs_path}")

    output_dir: Path = cfg["output_dir"]
    adapter_dir = output_dir / "lora_adapter"
    checkpoints_dir = output_dir / "checkpoints"
    output_dir.mkdir(parents=True, exist_ok=True)

    torch_dtype = torch.bfloat16 if cfg["compute_dtype"] == "bf16" else torch.float16
    bnb_config = BitsAndBytesConfig(
        load_in_4bit=True,
        bnb_4bit_quant_type="nf4",
        bnb_4bit_use_double_quant=True,
        bnb_4bit_compute_dtype=torch_dtype,
    )

    tokenizer = AutoTokenizer.from_pretrained(cfg["base_model"], trust_remote_code=True)
    if tokenizer.pad_token is None:
        tokenizer.pad_token = tokenizer.eos_token

    texts = [_render_example(rec["messages"], tokenizer) for rec in raw_records]
    dataset = Dataset.from_dict({"text": texts})

    max_memory = {
        0: f"{cfg['max_gpu_memory_mib']}MiB",
        "cpu": f"{cfg['max_cpu_memory_gib']}GiB",
    }

    started_at = datetime.now(timezone.utc)
    model = AutoModelForCausalLM.from_pretrained(
        cfg["base_model"],
        quantization_config=bnb_config,
        device_map="auto",
        max_memory=max_memory,
        torch_dtype=torch_dtype,
        trust_remote_code=True,
    )
    model.config.use_cache = False
    model = prepare_model_for_kbit_training(model)

    lora_config = LoraConfig(
        r=cfg["lora_r"],
        lora_alpha=cfg["lora_alpha"],
        lora_dropout=cfg["lora_dropout"],
        bias="none",
        task_type="CAUSAL_LM",
        target_modules=cfg["target_modules"],
    )
    model = get_peft_model(model, lora_config)

    sft_kwargs: dict[str, Any] = {
        "output_dir": str(checkpoints_dir),
        "num_train_epochs": cfg["num_epochs"],
        "per_device_train_batch_size": cfg["batch_size"],
        "gradient_accumulation_steps": cfg["grad_accum"],
        "learning_rate": cfg["learning_rate"],
        "lr_scheduler_type": "cosine",
        "warmup_ratio": 0.05,
        "logging_steps": 10,
        "save_strategy": "epoch",
        "save_total_limit": 2,
        "fp16": cfg["compute_dtype"] == "fp16",
        "bf16": cfg["compute_dtype"] == "bf16",
        "gradient_checkpointing": True,
        "optim": "paged_adamw_8bit",
        "report_to": "none",
        "dataset_text_field": "text",
    }

    sig_params = inspect.signature(SFTConfig.__init__).parameters
    if "max_length" in sig_params:
        sft_kwargs["max_length"] = cfg["max_seq_len"]
    elif "max_seq_length" in sig_params:
        sft_kwargs["max_seq_length"] = cfg["max_seq_len"]

    training_args = SFTConfig(**sft_kwargs)
    trainer_kwargs: dict[str, Any] = {
        "model": model,
        "args": training_args,
        "train_dataset": dataset,
    }
    trainer_sig = inspect.signature(SFTTrainer.__init__).parameters
    if "processing_class" in trainer_sig:
        trainer_kwargs["processing_class"] = tokenizer
    elif "tokenizer" in trainer_sig:
        trainer_kwargs["tokenizer"] = tokenizer

    trainer = SFTTrainer(**trainer_kwargs)
    train_result = trainer.train()

    adapter_dir.mkdir(parents=True, exist_ok=True)
    model.save_pretrained(str(adapter_dir))
    tokenizer.save_pretrained(str(adapter_dir))

    finished_at = datetime.now(timezone.utc)
    meta = {
        "base_model": cfg["base_model"],
        "adapter_dir": str(adapter_dir),
        "examples_count": len(raw_records),
        "lora_r": cfg["lora_r"],
        "lora_alpha": cfg["lora_alpha"],
        "lora_dropout": cfg["lora_dropout"],
        "learning_rate": cfg["learning_rate"],
        "num_epochs": cfg["num_epochs"],
        "batch_size": cfg["batch_size"],
        "grad_accum": cfg["grad_accum"],
        "max_seq_len": cfg["max_seq_len"],
        "compute_dtype": cfg["compute_dtype"],
        "target_modules": cfg["target_modules"],
        "train_loss": float(train_result.training_loss),
        "started_at": started_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "finished_at": finished_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "duration_seconds": round((finished_at - started_at).total_seconds(), 2),
    }
    meta_path = output_dir / "training_meta.json"
    meta_path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
    return meta


def main() -> int:
    try:
        cfg = load_config()
        meta = train(cfg)
    except Exception as exc:
        print(f"train_lora failed: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(meta, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
