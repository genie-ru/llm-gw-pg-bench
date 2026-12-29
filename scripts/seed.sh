#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
echo "==> Starting PostgreSQL 16 and seeding 5,000,000 rows..."
docker compose up -d postgres
until docker compose exec -T postgres pg_isready -U bench -d llmgw >/dev/null 2>&1; do
  sleep 1
done

time docker compose exec -T postgres psql -U bench -d llmgw -v ON_ERROR_STOP=1 -f /sql/01_schema_and_seed.sql
echo "==> Seed complete!"
