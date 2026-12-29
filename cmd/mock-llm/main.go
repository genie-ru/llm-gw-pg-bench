package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"
)

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":8090"
	}
	minMS := envInt("LATENCY_MIN_MS", 250)
	maxMS := envInt("LATENCY_MAX_MS", 450)
	if maxMS < minMS {
		maxMS = minMS
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		// Allow per-request latency override via query param (used by hot-key lock stress test).
		lo, hi := minMS, maxMS
		if q := r.URL.Query().Get("latency_ms"); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n >= 0 {
				lo, hi = n, n
			}
		}
		delay := lo
		if hi > lo {
			delay += rand.IntN(hi - lo + 1)
		}
		select {
		case <-time.After(time.Duration(delay) * time.Millisecond):
		case <-r.Context().Done():
			return
		}

		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id":      fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano()),
			"model":   "mock-llm-70b",
			"ttft_ms": delay,
			"usage": map[string]int{
				"prompt_tokens":     512,
				"completion_tokens": 128,
				"total_tokens":      640,
			},
			"choices": []map[string]any{
				{"index": 0, "message": map[string]string{"role": "assistant", "content": "ok"}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("mock-llm listening on %s (latency=%d..%dms)", addr, minMS, maxMS)
	log.Fatal(srv.ListenAndServe())
}
