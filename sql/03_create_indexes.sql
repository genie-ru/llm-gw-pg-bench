CREATE INDEX IF NOT EXISTS idx_audit_logs_tenant_created_id
    ON audit_logs (tenant_id, created_at DESC, id DESC)
    INCLUDE (model, prompt_tokens, completion_tokens, ttft_ms, status_code);

VACUUM ANALYZE audit_logs;

SELECT
    indexname,
    pg_size_pretty(pg_relation_size(indexname::regclass)) AS index_size
FROM pg_indexes
WHERE tablename = 'audit_logs';
