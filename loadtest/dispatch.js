// Mixed load: drivers stream location pings while riders request rides.
//
//   docker compose run --rm k6 run dispatch.js
//   docker compose run --rm -e RIDE_RPS=200 -e TAG=high k6 run dispatch.js
//
// Every matched ride is completed at once at a random drop-off, which puts
// the driver back into supply (pings from a driver on a ride are ignored).
// This keeps supply constant so the test measures the matcher, not
// depletion.
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = __ENV.BASE_URL || 'http://localhost:8080';
const DRIVERS = parseInt(__ENV.DRIVERS || '2000');
const PING_RPS = parseInt(__ENV.PING_RPS || '300');
const RIDE_RPS = parseInt(__ENV.RIDE_RPS || '100');
const DURATION = __ENV.DURATION || '2m';
const TAG = __ENV.TAG || 'baseline';

// Midtown + Lower Manhattan, where yellow-cab demand is densest.
const BOX = { latMin: 40.705, latMax: 40.79, lonMin: -74.005, lonMax: -73.955 };

const etaModel = new Counter('eta_source_model');
const etaFallback = new Counter('eta_source_fallback');
const noDriver = new Counter('rides_no_driver');

export const options = {
  discardResponseBodies: false,
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  scenarios: {
    drivers: {
      executor: 'constant-arrival-rate', exec: 'ping',
      rate: PING_RPS, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 50, maxVUs: 400,
    },
    riders: {
      executor: 'constant-arrival-rate', exec: 'ride',
      rate: RIDE_RPS, timeUnit: '1s', duration: DURATION,
      preAllocatedVUs: 50, maxVUs: 400,
    },
  },
  thresholds: {
    'http_req_duration{name:ride}': ['p(95)<250'],
    'http_req_duration{name:ping}': ['p(95)<100'],
    'http_req_failed{name:ping}': ['rate<0.01'],
  },
};

const rnd = (a, b) => a + Math.random() * (b - a);
const point = () => ({ lat: rnd(BOX.latMin, BOX.latMax), lon: rnd(BOX.lonMin, BOX.lonMax) });
const params = (name) => ({ headers: { 'Content-Type': 'application/json' }, tags: { name } });

export function setup() {
  for (let i = 0; i < DRIVERS; i++) {
    http.post(`${BASE}/v1/drivers/d${i}/location`, JSON.stringify(point()), params('seed'));
  }
}

export function ping() {
  const id = Math.floor(Math.random() * DRIVERS);
  const res = http.post(`${BASE}/v1/drivers/d${id}/location`, JSON.stringify({ ...point(), available: true }), params('ping'));
  check(res, { 'ping 204': (r) => r.status === 204 });
}

export function ride() {
  const body = JSON.stringify({ rider_id: `u${__VU}-${__ITER}`, pickup: point() });
  // 404 (no driver) is a valid business outcome, not a failed request.
  const res = http.post(`${BASE}/v1/rides`, body, {
    ...params('ride'),
    responseCallback: http.expectedStatuses(201, 404),
  });
  check(res, { 'ride 201/404': (r) => r.status === 201 || r.status === 404 });
  if (res.status === 201) {
    const src = res.json('eta_source');
    if (src === 'model') etaModel.add(1); else etaFallback.add(1);
    const done = http.post(`${BASE}/v1/rides/${res.json('ride_id')}/complete`, JSON.stringify(point()), params('complete'));
    check(done, { 'complete 204': (r) => r.status === 204 });
  } else if (res.status === 404) {
    noDriver.add(1);
  }
}

function pick(m, keys) {
  if (!m) return null;
  const out = {};
  for (const k of keys) out[k] = m.values[k];
  return out;
}

export function handleSummary(data) {
  const lat = ['med', 'p(90)', 'p(95)', 'p(99)', 'max', 'avg'];
  const m = data.metrics;
  const summary = {
    tag: TAG,
    config: { drivers: DRIVERS, ping_rps: PING_RPS, ride_rps: RIDE_RPS, duration: DURATION },
    ride_ms: pick(m['http_req_duration{name:ride}'], lat),
    ping_ms: pick(m['http_req_duration{name:ping}'], lat),
    ride_requests: m['http_reqs{name:ride}'] ? m['http_reqs{name:ride}'].values.count : undefined,
    eta_source_model: m.eta_source_model ? m.eta_source_model.values.count : 0,
    eta_source_fallback: m.eta_source_fallback ? m.eta_source_fallback.values.count : 0,
    rides_no_driver: m.rides_no_driver ? m.rides_no_driver.values.count : 0,
    http_req_failed_rate: m.http_req_failed ? m.http_req_failed.values.rate : undefined,
    dropped_iterations: m.dropped_iterations ? m.dropped_iterations.values.count : 0,
    thresholds_ok: Object.values(m).every((x) => !x.thresholds || Object.values(x.thresholds).every((t) => t.ok)),
  };
  return {
    stdout: JSON.stringify(summary, null, 2) + '\n',
    [`results/${TAG}.json`]: JSON.stringify(summary, null, 2),
  };
}
