#!/usr/bin/env bash
set -euo pipefail

STAGE="${1:?usage: run_stage.sh <1|2|3|4> [mixed|hotkey]}"
MODE="${2:-mixed}"
cd "$(dirname "$0")/.."
mkdir -p results

echo "================================================================"
echo "==> Preparing Stage ${STAGE} (mode=${MODE})"
echo "================================================================"

# Configure DB indexes and gateway connection topology per stage.
if [[ "$STAGE" -le 2 ]]; then
  docker compose exec -T postgres psql -U bench -d llmgw -v ON_ERROR_STOP=1 -f /sql/02_drop_indexes.sql >/dev/null
  export DATABASE_URL="postgres://bench:bench@postgres:5432/llmgw?sslmode=disable"
  export DB_SIMPLE_PROTOCOL="false"
  if [[ "$STAGE" -eq 1 ]]; then
    export DB_MAX_OPEN_CONNS="20"
    export DB_MAX_IDLE_CONNS="20"
  else
    export DB_MAX_OPEN_CONNS="40"
    export DB_MAX_IDLE_CONNS="40"
  fi
else
  docker compose exec -T postgres psql -U bench -d llmgw -v ON_ERROR_STOP=1 -f /sql/03_create_indexes.sql
  export DATABASE_URL="postgres://bench:bench@pgbouncer:5432/llmgw?sslmode=disable"
  export DB_SIMPLE_PROTOCOL="true"
  export DB_MAX_OPEN_CONNS="80"
  export DB_MAX_IDLE_CONNS="80"
fi
export STAGE

docker compose up -d pgbouncer mock-llm
docker compose up -d --force-recreate gateway

for _ in $(seq 1 30); do
  if curl -sf http://127.0.0.1:18080/healthz >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

# Reset pg_stat_statements before run.
docker compose exec -T postgres psql -U bench -d llmgw -c "SELECT pg_stat_statements_reset();" >/dev/null

# Extract exact keyset cursors at OFFSET 50000 for apples-to-apples Stage 3/4 reads.
CURSOR_T1_TS=""
CURSOR_T1_ID=""
CURSOR_T2_TS=""
CURSOR_T2_ID=""
if [[ "$STAGE" -ge 3 ]]; then
  read -r CURSOR_T1_TS CURSOR_T1_ID < <(docker compose exec -T postgres psql -U bench -d llmgw -At -F' ' -c \
    "SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), id FROM audit_logs WHERE tenant_id=1 ORDER BY created_at DESC, id DESC OFFSET 49999 LIMIT 1;")
  read -r CURSOR_T2_TS CURSOR_T2_ID < <(docker compose exec -T postgres psql -U bench -d llmgw -At -F' ' -c \
    "SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'), id FROM audit_logs WHERE tenant_id=2 ORDER BY created_at DESC, id DESC OFFSET 49999 LIMIT 1;")
fi

OUT_PREFIX="stage${STAGE}_${MODE}"
ACTIVITY_LOG="results/${OUT_PREFIX}_pg_activity.txt"
: > "$ACTIVITY_LOG"

# Background sampler capturing pg_stat_activity wait_events & Go pool stats mid-load!
(
  sleep 8
  for snap in 1 2 3; do
    echo "--- Snapshot #${snap} ($(date -u +%H:%M:%SZ)) ---" >> "$ACTIVITY_LOG"
    docker compose exec -T postgres psql -U bench -d llmgw -c \
      "SELECT state, wait_event_type, wait_event, count(*) FROM pg_stat_activity WHERE datname='llmgw' AND pid <> pg_backend_pid() GROUP BY 1,2,3 ORDER BY 4 DESC;" \
      >> "$ACTIVITY_LOG" 2>&1 || true
    echo "Go /debug/stats:" >> "$ACTIVITY_LOG"
    curl -s http://127.0.0.1:18080/debug/stats >> "$ACTIVITY_LOG" 2>&1 || true
    echo "" >> "$ACTIVITY_LOG"
    sleep 7
  done
) &
SAMPLER_PID=$!

if [[ "$MODE" == "hotkey" ]]; then
  docker compose --profile bench run --rm \
    -e BASE_URL="http://gateway:8080" \
    -e HOT_RATE="${HOT_RATE:-220}" \
    -e DURATION="${DURATION:-25s}" \
    -e HOT_LLM_LATENCY_MS="${HOT_LLM_LATENCY_MS:-15}" \
    k6 run --summary-export="/results/${OUT_PREFIX}_k6.json" /scripts/hotkey_lock_stress.js
else
  docker compose --profile bench run --rm \
    -e BASE_URL="http://gateway:8080" \
    -e STAGE="${STAGE}" \
    -e READ_RATE="${READ_RATE:-80}" \
    -e WRITE_RATE="${WRITE_RATE:-40}" \
    -e DURATION="${DURATION:-35s}" \
    -e DEEP_OFFSET="50000" \
    -e CURSOR_T1_TS="${CURSOR_T1_TS}" \
    -e CURSOR_T1_ID="${CURSOR_T1_ID}" \
    -e CURSOR_T2_TS="${CURSOR_T2_TS}" \
    -e CURSOR_T2_ID="${CURSOR_T2_ID}" \
    k6 run --summary-export="/results/${OUT_PREFIX}_k6.json" /scripts/mixed_open_model.js
fi

wait "$SAMPLER_PID" || true

# Save final Go gateway stats + pg_stat_statements top queries.
curl -s http://127.0.0.1:18080/debug/stats > "results/${OUT_PREFIX}_gateway_stats.json"
docker compose exec -T postgres psql -U bench -d llmgw -c \
  "SELECT calls, round(mean_exec_time::numeric,2) AS mean_ms, round(max_exec_time::numeric,2) AS max_ms, left(regexp_replace(query, '\s+', ' ', 'g'), 90) AS query FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 8;" \
  > "results/${OUT_PREFIX}_pg_stat_statements.txt"

echo "==> Finished Stage ${STAGE} (${MODE}). Saved results/${OUT_PREFIX}_*"
