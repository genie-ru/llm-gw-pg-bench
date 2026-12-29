import http from 'k6/http';
import { check } from 'k6';
import { Trend, Rate } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://gateway:8080';
const STAGE = Number(__ENV.STAGE || '1');
const READ_MODE = __ENV.READ_MODE || 'auto';
const READ_RATE = Number(__ENV.READ_RATE || '80');
const WRITE_RATE = Number(__ENV.WRITE_RATE || '40');
const DURATION = __ENV.DURATION || '35s';
const DEEP_OFFSET = Number(__ENV.DEEP_OFFSET || '50000');

// Exact page-2500 keyset cursors passed in from host setup so Stage 1/2 (OFFSET 50000)
// and Stage 3/4 (Keyset cursor) query the IDENTICAL logical depth in the 5M-row table!
const CURSOR_T1_TS = __ENV.CURSOR_T1_TS || '';
const CURSOR_T1_ID = __ENV.CURSOR_T1_ID || '';
const CURSOR_T2_TS = __ENV.CURSOR_T2_TS || '';
const CURSOR_T2_ID = __ENV.CURSOR_T2_ID || '';

const readDuration = new Trend('read_logs_duration', true);
const writeDuration = new Trend('write_chat_duration', true);
const readErrors = new Rate('read_logs_errors');
const writeErrors = new Rate('write_chat_errors');

export const options = {
  scenarios: {
    read_audit_logs: {
      executor: 'constant-arrival-rate',
      exec: 'readLogs',
      rate: READ_RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 40,
      maxVUs: 250,
    },
    write_llm_chat: {
      executor: 'constant-arrival-rate',
      exec: 'writeChat',
      rate: WRITE_RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: 40,
      maxVUs: 250,
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export function readLogs() {
  const isHot = Math.random() < 0.5;
  const tenantID = isHot ? 1 : 2;
  let url = `${BASE_URL}/v1/logs?tenant_id=${tenantID}&limit=20`;

  const useOffset = READ_MODE === 'offset' || (READ_MODE === 'auto' && STAGE <= 2);
  if (useOffset) {
    url += `&offset=${DEEP_OFFSET}`;
  } else {
    const ts = isHot ? CURSOR_T1_TS : CURSOR_T2_TS;
    const id = isHot ? CURSOR_T1_ID : CURSOR_T2_ID;
    if (ts && id) {
      url += `&cursor_ts=${encodeURIComponent(ts)}&cursor_id=${id}`;
    }
  }

  const res = http.get(url, { timeout: '10s', tags: { endpoint: 'read_logs' } });
  const ok = check(res, { 'read 200': (r) => r.status === 200 });
  readDuration.add(res.timings.duration);
  readErrors.add(!ok);
}

export function writeChat() {
  // Zipf skew: 75% of writes hit hot enterprise tenant_id=1.
  const tenantID = Math.random() < 0.75 ? 1 : 2 + Math.floor(Math.random() * 19);
  const payload = JSON.stringify({
    tenant_id: tenantID,
    model: 'mock-llm-70b',
  });
  const res = http.post(`${BASE_URL}/v1/chat`, payload, {
    headers: { 'Content-Type': 'application/json' },
    timeout: '10s',
    tags: { endpoint: 'write_chat' },
  });
  const ok = check(res, { 'chat 200': (r) => r.status === 200 });
  writeDuration.add(res.timings.duration);
  writeErrors.add(!ok);
}
