#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

bash scripts/seed.sh
bash scripts/collect_explain.sh

for st in 1 2 3 4; do
  bash scripts/run_stage.sh "$st" mixed
done

# Focused hot-key row-lock contention comparison (Stage 3 vs Stage 4)
bash scripts/run_stage.sh 3 hotkey
bash scripts/run_stage.sh 4 hotkey

echo "================================================================"
echo "==> All benchmarks complete! Results saved under ./results/"
echo "================================================================"
ls -lh results/
