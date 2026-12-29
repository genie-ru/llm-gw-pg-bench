CREATE EXTENSION IF NOT EXISTS pg_stat_statements;

DROP TABLE IF EXISTS audit_logs;
DROP TABLE IF EXISTS tenants;

CREATE TABLE tenants (
    id           INT PRIMARY KEY,
    name         TEXT NOT NULL,
    used_tokens  BIGINT NOT NULL DEFAULT 0,
    quota_tokens BIGINT NOT NULL DEFAULT 1000000000000
);

CREATE TABLE audit_logs (
    id                BIGSERIAL PRIMARY KEY,
    tenant_id         INT NOT NULL,
    model             TEXT NOT NULL,
    prompt_tokens     INT NOT NULL,
    completion_tokens INT NOT NULL,
    ttft_ms           INT NOT NULL,
    status_code       SMALLINT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL,
    payload_summary   TEXT NOT NULL
);

INSERT INTO tenants (id, name, used_tokens, quota_tokens)
SELECT
    i,
    'tenant-' || lpad(i::text, 3, '0'),
    0,
    1000000000000
FROM generate_series(1, 200) AS i;

-- Fast 5,000,000-row realistic Zipf-skewed seed:
--   tenant_id = 1      : 25% (1,250,000 rows - enterprise hot tenant)
--   tenant_id = 2..10  : 25% (~138,888 rows each)
--   tenant_id = 11..200: 50% (~13,157 rows each)
SET synchronous_commit = off;

INSERT INTO audit_logs (
    tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at, payload_summary
)
SELECT
    CASE
        WHEN gs % 4 = 0 THEN 1
        WHEN gs % 4 = 1 THEN 2 + (gs % 9)
        ELSE 11 + (gs % 190)
    END AS tenant_id,
    CASE (gs % 3)
        WHEN 0 THEN 'qwen2.5-72b'
        WHEN 1 THEN 'claude-sonnet'
        ELSE 'llama-3.3-70b'
    END AS model,
    256 + (gs % 1536) AS prompt_tokens,
    64 + (gs % 256) AS completion_tokens,
    18 + (gs % 180) AS ttft_ms,
    200::smallint AS status_code,
    NOW() - ((5000000 - gs) * interval '0.5 seconds') AS created_at,
    'seed-doc-' || (gs % 10000) AS payload_summary
FROM generate_series(1, 5000000) AS gs;

RESET synchronous_commit;

VACUUM ANALYZE tenants;
VACUUM ANALYZE audit_logs;

SELECT
    (SELECT count(*) FROM tenants) AS tenants_count,
    (SELECT count(*) FROM audit_logs) AS audit_logs_count,
    pg_size_pretty(pg_total_relation_size('audit_logs')) AS audit_logs_size;
