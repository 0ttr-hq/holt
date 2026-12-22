# Holt Nightly LoRA Consolidation Suite

Standalone, zero-hardcoded-path pipeline for distilling Holt memories into a quantized GGUF LoRA model and deploying it to any OpenAI-compatible local inference server.

## Pipeline Overview

```
extract_memories.py  -->  train_lora.py  -->  export_gguf.py  -->  deploy_model.py
  (Holt API / SQLite)     (4-bit NF4 QLoRA)   (merge + quantize)   (verify & load)
```

- `extract_memories.py` (stdlib only): pulls memories from Holt HTTP API (`/analytics` + paginated `/memories/index` + chunked `/memories/batch` of 50) or falls back directly to SQLite (`HOLT_DB` / `MEMORY_DB` / `--db`). Strips leading YAML frontmatter and writes chat-format SFT pairs to `training_pairs.jsonl` and `stats.json`.
- `train_lora.py`: runs 4-bit NF4 QLoRA fine-tuning with `transformers`, `peft`, `trl`, and `bitsandbytes`, saving `lora_adapter/` and `training_meta.json`.
- `export_gguf.py`: merges the LoRA adapter into the base model on CPU, runs `llama.cpp`'s `convert_hf_to_gguf.py`, quantizes via `llama-quantize`, updates `training_meta.json`, and cleans up temporary merged weights.
- `deploy_model.py` (stdlib only): deploys and probes the resulting model via `magnitude`, `ollama`, `llamacpp`, or `openai`, writing `deploy_meta.json`.
- `run_pipeline.py` (stdlib only): end-to-end orchestrator supporting local GPU execution (default) and remote SSH GPU hosts (`GPU_SSH_HOST`).
- `nightly_cron.py` (stdlib only): thin cron wrapper with configurable `LORA_PIPELINE_TIMEOUT` (default `7200`s) and optional log file output.

## Requirements

- **Extraction, deploy, orchestration, tests**: Python 3.10+ standard library only.
- **Training & GGUF export** (GPU host): `torch`, `transformers`, `datasets`, `peft`, `trl`, `bitsandbytes`, plus a checkout/build of `llama.cpp` (`convert_hf_to_gguf.py` and `llama-quantize`).

## Configuration

### Extraction (`extract_memories.py`)

| Variable | Default | Description |
| --- | --- | --- |
| `HOLT_URL` / `MEMORY_SERVICE_URL` | *(unset)* | Holt HTTP base URL; if unset, falls back to SQLite |
| `HOLT_TOKEN` / `MEMORY_SERVICE_TOKEN` | *(unset)* | Holt bearer token |
| `HOLT_TOKEN_FILE` / `MEMORY_SERVICE_TOKEN_FILE` | *(unset)* | File containing Holt bearer token |
| `HOLT_CALLER` | `lora-extract` | Value sent in `X-Holt-Caller` |
| `HOLT_DB` / `MEMORY_DB` / `MEMORY_SERVICE_DB` | `~/.memory-service/memory.db` | SQLite fallback path (or pass `--db`) |
| `LORA_BUCKET` | *(all)* | Optional bucket filter (`personal` or `team`) |
| `LORA_SCOPE` | *(all)* | Optional scope filter |
| `OUTPUT_DIR` / `DATA_DIR` | `./lora_data` | Directory for `training_pairs.jsonl` and `stats.json` |
| `LORA_SYSTEM_PROMPT` | Generic assistant prompt | System message included in each chat example |
| `LORA_ANALYTICS_BOOST` | `1` | Set to `0` to disable extra reinforcement pairs |
| `LORA_BOOST_MIN_OCCURRENCES` | `2` | Occurrence threshold for reinforcement pairs |
| `LORA_BOOST_MAX_EXTRA` | `3` | Maximum extra reinforcement pairs per memory |

### Training (`train_lora.py`)

| Variable | Default | Description |
| --- | --- | --- |
| `BASE_MODEL` | `Qwen/Qwen3.5-9B` | Hugging Face model ID or local path |
| `DATA_DIR` | `./lora_data` | Input directory containing `training_pairs.jsonl` |
| `LORA_OUTPUT_DIR` | `./lora_output` | Output directory for adapter and metadata |
| `LORA_R` | `8` | LoRA rank |
| `LORA_ALPHA` | `16` | LoRA scaling factor |
| `LORA_DROPOUT` | `0.05` | LoRA dropout probability |
| `LEARNING_RATE` | `2e-4` | Optimizer learning rate |
| `NUM_EPOCHS` | `3` | Training epochs |
| `BATCH_SIZE` | `1` | Per-device train batch size |
| `GRAD_ACCUM` | `8` | Gradient accumulation steps |
| `MAX_SEQ_LEN` | `512` | Maximum sequence length |
| `MAX_GPU_MEMORY_MIB` | `9500` | GPU memory cap passed to `max_memory` |
| `MAX_CPU_MEMORY_GIB` | `32` | CPU offload memory cap |
| `COMPUTE_DTYPE` | `bf16` | `bf16` or `fp16` |
| `LORA_TARGET_MODULES` | `q_proj,k_proj,v_proj,o_proj,gate_proj,up_proj,down_proj` | Comma-separated target module names |

### GGUF Export (`export_gguf.py`)

| Variable | Default | Description |
| --- | --- | --- |
| `LLAMA_CPP_SRC` | `./llama.cpp` | Path containing `convert_hf_to_gguf.py` |
| `LLAMA_CPP_DIR` | *(auto)* | Directory containing `llama-quantize` |
| `GGUF_QUANT` | `Q4_K_M` | Quantization format |
| `GGUF_NAME` | `holt-memory-q4_k_m.gguf` | Output GGUF filename under `LORA_OUTPUT_DIR` |
| `GGUF_OUTTYPE` | `f16` | Intermediate conversion dtype |
| `KEEP_MERGED` | `0` | Set to `1` to retain `merged_hf/` |

### Deployment (`deploy_model.py`)

| Variable | Default | Description |
| --- | --- | --- |
| `INFERENCE_BACKEND` | `magnitude` | `magnitude`, `ollama`, `llamacpp`, or `openai` |
| `GGUF_PATH` | `<LORA_OUTPUT_DIR>/<GGUF_NAME>` | Explicit path to GGUF artifact |
| `DEPLOY_DIR` | `./models` | Target directory for `magnitude` deployments |
| `DEPLOY_MODEL_NAME` | `holt-memory` | Model name for `ollama`, `llamacpp`, `openai` |
| `DEPLOY_CONTEXT_LENGTH` | `65536` | Context window configured on load |
| `MAGNITUDE_CLI` | `magnitude` | Magnitude CLI executable name or path |
| `OLLAMA_CLI` | `ollama` | Ollama CLI executable name or path |
| `INFERENCE_URL` | `http://127.0.0.1:8080` (`11434` for `ollama`) | Inference server base URL |
| `INFERENCE_API_KEY` | *(unset)* | Optional Bearer token for verification calls |
| `VERIFY_PROMPT` | `Reply with OK if you are ready.` | Smoke-test prompt sent after load |
| `DEPLOY_META_PATH` | `<LORA_OUTPUT_DIR>/deploy_meta.json` | Deployment metadata output path |

### Orchestration (`run_pipeline.py` & `nightly_cron.py`)

| Variable | Default | Description |
| --- | --- | --- |
| `GPU_SSH_HOST` | *(unset)* | Enable remote SSH GPU mode when set |
| `GPU_SSH_USER` | *(unset)* | SSH username for remote mode |
| `GPU_SSH_PORT` | *(unset)* | SSH port for remote mode |
| `GPU_SSH_KEY` | *(unset)* | SSH private key path |
| `GPU_REMOTE_DIR` | `./holt-lora` | Remote working directory |
| `GPU_PYTHON` | `python3` | Python executable on the remote GPU host |
| `LORA_LOCK_FILE` | `<LORA_OUTPUT_DIR>/pipeline.lock` | Lockfile preventing overlapping runs |
| `INFERENCE_SERVICE_STOP_CMD` | *(unset)* | Optional shell command run before training |
| `INFERENCE_SERVICE_START_CMD` | *(unset)* | Optional shell command guaranteed after training |
| `VERIFY_ENDPOINT_URL` | *(unset)* | Optional post-pipeline `/v1/chat/completions` probe URL |
| `LORA_PIPELINE_TIMEOUT` | `7200` | Timeout in seconds enforced by `nightly_cron.py` |
| `LORA_LOG_FILE` | *(stdout/stderr)* | Optional append-only log file path for cron runs |

## Usage

Run extraction from a live Holt server:

```bash
HOLT_URL=http://127.0.0.1:8790 \
HOLT_TOKEN_FILE=~/.memory-service/token \
OUTPUT_DIR=./lora_data \
python3 lora/extract_memories.py
```

Run the full local pipeline:

```bash
HOLT_URL=http://127.0.0.1:8790 \
HOLT_TOKEN_FILE=~/.memory-service/token \
INFERENCE_BACKEND=ollama \
INFERENCE_URL=http://127.0.0.1:11434 \
python3 lora/run_pipeline.py
```

Example nightly cron entry:

```cron
0 3 * * * HOLT_URL=http://127.0.0.1:8790 HOLT_TOKEN_FILE=$HOME/.memory-service/token LORA_LOG_FILE=$HOME/.memory-service/lora.log /usr/bin/python3 /path/to/holt/lora/nightly_cron.py
```

## Tests

Run the offline stdlib-only test suite from the repository root:

```bash
python3 -m unittest discover -s lora -v
```
