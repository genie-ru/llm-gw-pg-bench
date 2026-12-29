# llm-gw-pg-bench

English | [日本語](./README.ja.md)

**Reproducible k6 Open-Model + PostgreSQL 16 (5,000,000 rows, 2 CPU / 2GB) + Go LLM Gateway bottleneck benchmark lab.**

Companion benchmark repository for the full write-up: [Go LLM ゲートウェイ × PostgreSQL 500 万行の k6 Open Model ボトルネック実測](https://genieru.dev/articles/k6-postgres-5m-llm-gateway-bottleneck).

Demonstrates how production bottlenecks **migrate** across 4 progressive architecture stages under fixed container resource caps (`Postgres: 2 CPU / 2GB RAM / 512MB shared_buffers / 512MB shm`, `Go Gateway: 2 CPU / 512MB RAM`, `k6: constant-arrival-rate` Open Model at `120–220 req/s`):

1. **Stage 1 (`naive`)**: DB transaction + `FOR UPDATE` held open across a slow external LLM call (250–450ms) **+** unindexed deep `OFFSET 50000` scan on 5M rows (`MaxOpenConns=20`).
2. **Stage 2 (`tx-split`)**: External LLM HTTP call moved completely outside the DB transaction (`MaxOpenConns=40`). `idle in transaction` & `Lock:tuple` disappear, while unindexed Seq Scan saturates `LWLock:BufferMapping`.
3. **Stage 3 (`index-keyset-pgbouncer`)**: Composite covering index (`INCLUDE`) **+** Keyset cursor pagination (same logical page 2,501) **+** PgBouncer Transaction Pooling (`DEFAULT_POOL_SIZE=25`, `RESERVE=5`, Go `MaxOpenConns=80`, `SimpleProtocol`).
4. **Stage 4 (`async-write-behind-batch`)**: Asynchronous write-behind (non-blocking HTTP response) + 100ms per-tenant quota delta aggregation (`UPDATE ... FROM (VALUES ...) RETURNING`) & bulk multi-row `INSERT`, compressing 220 commits/s into 10 batched commits/s and removing DB connections from the request path (trade-off: up to 100ms uncommitted window on gateway crash).

---

## Verified Real Measurements (Apple Silicon Docker, Postgres 16: 2 CPU / 2GB RAM, 5M rows / 578 MB)

### 1. `EXPLAIN (ANALYZE, BUFFERS)` — Deep Page 2,501 (`tenant_id = 1`, 1.25M rows, Warm-vs-Warm 2nd Run)

| Query Strategy | Execution Plan | Shared Buffers (Warm) | I/O Time (3-Worker Sum) | Execution Time (Warm) | Cold Ref. |
| --- | --- | ---: | ---: | ---: | ---: |
| Seq Scan + `OFFSET 50000` | Parallel Seq Scan + top-N heapsort (14MB×3) | `60,910 pages` (~476 MB) | `543.4 ms` | **706.9 ms** (1×) | `847.98 ms` (`60,329 pages`) |
| Covering Index + `OFFSET 50000` | Index Only Scan (`Heap Fetches: 0`, scans 50,020 / skips 50,000) | `776 pages` (~6.1 MB, all hit) | `0.0 ms` | **8.07 ms** (~88×) | `17.97 ms` (`472 pages`) |
| Covering Index + Keyset Cursor | Index Only Scan (`Heap Fetches: 0`, 20 rows) | **`5 pages`** (40 KB, all hit) | `0.0 ms` | **`0.034 ms`** (~237× vs Index+OFFSET) | `0.116 ms` (`5 pages`) |

### 2. Isolated TX-Hold Bystander Collapse (Covering Index + Keyset Active, `MaxOpenConns = 20`, 25s)

| Condition | Read p50 | Read p99 | Read Err | Write p50 | Write p99 | Write Err | Dropped | `db.Stats().WaitCount` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 1** (LLM inside `FOR UPDATE` TX) | 10.00 s | **10.21 s** | **56.3%** | 10.00 s | **10.23 s** | **76.0%** | **1,497** | **1,435** |
| **Stage 2** (LLM moved outside TX) | **1.2 ms** | **9.61 ms** | **0.0%** | **357.3 ms** | **456.1 ms** | **0.0%** | **0** | **0** |

### 3. Combined Mixed Open-Model Load (`Read 80 req/s + Write 40 req/s`, `250–450ms` Mock LLM, 35s)

| Stage | Go `MaxOpenConns` | Read p50 | Read p99 | Read Err | Write p50 | Write p99 | Write Err | Dropped | DB WaitCount | Dominant `pg_stat_activity` Wait |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Stage 1** | 20 (direct) | 10.00 s | 10.01 s | 94.7% | 10.00 s | 10.01 s | 86.3% | 2,319 | 1,961 | `Lock:tuple (8)`, `Lock:transactionid (2)`, `idle in tx (2)`, `LWLock:BufferMapping (14)` |
| **Stage 2** | 40 (direct) | 10.00 s | 13.35 s | 99.8% | 10.00 s | 13.30 s | 98.1% | 2,415 | 2,098 | `LWLock:BufferMapping (27)`, `IO:DataFileRead (10)` *(Lock & idle-in-tx gone)* |
| **Stage 3** | 80 (via PgBouncer) | **1.1 ms** | **7.4 ms** | **0.0%** | **349.9 ms** | **454.5 ms** | **0.0%** | **0** | **0** | `Client:ClientRead` (idle) |
| **Stage 4** | 80 (via PgBouncer) | **1.7 ms** | **8.4 ms** | **0.0%** | **353.3 ms** | **451.3 ms** | **0.0%** | **0** | **0** | `Client:ClientRead` (batched writes) |

### 4. Single-Row Update Concentration (`220 req/s`, `15ms` fast LLM, `preAllocatedVUs = 60`) — 3-Condition Control + Stage 4

| Condition | Write p50 | Write p95 | Write p99 | Max | Dropped | k6 `vus.max` (`vus_max`) | Go Open Conns (peak, incl. idle / 80) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 3**: 1-tenant × `sync=on` (3 trials) | 16.9–17.0 ms | 31.5–58.2 ms | **274.3–580.4 ms** | 410.3–914.1 ms | **12–64** | **17–34** (`72–88`) | 69–80 |
| **Stage 3**: 200-tenant spread × `sync=on` (2 trials) | 16.8 ms | 19.5–21.1 ms | **46.9–52.4 ms** | 93.1–130.6 ms | **0** | **4–5** (`60`) | 80 |
| **Stage 3**: 1-tenant × `sync=off` (1 trial) | 16.7 ms | 18.0 ms | **26.6 ms** | 52.2 ms | **0** | **4** (`60`) | 68 |
| **Stage 4**: 1-tenant × `sync=on` + async 100ms batch (3 trials) | **16.0–16.1 ms** | **17.4–18.2 ms** | **27.5–29.3 ms** | 90.7–111.8 ms | **0** | **5–7** (`60`) | **1** (background flusher) |

---

## Quick Start (100% Reproducible via Docker Compose)

Only Docker + Docker Compose are required (no local `k6` or `psql` installation needed; local dummy DB credentials are `bench:bench`):

```bash
# 1. Build Go gateway & mock-llm images and seed 5,000,000 rows (~33s)
docker compose build
bash scripts/seed.sh

# 2. Capture EXPLAIN (ANALYZE, BUFFERS) plans + run all 4 stages + hot-key stress
bash scripts/run_all.sh

# Optional: run 200-tenant spread control on Stage 3 (sync=on)
docker compose run --rm --no-deps -e DURATION=20s -e TENANT_SPREAD=200 k6 run /scripts/hotkey_lock_stress.js

# 3. Print Markdown summary table from results/*.json
python3 scripts/summarize.py
```

## License

MIT
