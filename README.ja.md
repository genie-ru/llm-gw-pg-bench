# llm-gw-pg-bench

[English](./README.md) | 日本語

**k6 Open Model（到着率固定）× PostgreSQL 16（500 万行・2 CPU / 2GB）× Go LLM ゲートウェイのボトルネック遷移を再現・定量検証するベンチマーク環境** です。

解説記事：[Go LLM ゲートウェイ × PostgreSQL 500 万行の k6 Open Model ボトルネック実測](https://genieru.dev/articles/k6-postgres-5m-llm-gateway-bottleneck)

コンテナのリソース上限を固定（`Postgres: 2 CPU / 2GB RAM / shared_buffers 512MB / shm 512MB`、`Go Gateway: 2 CPU / 512MB RAM`）したうえで、`120〜220 req/s` 帯の 4 段階で **「ボトルネックがどう移動し、DB 内部の wait event とレイテンシ／エラー率がどう変化するか」** を実測します。

1. **Stage 1（無対策）**: 遅い外部 LLM 呼び出し（250〜450ms）の間も DB トランザクション＆`FOR UPDATE` を握りっぱなし ＋ 500 万行への無インデックス `OFFSET 50000`（`MaxOpenConns=20`）
2. **Stage 2（TX 分離 ＋ 接続 `20→40`）**: 外部 LLM 呼び出しを DB トランザクション外へ分離（`idle in transaction` と `Lock:tuple` が消滅し、無インデックス Seq Scan による `LWLock:BufferMapping` 飽和へ移動）
3. **Stage 3（Index + Keyset + PgBouncer）**: カバリング複合インデックス（`INCLUDE`）＋同一論理位置（2,501 ページ目）の Keyset ページネーション＋PgBouncer（Transaction Pooling、`DEFAULT_POOL_SIZE=25`, `RESERVE=5`, Go `MaxOpenConns=80`）
4. **Stage 4（非同期 Write-Behind ＋ 100ms 集約フラッシュ）**: HTTP 応答経路から DB 書込を切り離し、メモリで 100ms 集約してバルク `UPDATE ... FROM (VALUES ...) RETURNING` / バルク `INSERT` を実行。コミット回数と単一行更新頻度を 1/22 に抑え対 PgBouncer 接続を 1 本へ圧縮（トレードオフ：ゲートウェイ異常終了時に最大 100ms 分を失う）

---

## 実測結果サマリ（Apple Silicon Docker / Postgres 16: 2 CPU・2GB RAM / 500 万行・総 578 MB）

### 1. `EXPLAIN (ANALYZE, BUFFERS)` — 500 万行中の 2,501 ページ目（`tenant_id = 1`, 125 万行・ウォーム同士 2 回目実行）

| クエリ方式 | 実行計画 | 共有バッファ（ウォーム） | I/O 時間（3 プロセス合算） | 実行時間（ウォーム同士） | 参考：初回（コールド） |
| --- | --- | ---: | ---: | ---: | ---: |
| Seq Scan + `OFFSET 50000` | Parallel Seq Scan + top-N heapsort (14MB×3) | `60,910 pages`（約 476 MB） | `543.4 ms` | **706.9 ms**（1×） | `847.98 ms`（`60,329 pages`） |
| Covering Index + `OFFSET 50000` | Index Only Scan（50,020 件走査・50,000 件破棄） | `776 pages`（約 6.1 MB・all hit） | `0.0 ms` | **8.07 ms**（約 88×） | `17.97 ms`（`472 pages`） |
| Covering Index + Keyset Cursor | Index Only Scan（`Heap Fetches: 0`、20 件のみ） | **`5 pages`**（40 KB・all hit） | `0.0 ms` | **`0.034 ms`**（対 Index+OFFSET 約 237×） | `0.116 ms`（`5 pages`） |

### 2. TX 単独切り出し比較（Covering Index + Keyset 有効・`MaxOpenConns = 20` 固定・25 秒）

| 条件 | Read p50 | Read p99 | Read エラー | Write p50 | Write p99 | Write エラー | Dropped | `db.Stats().WaitCount` |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 1（TX 内で外部 LLM 呼出）** | 10.00 s | **10.21 s** | **56.3%** | 10.00 s | **10.23 s** | **76.0%** | **1,497** | **1,435** |
| **Stage 2（LLM 呼出を TX 外へ分離）** | **1.2 ms** | **9.61 ms** | **0.0%** | **357.3 ms** | **456.1 ms** | **0.0%** | **0** | **0** |

### 3. 複合 Open-Model 負荷（Read 80 req/s + Write 40 req/s / 疑似 LLM 250〜450ms / 35 秒）

| Stage | Go `MaxOpenConns` | Read p50 | Read p99 | Read エラー | Write p50 | Write p99 | Write エラー | Dropped | DB WaitCount | 主な `pg_stat_activity` 待ち事象 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Stage 1** | 20（直結） | 10.00 s | 10.01 s | 94.7% | 10.00 s | 10.01 s | 86.3% | 2,319 | 1,961 | `Lock:tuple (8)`, `Lock:transactionid (2)`, `idle in tx (2)`, `LWLock:BufferMapping (14)` |
| **Stage 2** | 40（直結） | 10.00 s | 13.35 s | 99.8% | 10.00 s | 13.30 s | 98.1% | 2,415 | 2,098 | `LWLock:BufferMapping (27)`, `IO:DataFileRead (10)`（Lock・idle in tx 消滅） |
| **Stage 3** | 80（対 PgBouncer） | **1.1 ms** | **7.4 ms** | **0.0%** | **349.9 ms** | **454.5 ms** | **0.0%** | **0** | **0** | `Client:ClientRead`（待機ゼロ） |
| **Stage 4** | 80（対 PgBouncer） | **1.7 ms** | **8.4 ms** | **0.0%** | **353.3 ms** | **451.3 ms** | **0.0%** | **0** | **0** | `Client:ClientRead`（バッチ書き込み） |

### 4. 単一行更新集中（`220 req/s` / 15ms 疑似 LLM / `preAllocatedVUs = 60`）— 3 条件対照 ＋ Stage 4

| 方式 | Write p50 | Write p95 | Write p99 | Max | Dropped | k6 `vus.max`（`vus_max`） | Go 累積確保接続（アイドル含む / 80） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **Stage 3：1 社集中 × `sync=on`（3 試行）** | 16.9–17.0 ms | 31.5–58.2 ms | **274.3–580.4 ms** | 410.3–914.1 ms | **12–64** | **17–34**（`72–88`） | 69–80 本 |
| **Stage 3：200 社分散 × `sync=on`（2 試行）** | 16.8 ms | 19.5–21.1 ms | **46.9–52.4 ms** | 93.1–130.6 ms | **0** | **4–5**（`60`） | 80 本 |
| **Stage 3：1 社集中 × `sync=off`（1 試行）** | 16.7 ms | 18.0 ms | **26.6 ms** | 52.2 ms | **0** | **4**（`60`） | 68 本 |
| **Stage 4：1 社集中 × `sync=on`＋非同期 100ms 集約（3 試行）** | **16.0–16.1 ms** | **17.4–18.2 ms** | **27.5–29.3 ms** | 90.7–111.8 ms | **0** | **5–7**（`60`） | **1 本**（裏フラッシュ専用） |

---

## 再現手順（Docker Compose のみ・ローカルに k6 / psql 不要）

※ Compose 内の DB 認証情報（`bench:bench`）はローカル検証専用のダミー値です。

```bash
# 1. イメージビルド＆500万行シード投入（約33秒）
docker compose build
bash scripts/seed.sh

# 2. EXPLAIN 採取＋Stage 1〜4＋単一行更新集中ベンチを一括実行
bash scripts/run_all.sh

# 任意：Stage 3（sync=on）で 200 テナント分散の対照実験を実行
docker compose run --rm --no-deps -e DURATION=20s -e TENANT_SPREAD=200 k6 run /scripts/hotkey_lock_stress.js

# 3. 実測結果を Markdown 表で集計
python3 scripts/summarize.py
```

## ライセンス

MIT
