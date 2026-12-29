#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
mkdir -p results

echo "==> Capturing EXPLAIN (ANALYZE, BUFFERS) comparison on 5M-row audit_logs..."

# 1. Without index (OFFSET 50000)
docker compose exec -T postgres psql -U bench -d llmgw -v ON_ERROR_STOP=1 -f /sql/02_drop_indexes.sql >/dev/null
docker compose exec -T postgres psql -U bench -d llmgw -c \
  "EXPLAIN (ANALYZE, BUFFERS) SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at FROM audit_logs WHERE tenant_id = 1 ORDER BY created_at DESC, id DESC OFFSET 50000 LIMIT 20;" \
  > results/explain_stage1_no_index_offset.txt

# 2. With composite covering index (OFFSET 50000 vs Keyset at same logical page 2500)
docker compose exec -T postgres psql -U bench -d llmgw -v ON_ERROR_STOP=1 -f /sql/03_create_indexes.sql >/dev/null
docker compose exec -T postgres psql -U bench -d llmgw -c \
  "EXPLAIN (ANALYZE, BUFFERS) SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at FROM audit_logs WHERE tenant_id = 1 ORDER BY created_at DESC, id DESC OFFSET 50000 LIMIT 20;" \
  > results/explain_stage3_index_offset.txt

read -r CTS CID < <(docker compose exec -T postgres psql -U bench -d llmgw -At -F' ' -c \
  "SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), id FROM audit_logs WHERE tenant_id=1 ORDER BY created_at DESC, id DESC OFFSET 49999 LIMIT 1;")

docker compose exec -T postgres psql -U bench -d llmgw -c \
  "EXPLAIN (ANALYZE, BUFFERS) SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at FROM audit_logs WHERE tenant_id = 1 AND (created_at, id) < ('${CTS}'::timestamptz, ${CID}) ORDER BY created_at DESC, id DESC LIMIT 20;" \
  > results/explain_stage3_index_keyset.txt

echo "==> Saved EXPLAIN plans to results/explain_*.txt"
