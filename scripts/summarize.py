#!/usr/bin/env python3
"""Summarize k6 JSON + Go gateway stats across Stage 1-4 into Markdown tables."""
import glob
import json
import os


def metric(data, name, key, default=0.0):
    m = data.get("metrics", {}).get(name, {})
    return m.get("values", m).get(key, default)


def fmt_ms(v):
    return f"{v:.1f} ms" if v < 1000 else f"{v/1000:.2f} s"


def main():
    base = os.path.join(os.path.dirname(__file__), "..", "results")
    print("### Mixed Open-Model Load (Read 80 req/s + Write 40 req/s, 5M-row PostgreSQL 16)\n")
    print("| Stage | Read p50 | Read p95 | Read p99 | Read Err | Write p50 | Write p95 | Write p99 | Write Err | Dropped Iters | DB WaitCount | DB WaitTotal |")
    print("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
    for st in [1, 2, 3, 4]:
        k6p = os.path.join(base, f"stage{st}_mixed_k6.json")
        gwp = os.path.join(base, f"stage{st}_mixed_gateway_stats.json")
        if not os.path.exists(k6p):
            continue
        k6 = json.load(open(k6p))
        gw = json.load(open(gwp)) if os.path.exists(gwp) else {}
        pool = gw.get("db_pool", {})
        print(
            f"| Stage {st} | "
            f"{fmt_ms(metric(k6, 'read_logs_duration', 'med'))} | "
            f"{fmt_ms(metric(k6, 'read_logs_duration', 'p(95)'))} | "
            f"{fmt_ms(metric(k6, 'read_logs_duration', 'p(99)'))} | "
            f"{metric(k6, 'read_logs_errors', 'value')*100:.1f}% | "
            f"{fmt_ms(metric(k6, 'write_chat_duration', 'med'))} | "
            f"{fmt_ms(metric(k6, 'write_chat_duration', 'p(95)'))} | "
            f"{fmt_ms(metric(k6, 'write_chat_duration', 'p(99)'))} | "
            f"{metric(k6, 'write_chat_errors', 'value')*100:.1f}% | "
            f"{int(metric(k6, 'dropped_iterations', 'count'))} | "
            f"{pool.get('wait_count', 0)} | "
            f"{pool.get('wait_duration_ms', 0)} ms |"
        )

    print("\n### Hot-Key Row-Lock Stress (220 req/s concentrated 100% on tenant_id=1, 15ms mock LLM)\n")
    print("| Stage | Write p50 | Write p95 | Write p99 | Max | Err Rate | Dropped Iters | DB WaitCount | DB WaitTotal |")
    print("|---|---:|---:|---:|---:|---:|---:|---:|---:|")
    for st in [3, 4]:
        k6p = os.path.join(base, f"stage{st}_hotkey_k6.json")
        gwp = os.path.join(base, f"stage{st}_hotkey_gateway_stats.json")
        if not os.path.exists(k6p):
            continue
        k6 = json.load(open(k6p))
        gw = json.load(open(gwp)) if os.path.exists(gwp) else {}
        pool = gw.get("db_pool", {})
        print(
            f"| Stage {st} | "
            f"{fmt_ms(metric(k6, 'hotkey_write_duration', 'med'))} | "
            f"{fmt_ms(metric(k6, 'hotkey_write_duration', 'p(95)'))} | "
            f"{fmt_ms(metric(k6, 'hotkey_write_duration', 'p(99)'))} | "
            f"{fmt_ms(metric(k6, 'hotkey_write_duration', 'max'))} | "
            f"{metric(k6, 'hotkey_write_errors', 'value')*100:.1f}% | "
            f"{int(metric(k6, 'dropped_iterations', 'count'))} | "
            f"{pool.get('wait_count', 0)} | "
            f"{pool.get('wait_duration_ms', 0)} ms |"
        )


if __name__ == "__main__":
    main()
