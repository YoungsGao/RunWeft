import http from 'k6/http';
import { check } from 'k6';
import { scenario } from 'k6/execution';

const fixture = JSON.parse(open(__ENV.FIXTURE));
const rate = Number(__ENV.RATE || 50);
const vus = Number(__ENV.VUS || 50);
const duration = __ENV.DURATION || '2m';
const path = '/api/v2/sessions';
const query = `mode=history&beforeOrderSeq=${fixture.fixtureItems + 1}&limit=${fixture.pageSize}`;

export const options = {
  scenarios: {
    timeline_history: {
      executor: 'constant-arrival-rate',
      rate,
      timeUnit: '1s',
      duration,
      preAllocatedVUs: vus,
      gracefulStop: '10s',
    },
  },
  summaryTrendStats: ['avg', 'med', 'p(95)', 'p(99)', 'max'],
  thresholds: {
    checks: ['rate>0.999'],
    http_req_failed: ['rate<0.001'],
    http_req_duration: ['p(95)<200'],
    dropped_iterations: ['count==0'],
  },
};

export default function () {
  const id = fixture.sessionIds[scenario.iterationInTest % fixture.sessionIds.length];
  const response = http.get(`${fixture.origin}${path}/${id}/timeline?${query}`, {
    headers: { Authorization: `Bearer ${fixture.token}` },
    tags: { name: 'GET /sessions/:id/timeline (history)' },
    redirects: 0,
    timeout: '5s',
  });
  check(response, {
    'returns the requested history page': (result) => {
      if (result.status !== 200) return false;
      try {
        const items = result.json('items');
        return Array.isArray(items) && items.length === fixture.pageSize;
      } catch {
        return false;
      }
    },
  });
}

export function handleSummary(data) {
  const tests = Object.fromEntries(Object.entries(data.metrics).map(([name, metric]) => [name, {
    ...metric.values, thresholds: metric.thresholds,
  }]));
  const report = {
    fixture: { sessions: fixture.sessionIds.length, itemsPerSession: fixture.fixtureItems,
      textBytes: fixture.textBytes, pageSize: fixture.pageSize },
    rate, duration, metrics: tests,
  };
  const summary = JSON.stringify(report, null, 2) + '\n';
  return { stdout: summary, ...(__ENV.RESULT ? { [__ENV.RESULT]: summary } : {}) };
}
