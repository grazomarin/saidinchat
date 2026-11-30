#!/usr/bin/env bash
# Install the GigaAM worker: its environment and the model.
# The model repo ships Python that runs on load, so the revision stays pinned.
set -euo pipefail
cd "$(dirname "$0")"

uv sync --frozen
[ -f model/model.safetensors ] || uv run --frozen python -c "
from huggingface_hub import snapshot_download
snapshot_download('ai-sage/GigaAM-Multilingual-v2',
                  revision='c21483b5e185ff32f6fb2e2c801f92f4e7fbfee8', local_dir='model')"
