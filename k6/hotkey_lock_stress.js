import http from 'k6/http';
import { check } from 'k6';
import { Trend, Rate } from 'k6/metrics';

// Focused Hot-Key Row-Lock Contention Benchmark (Stage 3 vs Stage 4):
// Sends high-rate Open Model burst traffic (100% concentrated on tenant_id=1)
// with fast cached LLM responses (latency_ms=15) so DB Lock:transactionid / Lock:tuple
// contention on `UPDATE tenants SET used_tokens = ... WHERE id = 1` is exposed cleanly.
const BASE_URL = __ENV.BASE_URL || 'http://gateway:8080';
const RATE = Number(__ENV.HOT_RATE || '220');
const DURATION = __ENV.DURATION || '25s';
const LLM_LATENCY_MS = Number(__ENV.HOT_LLM_LATENCY_MS || '15');
const TENANT_SPREAD = Number(__ENV.TENANT_SPREAD || '1');

const hotDuration = new Trend('hotkey_write_duration', true);
const hotErrors = new Rate('hotkey_write_errors');

export const options = {
  scenarios: {
    hotkey_burst: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 60,
      maxVUs: 300,
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
  const tenantId = TENANT_SPREAD > 1 ? 1 + Math.floor(Math.random() * TENANT_SPREAD) : 1;
  const payload = JSON.stringify({
    tenant_id: tenantId,
    model: 'mock-llm-70b',
    latency_ms: LLM_LATENCY_MS,
  });
  const res = http.post(`${BASE_URL}/v1/chat`, payload, {
    headers: { 'Content-Type': 'application/json' },
    timeout: '10s',
    tags: { endpoint: 'hotkey_write' },
  });
  const ok = check(res, { 'hotkey 200': (r) => r.status === 200 });
  hotDuration.add(res.timings.duration);
  hotErrors.add(!ok);
}
