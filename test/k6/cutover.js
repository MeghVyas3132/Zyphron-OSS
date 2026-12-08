// Steady load on one hostname through a cutover. The step passes only if every
// request answered 2xx or 3xx (a 404 after a switch is usually a wrong route):
// pick a URL that does. Run it from outside the server, start it before the
// switch and let it run past the end of the watch period.
//
//   k6 run -e URL=https://app.example.com/ -e DURATION=15m test/k6/cutover.js
//
// URL      what to fetch (default http://127.0.0.1/)
// HOST     a Host header, to test an edge before DNS points at it (optional)
// RATE     requests per second (default 20)
// DURATION how long (default 10m)
import http from 'k6/http';
import { check } from 'k6';

const rate = Number(__ENV.RATE || 20);

export const options = {
  scenarios: {
    cutover: {
      executor: 'constant-arrival-rate',
      rate: rate,
      timeUnit: '1s',
      duration: __ENV.DURATION || '10m',
      preAllocatedVUs: Math.max(10, rate * 2),
      maxVUs: Math.max(50, rate * 10),
    },
  },
  thresholds: {
    // Zero failed requests: a 4xx or 5xx, a timeout or a refused connection fails the step.
    http_req_failed: ['rate==0'],
    checks: ['rate==1'],
    dropped_iterations: ['count==0'],
  },
};

export default function () {
  const params = { timeout: '10s', redirects: 0 };
  if (__ENV.HOST) {
    params.headers = { Host: __ENV.HOST };
  }
  const res = http.get(__ENV.URL || 'http://127.0.0.1/', params);
  check(res, { 'answered 2xx or 3xx': (r) => r.status >= 200 && r.status < 400 });
}
