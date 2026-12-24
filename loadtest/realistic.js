// A rush in one neighbourhood with a fleet that can run out.
//
//   docker compose run --rm k6 run realistic.js
//   docker compose run --rm -e TAG=rush-ample -e DRIVERS=1200 k6 run realistic.js
//
// dispatch.js keeps supply constant to measure latency. Here:
//   - every driver is one VU that pings its own position every 5 s;
//   - 70% of pickups fall within ~600 m of Penn Station;
//   - demand goes base -> spike -> base;
//   - a matched driver stays busy for the pickup plus the trip, then is freed
//     at the drop-off, so the spike can use up the fleet;
//   - a rider who gets "no driver" retries up to 4 times with the same
//     Idempotency-Key, then gives up.
//
// Time inside a ride runs SPEEDUP times faster than the clock (a 10 minute
// trip holds the driver for 5 s at 120), so that a 3 minute test sees each
// driver finish many rides. Requests, pings and retries run in real time.
import http from 'k6/http';
import { check, sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';

const BASE = __ENV.BASE_URL || 'http://localhost:8080';
const DRIVERS = parseInt(__ENV.DRIVERS || '400');
const BASE_RPS = parseInt(__ENV.BASE_RPS || '30');
const SPIKE_RPS = parseInt(__ENV.SPIKE_RPS || '100');
const SPEEDUP = parseFloat(__ENV.SPEEDUP || '120');
const TAG = __ENV.TAG || 'rush';
// With PATIENCE_S set, a rider retries about every 2 s until that time is up
// instead of making 5 tries. Use it to compare batching with greedy: a batched
// try takes up to 5 s, so 5 tries would be a longer wait than without batching.
const PATIENCE_S = parseFloat(__ENV.PATIENCE_S || '0');
const MAX_TRIES = PATIENCE_S ? 1000 : 5;

const BOX = { latMin: 40.705, latMax: 40.79, lonMin: -74.005, lonMax: -73.955 };
const HOTSPOT = { lat: 40.7506, lon: -73.9935 }; // Penn Station
const HOTSPOT_SHARE = 0.7;
const PHASES = [['before', 45], ['spike', 45], ['after', 60]]; // seconds, after a 10 s warm-up
const WARMUP = 10;
const TOTAL = WARMUP + PHASES.reduce((s, p) => s + p[1], 0);

const requests = new Counter('rider_requests');
const matched = new Counter('rider_matched');
const matchedFirst = new Counter('rider_matched_first_try');
const gaveUp = new Counter('rider_gave_up');
const fallback = new Counter('rider_eta_fallback');
const batched = new Counter('rider_batched');
const callMs = new Trend('ride_call_ms', true);
const toMatchMs = new Trend('time_to_match_ms', true);
const etaS = new Trend('predicted_eta_s');
// Per call, not per rider, from the matcher's own /metrics; retries count again.
const RESULTS = ['matched_model', 'matched_fallback', 'no_driver', 'lost_race'];
const results = {};
for (const k of RESULTS) results[k] = new Counter(`calls_${k}`);

// Thresholds that always pass make k6 keep one sub-metric per phase.
const thresholds = {};
for (const [p] of PHASES) {
  for (const c of ['rider_requests', 'rider_matched', 'rider_matched_first_try', 'rider_gave_up', 'rider_eta_fallback', 'rider_batched']) {
    thresholds[`${c}{phase:${p}}`] = ['count>=0'];
  }
  for (const t of ['ride_call_ms', 'time_to_match_ms', 'predicted_eta_s']) thresholds[`${t}{phase:${p}}`] = ['max>=0'];
}
thresholds['http_req_failed'] = ['rate<0.001'];

export const options = {
  summaryTrendStats: ['med', 'p(95)', 'p(99)', 'max'],
  setupTimeout: '60s',
  thresholds,
  scenarios: {
    drivers: {
      executor: 'constant-vus', exec: 'driver', vus: DRIVERS,
      duration: `${TOTAL + 20}s`, gracefulStop: '1s',
    },
    riders: {
      executor: 'ramping-arrival-rate', exec: 'rider', startTime: '5s',
      startRate: BASE_RPS, timeUnit: '1s', preAllocatedVUs: 2400, maxVUs: 2500, gracefulStop: '60s', // the longest trip holds a driver for ~40 s
      stages: [
        { target: BASE_RPS, duration: `${WARMUP - 5 + PHASES[0][1]}s` },
        { target: SPIKE_RPS, duration: '1s' },
        { target: SPIKE_RPS, duration: `${PHASES[1][1] - 1}s` },
        { target: BASE_RPS, duration: '1s' },
        { target: BASE_RPS, duration: `${PHASES[2][1] - 1}s` },
      ],
    },
  },
};

const rnd = (a, b) => a + Math.random() * (b - a);
const point = () => ({ lat: rnd(BOX.latMin, BOX.latMax), lon: rnd(BOX.lonMin, BOX.lonMax) });
const gauss = () => Math.sqrt(-2 * Math.log(1 - Math.random())) * Math.cos(2 * Math.PI * Math.random());
const params = (name, headers) => ({ headers: { 'Content-Type': 'application/json', ...headers }, tags: { name } });

function pickup() {
  if (Math.random() > HOTSPOT_SHARE) return point();
  // sd 300 m, so ~86% of these are within 600 m
  return { lat: HOTSPOT.lat + (gauss() * 0.3) / 111.2, lon: HOTSPOT.lon + (gauss() * 0.3) / 84.2 };
}

function phase() {
  let t = exec.instance.currentTestRunDuration / 1000 - WARMUP;
  if (t < 0) return 'warmup';
  for (const [name, len] of PHASES) {
    if (t < len) return name;
    t -= len;
  }
  return 'end';
}

// Matcher-side reasons for "no driver": nobody in range, or every candidate
// was claimed by another rider first. Riders see the same 404 for both.
function outcomes() {
  const out = {};
  const text = http.get(`${BASE}/metrics`, params('metrics')).body;
  for (const m of text.matchAll(/matching_matches_total\{[^}]*?="([^"]+)"\} (\S+)/g)) out[m[1]] = parseFloat(m[2]);
  return out;
}

export function setup() {
  return { before: outcomes() };
}

let pos = null;
export function driver() {
  if (!pos) {
    pos = point();
    sleep(Math.random() * 4);
  } else { // ~25 km/h random walk
    pos.lat += (gauss() * 0.025) / 111.2;
    pos.lon += (gauss() * 0.025) / 84.2;
  }
  const id = exec.vu.idInTest;
  const r = http.post(`${BASE}/v1/drivers/r${id}/location`, JSON.stringify({ ...pos, available: true }), params('ping'));
  check(r, { 'ping 204': (x) => x.status === 204 });
  sleep(5);
}

export function rider() {
  const tag = { phase: phase() };
  const key = `${exec.scenario.iterationInTest}`;
  const body = JSON.stringify({ rider_id: `u${key}`, pickup: pickup() });
  const t0 = Date.now();
  requests.add(1, tag);
  for (let attempt = 1; attempt <= MAX_TRIES; attempt++) {
    const res = http.post(`${BASE}/v1/rides`, body, {
      ...params('ride', { 'Idempotency-Key': key }), responseCallback: http.expectedStatuses(201, 404),
    });
    callMs.add(res.timings.duration, tag);
    if (res.status === 201) {
      const m = res.json();
      matched.add(1, tag);
      if (attempt === 1) matchedFirst.add(1, tag);
      if (m.eta_source !== 'model') fallback.add(1, tag);
      if (m.batched) batched.add(1, tag);
      toMatchMs.add(Date.now() - t0, tag);
      etaS.add(m.eta_seconds, tag);
      const trip = Math.min(Math.max(600 * Math.exp(0.6 * gauss()), 120), 3600);
      sleep((m.eta_seconds + trip) / SPEEDUP);
      const done = http.post(`${BASE}/v1/rides/${m.ride_id}/complete`, JSON.stringify(point()), params('complete'));
      check(done, { 'complete 204': (r) => r.status === 204 });
      return;
    }
    if (PATIENCE_S) {
      if ((Date.now() - t0) / 1000 + 2 > PATIENCE_S) break;
      sleep(rnd(1.6, 2.4));
    } else if (attempt < MAX_TRIES) sleep(rnd(0.8, 1.2) * attempt);
  }
  gaveUp.add(1, tag);
}

export function teardown(data) {
  const after = outcomes();
  for (const k of RESULTS) results[k].add((after[k] || 0) - (data.before[k] || 0));
}

export function handleSummary(data) {
  const m = data.metrics;
  const val = (name, p, f) => (m[`${name}{phase:${p}}`] ? m[`${name}{phase:${p}}`].values[f] : 0) || 0;
  const pct = (a, b) => (b ? Math.round((1000 * a) / b) / 10 : null);
  const r1 = (x) => Math.round(x * 10) / 10;
  const phases = {};
  for (const [p, len] of PHASES) {
    const n = val('rider_requests', p, 'count');
    const ok = val('rider_matched', p, 'count');
    phases[p] = {
      seconds: len, riders: n,
      matched_first_try_pct: pct(val('rider_matched_first_try', p, 'count'), n),
      matched_pct: pct(ok, n), gave_up_pct: pct(val('rider_gave_up', p, 'count'), n),
      eta_from_model_pct: pct(ok - val('rider_eta_fallback', p, 'count'), ok),
      batched_pct: pct(val('rider_batched', p, 'count'), ok),
      call_ms: { p50: r1(val('ride_call_ms', p, 'med')), p95: r1(val('ride_call_ms', p, 'p(95)')), p99: r1(val('ride_call_ms', p, 'p(99)')) },
      time_to_match_ms: { p50: r1(val('time_to_match_ms', p, 'med')), p95: r1(val('time_to_match_ms', p, 'p(95)')) },
      predicted_eta_s_p50: r1(val('predicted_eta_s', p, 'med')),
    };
  }
  const summary = {
    tag: TAG,
    config: { drivers: DRIVERS, base_rps: BASE_RPS, spike_rps: SPIKE_RPS, hotspot_share: HOTSPOT_SHARE, speedup: SPEEDUP,
      ...(PATIENCE_S ? { patience_s: PATIENCE_S } : { max_tries: MAX_TRIES }) },
    phases,
    matcher_calls: Object.fromEntries(RESULTS.map((k) => [k, m[`calls_${k}`] ? m[`calls_${k}`].values.count : 0])),
    http_req_failed_rate: m.http_req_failed.values.rate,
    dropped_iterations: m.dropped_iterations ? m.dropped_iterations.values.count : 0,
  };
  return { stdout: JSON.stringify(summary, null, 2) + '\n', [`results/${TAG}.json`]: JSON.stringify(summary, null, 2) };
}
