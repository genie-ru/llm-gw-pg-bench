package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type config struct {
	Addr             string
	DatabaseURL      string
	LLMURL           string
	Stage            int
	ReadMode         string // "auto" | "offset" | "keyset"
	MaxOpenConns     int
	MaxIdleConns     int
	UseSimpleProto   bool
	FlushIntervalMS  int
	BatchMaxRows     int
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		return v == "1" || strings.EqualFold(v, "true")
	}
	return def
}

type chatReq struct {
	TenantID  int    `json:"tenant_id"`
	Model     string `json:"model"`
	LatencyMS *int   `json:"latency_ms,omitempty"`
}

type llmResp struct {
	Model  string `json:"model"`
	TTFTMS int    `json:"ttft_ms"`
	Usage  struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type logEntry struct {
	ID               int64     `json:"id"`
	TenantID         int       `json:"tenant_id"`
	Model            string    `json:"model"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	TTFTMS           int       `json:"ttft_ms"`
	StatusCode       int16     `json:"status_code"`
	CreatedAt        time.Time `json:"created_at"`
}

// stage4Batcher aggregates hot-tenant quota deltas and audit_logs rows in memory
// and flushes them in compact periodic batches, eliminating per-request Lock:tuple contention.
type stage4Batcher struct {
	db            *sql.DB
	mu            sync.Mutex
	quotaDeltas   map[int]int64
	pendingLogs   []logEntry
	quotaCache    map[int]int64 // tenant_id -> remaining tokens
	cacheMu       sync.RWMutex
	flushedBatches atomic.Int64
	flushedRows    atomic.Int64
	flushErrors    atomic.Int64
	stopCh        chan struct{}
	doneCh        chan struct{}
}

func newStage4Batcher(db *sql.DB, interval time.Duration) *stage4Batcher {
	b := &stage4Batcher{
		db:          db,
		quotaDeltas: make(map[int]int64, 256),
		pendingLogs: make([]logEntry, 0, 2048),
		quotaCache:  make(map[int]int64, 256),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	_ = b.refreshQuotaCache(context.Background())
	go b.loop(interval)
	return b
}

func (b *stage4Batcher) refreshQuotaCache(ctx context.Context) error {
	rows, err := b.db.QueryContext(ctx, `SELECT id, quota_tokens - used_tokens FROM tenants`)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := make(map[int]int64, 256)
	for rows.Next() {
		var id int
		var rem int64
		if err := rows.Scan(&id, &rem); err == nil {
			next[id] = rem
		}
	}
	b.cacheMu.Lock()
	b.quotaCache = next
	b.cacheMu.Unlock()
	return rows.Err()
}

func (b *stage4Batcher) hasQuota(tenantID int) bool {
	b.cacheMu.RLock()
	rem, ok := b.quotaCache[tenantID]
	b.cacheMu.RUnlock()
	if !ok {
		return true
	}
	return rem > 0
}

func (b *stage4Batcher) enqueue(tenantID int, tokens int64, entry logEntry) {
	b.mu.Lock()
	b.quotaDeltas[tenantID] += tokens
	b.pendingLogs = append(b.pendingLogs, entry)
	b.mu.Unlock()
}

func (b *stage4Batcher) loop(interval time.Duration) {
	defer close(b.doneCh)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			b.flush()
		case <-b.stopCh:
			b.flush()
			return
		}
	}
}

func (b *stage4Batcher) close() {
	close(b.stopCh)
	<-b.doneCh
}

func (b *stage4Batcher) flush() {
	b.mu.Lock()
	if len(b.quotaDeltas) == 0 && len(b.pendingLogs) == 0 {
		b.mu.Unlock()
		return
	}
	deltas := b.quotaDeltas
	logs := b.pendingLogs
	b.quotaDeltas = make(map[int]int64, 256)
	b.pendingLogs = make([]logEntry, 0, 2048)
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Sort tenant IDs for deterministic VALUES ordering (helps reduce lock inversion;
	// for strict multi-replica deadlock freedom, precede with SELECT ... ORDER BY id FOR UPDATE).
	ids := make([]int, 0, len(deltas))
	for id := range deltas {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		b.flushErrors.Add(1)
		return
	}
	defer tx.Rollback()

	// Single bulk UPDATE using VALUES for all touched tenants in this 100ms window,
	// returning updated remaining quotas so we update only touched keys (no full-table scan).
	updatedRem := make(map[int]int64, len(ids))
	if len(ids) > 0 {
		var sb strings.Builder
		sb.WriteString("UPDATE tenants AS t SET used_tokens = t.used_tokens + v.delta FROM (VALUES ")
		args := make([]any, 0, len(ids)*2)
		for i, id := range ids {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, "($%d::int, $%d::bigint)", i*2+1, i*2+2)
			args = append(args, id, deltas[id])
		}
		sb.WriteString(") AS v(id, delta) WHERE t.id = v.id RETURNING t.id, t.quota_tokens - t.used_tokens")
		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			b.flushErrors.Add(1)
			return
		}
		for rows.Next() {
			var id int
			var rem int64
			if scanErr := rows.Scan(&id, &rem); scanErr == nil {
				updatedRem[id] = rem
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			b.flushErrors.Add(1)
			return
		}
	}

	// Bulk multi-row INSERT for audit_logs (chunked by 250 rows to stay well under param limit).
	const chunkSize = 250
	for start := 0; start < len(logs); start += chunkSize {
		end := min(start+chunkSize, len(logs))
		chunk := logs[start:end]
		var sb strings.Builder
		sb.WriteString("INSERT INTO audit_logs (tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at, payload_summary) VALUES ")
		args := make([]any, 0, len(chunk)*8)
		for i, row := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 8
			fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8)
			args = append(args, row.TenantID, row.Model, row.PromptTokens, row.CompletionTokens, row.TTFTMS, row.StatusCode, row.CreatedAt, "batched-audit")
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			b.flushErrors.Add(1)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		b.flushErrors.Add(1)
		return
	}
	b.flushedBatches.Add(1)
	b.flushedRows.Add(int64(len(logs)))
	if len(updatedRem) > 0 {
		b.cacheMu.Lock()
		for id, rem := range updatedRem {
			b.quotaCache[id] = rem
		}
		b.cacheMu.Unlock()
	}
}

type gatewayServer struct {
	cfg        config
	db         *sql.DB
	httpClient *http.Client
	batcher    *stage4Batcher
	chatCount  atomic.Int64
	logCount   atomic.Int64
	errCount   atomic.Int64
}

func (g *gatewayServer) callMockLLM(ctx context.Context, model string, latencyOverride *int) (llmResp, error) {
	url := g.cfg.LLMURL + "/v1/chat/completions"
	if latencyOverride != nil {
		url += fmt.Sprintf("?latency_ms=%d", *latencyOverride)
	}
	body, _ := json.Marshal(map[string]any{"model": model})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return llmResp{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return llmResp{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return llmResp{}, fmt.Errorf("upstream HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var out llmResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return llmResp{}, err
	}
	return out, nil
}

func (g *gatewayServer) handleChat(w http.ResponseWriter, r *http.Request) {
	g.chatCount.Add(1)
	var req chatReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.TenantID <= 0 {
		req.TenantID = 1
	}
	if req.Model == "" {
		req.Model = "mock-llm-70b"
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var resp llmResp
	var err error

	switch g.cfg.Stage {
	case 1:
		// STAGE 1 (ANTI-PATTERN): Holds DB transaction & row lock OPEN across slow external LLM HTTP call!
		tx, txErr := g.db.BeginTx(ctx, nil)
		if txErr != nil {
			g.errCount.Add(1)
			http.Error(w, "db begin error: "+txErr.Error(), http.StatusServiceUnavailable)
			return
		}
		defer tx.Rollback()

		var used, quota int64
		if err = tx.QueryRowContext(ctx, `SELECT used_tokens, quota_tokens FROM tenants WHERE id = $1 FOR UPDATE`, req.TenantID).Scan(&used, &quota); err != nil {
			g.errCount.Add(1)
			http.Error(w, "quota lock error: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		if used >= quota {
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
			return
		}

		// Slow upstream LLM call INSIDE the open DB transaction!
		resp, err = g.callMockLLM(ctx, req.Model, req.LatencyMS)
		if err != nil {
			g.errCount.Add(1)
			http.Error(w, "llm error: "+err.Error(), http.StatusBadGateway)
			return
		}

		if _, err = tx.ExecContext(ctx, `UPDATE tenants SET used_tokens = used_tokens + $1 WHERE id = $2`, resp.Usage.TotalTokens, req.TenantID); err != nil {
			g.errCount.Add(1)
			http.Error(w, "quota update error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at, payload_summary)
			 VALUES ($1, $2, $3, $4, $5, 200, NOW(), 'stage1-tx')`,
			req.TenantID, req.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.TTFTMS); err != nil {
			g.errCount.Add(1)
			http.Error(w, "audit insert error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err = tx.Commit(); err != nil {
			g.errCount.Add(1)
			http.Error(w, "tx commit error: "+err.Error(), http.StatusInternalServerError)
			return
		}

	case 2, 3:
		// STAGE 2 & 3: External LLM call moved COMPLETELY OUTSIDE the DB transaction!
		// Step 1: fast read-only quota check (releases DB connection immediately).
		var used, quota int64
		if err = g.db.QueryRowContext(ctx, `SELECT used_tokens, quota_tokens FROM tenants WHERE id = $1`, req.TenantID).Scan(&used, &quota); err != nil {
			g.errCount.Add(1)
			http.Error(w, "quota read error: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		if used >= quota {
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
			return
		}

		// Step 2: slow upstream LLM call with ZERO DB connections held.
		resp, err = g.callMockLLM(ctx, req.Model, req.LatencyMS)
		if err != nil {
			g.errCount.Add(1)
			http.Error(w, "llm error: "+err.Error(), http.StatusBadGateway)
			return
		}

		// Step 3: short DB write transaction (still contends on hot tenant_id row lock in Stage 2/3!).
		tx, txErr := g.db.BeginTx(ctx, nil)
		if txErr != nil {
			g.errCount.Add(1)
			http.Error(w, "db begin error: "+txErr.Error(), http.StatusServiceUnavailable)
			return
		}
		defer tx.Rollback()

		if _, err = tx.ExecContext(ctx, `UPDATE tenants SET used_tokens = used_tokens + $1 WHERE id = $2`, resp.Usage.TotalTokens, req.TenantID); err != nil {
			g.errCount.Add(1)
			http.Error(w, "quota update error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at, payload_summary)
			 VALUES ($1, $2, $3, $4, $5, 200, NOW(), 'stage23-sync')`,
			req.TenantID, req.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.TTFTMS); err != nil {
			g.errCount.Add(1)
			http.Error(w, "audit insert error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err = tx.Commit(); err != nil {
			g.errCount.Add(1)
			http.Error(w, "tx commit error: "+err.Error(), http.StatusInternalServerError)
			return
		}

	default:
		// STAGE 4: Non-blocking cached quota check + LLM call + batched in-memory quota & audit flush (zero per-request row lock!).
		if !g.batcher.hasQuota(req.TenantID) {
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
			return
		}
		resp, err = g.callMockLLM(ctx, req.Model, req.LatencyMS)
		if err != nil {
			g.errCount.Add(1)
			http.Error(w, "llm error: "+err.Error(), http.StatusBadGateway)
			return
		}
		g.batcher.enqueue(req.TenantID, int64(resp.Usage.TotalTokens), logEntry{
			TenantID:         req.TenantID,
			Model:            req.Model,
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TTFTMS:           resp.TTFTMS,
			StatusCode:       200,
			CreatedAt:        time.Now().UTC(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":           true,
		"stage":        g.cfg.Stage,
		"tenant_id":    req.TenantID,
		"ttft_ms":      resp.TTFTMS,
		"total_tokens": resp.Usage.TotalTokens,
	})
}

func (g *gatewayServer) handleLogs(w http.ResponseWriter, r *http.Request) {
	g.logCount.Add(1)
	q := r.URL.Query()
	tenantID, _ := strconv.Atoi(q.Get("tenant_id"))
	if tenantID <= 0 {
		tenantID = 1
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var rows *sql.Rows
	var err error

	useOffset := g.cfg.Stage <= 2
	if g.cfg.ReadMode == "keyset" {
		useOffset = false
	} else if g.cfg.ReadMode == "offset" {
		useOffset = true
	}

	if useOffset {
		// STAGE 1 & 2: Deep OFFSET pagination (scans & discards tens/hundreds of thousands of rows!).
		offset, _ := strconv.Atoi(q.Get("offset"))
		if offset < 0 {
			offset = 0
		}
		rows, err = g.db.QueryContext(ctx,
			`SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at
			 FROM audit_logs
			 WHERE tenant_id = $1
			 ORDER BY created_at DESC, id DESC
			 OFFSET $2 LIMIT $3`,
			tenantID, offset, limit)
	} else {
		// STAGE 3 & 4: Keyset pagination backed by composite covering index (Index Only Scan!).
		cursorTS := q.Get("cursor_ts")
		cursorID, _ := strconv.ParseInt(q.Get("cursor_id"), 10, 64)
		if cursorTS != "" && cursorID > 0 {
			ts, parseErr := time.Parse(time.RFC3339Nano, cursorTS)
			if parseErr != nil {
				http.Error(w, "invalid cursor_ts", http.StatusBadRequest)
				return
			}
			rows, err = g.db.QueryContext(ctx,
				`SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at
				 FROM audit_logs
				 WHERE tenant_id = $1 AND (created_at, id) < ($2, $3)
				 ORDER BY created_at DESC, id DESC
				 LIMIT $4`,
				tenantID, ts, cursorID, limit)
		} else {
			rows, err = g.db.QueryContext(ctx,
				`SELECT id, tenant_id, model, prompt_tokens, completion_tokens, ttft_ms, status_code, created_at
				 FROM audit_logs
				 WHERE tenant_id = $1
				 ORDER BY created_at DESC, id DESC
				 LIMIT $2`,
				tenantID, limit)
		}
	}

	if err != nil {
		g.errCount.Add(1)
		http.Error(w, "db query error: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer rows.Close()

	items := make([]logEntry, 0, limit)
	for rows.Next() {
		var it logEntry
		if err := rows.Scan(&it.ID, &it.TenantID, &it.Model, &it.PromptTokens, &it.CompletionTokens, &it.TTFTMS, &it.StatusCode, &it.CreatedAt); err != nil {
			g.errCount.Add(1)
			http.Error(w, "scan error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		g.errCount.Add(1)
		http.Error(w, "rows error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	var nextCursorTS string
	var nextCursorID int64
	if len(items) > 0 {
		last := items[len(items)-1]
		nextCursorTS = last.CreatedAt.UTC().Format(time.RFC3339Nano)
		nextCursorID = last.ID
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"stage":          g.cfg.Stage,
		"tenant_id":      tenantID,
		"count":          len(items),
		"next_cursor_ts": nextCursorTS,
		"next_cursor_id": nextCursorID,
		"items":          items,
	})
}

func (g *gatewayServer) handleStats(w http.ResponseWriter, _ *http.Request) {
	st := g.db.Stats()
	out := map[string]any{
		"stage":         g.cfg.Stage,
		"goroutines":    runtime.NumGoroutine(),
		"chat_requests": g.chatCount.Load(),
		"log_requests":  g.logCount.Load(),
		"error_count":   g.errCount.Load(),
		"db_pool": map[string]any{
			"max_open":         st.MaxOpenConnections,
			"open":             st.OpenConnections,
			"in_use":           st.InUse,
			"idle":             st.Idle,
			"wait_count":       st.WaitCount,
			"wait_duration_ms": st.WaitDuration.Milliseconds(),
		},
	}
	if g.batcher != nil {
		out["stage4_batcher"] = map[string]any{
			"flushed_batches": g.batcher.flushedBatches.Load(),
			"flushed_rows":    g.batcher.flushedRows.Load(),
			"flush_errors":    g.batcher.flushErrors.Load(),
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func main() {
	cfg := config{
		Addr:            envStr("ADDR", ":8080"),
		DatabaseURL:     envStr("DATABASE_URL", "postgres://bench:bench@postgres:5432/llmgw?sslmode=disable"),
		LLMURL:          envStr("LLM_URL", "http://mock-llm:8090"),
		Stage:           envInt("STAGE", 1),
		ReadMode:        envStr("READ_MODE", "auto"),
		MaxOpenConns:    envInt("DB_MAX_OPEN_CONNS", 20),
		MaxIdleConns:    envInt("DB_MAX_IDLE_CONNS", 20),
		UseSimpleProto:  envBool("DB_SIMPLE_PROTOCOL", false),
		FlushIntervalMS: envInt("BATCH_FLUSH_MS", 100),
	}

	pgCfg, err := pgx.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("parse DATABASE_URL: %v", err)
	}
	if cfg.UseSimpleProto {
		// Required for PgBouncer transaction pooling (avoids cross-client prepared statement collisions).
		pgCfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	db := stdlib.OpenDB(*pgCfg)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(5 * time.Minute)
	defer db.Close()

	// Wait for Postgres/PgBouncer readiness.
	for i := 0; i < 30; i++ {
		if err := db.Ping(); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := db.Ping(); err != nil {
		log.Fatalf("db ping failed: %v", err)
	}

	g := &gatewayServer{
		cfg: cfg,
		db:  db,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        512,
				MaxIdleConnsPerHost: 512,
				IdleConnTimeout:     60 * time.Second,
			},
		},
	}
	if cfg.Stage >= 4 {
		g.batcher = newStage4Batcher(db, time.Duration(cfg.FlushIntervalMS)*time.Millisecond)
		defer g.batcher.close()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/v1/chat", g.handleChat)
	mux.HandleFunc("/v1/logs", g.handleLogs)
	mux.HandleFunc("/debug/stats", g.handleStats)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("llm-gateway listening on %s (stage=%d, max_open_conns=%d, simple_proto=%v)",
		cfg.Addr, cfg.Stage, cfg.MaxOpenConns, cfg.UseSimpleProto)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
