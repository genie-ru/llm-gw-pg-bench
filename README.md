# llm-gw-pg-bench

English | [日本語](./README.ja.md)

**Reproducible k6 Open-Model + PostgreSQL 16 (5,000,000 rows) + Go LLM Gateway high-load benchmark lab.**

Companion benchmark repository for the full write-up: [Go LLM ゲートウェイ × PostgreSQL 500 万行の k6 Open Model 高負荷ベンチマーク](https://genieru.dev/articles/k6-postgres-5m-llm-gateway-bottleneck).

Demonstrates how real production bottlenecks **migrate** across 4 progressive architecture stages under fixed container resource caps (`Postgres: 2 CPU / 2GB RAM / 512MB shared_buffers / 512MB shm`, `Go Gateway: 2 CPU / 512MB RAM`, `k6: constant-arrival-rate` Open Model):

1. **Stage 1 (`naive`)**: DB transaction + `FOR UPDATE` held open across a slow external LLM call (250–450ms) **+** unindexed deep `OFFSET 50000` scan on 5M rows (`MaxOpenConns=20`).
2. **Stage 2 (`tx-split`)**: External LLM HTTP call moved completely outside the DB transaction (`MaxOpenConns=40`). `idle in transaction` & `Lock:tuple` disappear, revealing `LWLock:BufferMapping` Seq-Scan saturation.
3. **Stage 3 (`index-keyset-pgbouncer`)**: Composite covering index (`INCLUDE`) **+** Keyset cursor pagination (same logical page 2,501) **+** PgBouncer Transaction Pooling (`DEFAULT_POOL_SIZE=25`, `RESERVE=5`, Go `MaxOpenConns=80`, `SimpleProtocol`).
4. **Stage 4 (`batch-quota-flush`)**: In-memory per-tenant quota delta aggregation + 100ms batched multi-row `INSERT` / `UPDATE ... FROM (VALUES ...)` keeping `synchronous_commit=on` durability while compressing 220 commits/s into 10 batched commits/s.

---

## Verified Real Measurements (Apple Silicon Docker, Postgres 16: 2 CPU / 2GB RAM, 5M rows / 578 MB)

### 1. `EXPLAIN (ANALYZE, BUFFERS)` — Deep Page 2,501 (`tenant_id = 1`, 1.25M rows)

| Query Strategy | Execution Plan | Shared Buffers | I/O Time | Execution Time | Speedup (cold→warm) |
| --- | --- | ---: | ---: | ---: | ---: |
| No Index + `OFFSET 50000` | Parallel Seq Scan + top-N heapsort (14MB×3) | `60,329 pages` (~471 MB) | `931.3 ms` (3 workers sum) | **847.98 ms** | 1× |
| Covering Index + `OFFSET 50000` | Index Only Scan (`Heap Fetches: 0`, scans 50,020 / skips 50,000) | `472 pages` (~3.7 MB) | `7.9 ms` | **17.97 ms** | 47× |
| Covering Index + Keyset Cursor | Index Only Scan (`Heap Fetches: 0`, 20 rows) | **`5 pages`** (40 KB) | `0.007 ms` | **`0.116 ms`** | **7,310×** |

### 2. Isolated TX-Hold Bystander Collapse (Covering Index + Keyset Active, `MaxOpenConns = 20`, 25s)

| Condition | Read p50 | Read p99 | Read Err | Write p50 | Write p99 | Write Err | Dropped | `db.Stats().WaitCount` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 1** (LLM inside `FOR UPDATE` TX) | 10.00 s | **10.21 s** | **56.3%** | 10.00 s | **10.23 s** | **76.0%** | **1,497** | **1,435** |
| **Stage 2** (LLM moved outside TX) | **1.2 ms** | **9.61 ms** | **0.0%** | **357.3 ms** | **456.1 ms** | **0.0%** | **0** | **0** |

### 3. Combined Mixed Open-Model Load (`Read 80 req/s + Write 40 req/s`, `250–450ms` Mock LLM, 35s)

| Stage | Go `MaxOpenConns` | Read p50 | Read p99 | Read Err | Write p50 | Write p99 | Write Err | Dropped | DB WaitCount | Dominant `pg_stat_activity` Wait |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Stage 1** | 20 (direct) | 10.00 s | 10.01 s | 94.7% | 10.00 s | 10.01 s | 86.3% | 2,319 | 1,961 | `Lock:tuple (8)`, `Lock:transactionid (2)`, `idle in tx (2)`, `LWLock:BufferMapping (14)` |
| **Stage 2** | 40 (direct) | 10.00 s | 13.35 s | **99.8%** | 10.00 s | 13.30 s | **98.1%** | **2,415** | **2,098** | `LWLock:BufferMapping (27)`, `IO:DataFileRead (10)` *(Lock & idle-in-tx gone)* |
| **Stage 3** | 80 (via PgBouncer) | **1.1 ms** | **7.4 ms** | **0.0%** | **349.9 ms** | **454.5 ms** | **0.0%** | **0** | **0** | `Client:ClientRead` (idle) |
| **Stage 4** | 80 (via PgBouncer) | **1.7 ms** | **8.4 ms** | **0.0%** | **353.3 ms** | **451.3 ms** | **0.0%** | **0** | **0** | `Client:ClientRead` (batched writes) |

### 4. Single-Row Update Concentration (`220 req/s` 100% on `tenant_id = 1`, `15ms` fast LLM) — WAL Sync Isolation

| Stage / Control | Write p50 | Write p95 | Write p99 | Max | Dropped | Go Open Conns (to PgBouncer / max 80) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 3** (initial 25s, `sync=on`) | 16.9 ms | 31.5 ms | **308.7 ms** | 506.4 ms | 16 | **74** (PG backend cap 30) |
| **Stage 3** (warm 20s, `sync=on`) | 16.9 ms | 58.2 ms | **580.4 ms** | 914.1 ms | 64 | **80** (saturated) |
| **Stage 3** (warm 20s, `sync=off` control) | 16.7 ms | 18.0 ms | **26.6 ms** | **52.2 ms** | **0** | **68** |
| **Stage 4** (25s, `sync=on` + 100ms batch) | **16.0 ms** | **17.6 ms** | **27.5 ms** | **111.8 ms** | **0** | **1** (251 batches / 5,501 rows) |

---

## Quick Start (100% Reproducible via Docker Compose)

Only Docker + Docker Compose are required (no local `k6` or `psql` installation needed; local dummy DB credentials are `bench:bench`):

```bash
# 1. Build Go gateway & mock-llm images and seed 5,000,000 rows (~33s)
docker compose build
bash scripts/seed.sh

# 2. Capture EXPLAIN (ANALYZE, BUFFERS) plans + run all 4 stages + hot-key stress
bash scripts/run_all.sh

# 3. Print Markdown summary table from results/*.json
python3 scripts/summarize.py
```

## License

MIT
