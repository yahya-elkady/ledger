// Scenarios run one after another so they don't distort each other.
import http from 'k6/http';
import exec from 'k6/execution';
import { check, fail, sleep } from 'k6';
import { Counter } from 'k6/metrics';

const API = __ENV.API_URL || 'http://api:8080';
const MOCK = __ENV.MOCK_URL || 'http://mock:8081';
const VUS = Number(__ENV.VUS || 50);
const COPIES = Number(__ENV.COPIES || 10); // simultaneous requests per key
const RUN = `${Date.now()}`;

const PLAN = [
  ['warmup', 'create0', 5],
  ['create_mock_0ms', 'create0', 30],
  ['create_mock_100ms', 'create100', 30],
  ['get_charge', 'getCharge', 20],
  ['list_charges', 'listCharges', 20],
  ['idempotent_replay', 'replay', 20],
];

const scenarios = {};
const thresholds = {};
let at = 0;
for (const [name, fn, secs] of PLAN) {
  scenarios[name] = {
    executor: 'constant-vus', exec: fn, startTime: `${at}s`, duration: `${secs}s`,
    vus: name === 'idempotent_replay' ? Math.ceil(VUS / 5) : VUS, gracefulStop: '5s',
  };
  at += secs + 6; // leaves room for gracefulStop
  // Always-true thresholds: k6 only reports per-scenario numbers it has one for.
  thresholds[`http_req_duration{scenario:${name}}`] = ['max>=0'];
  thresholds[`http_reqs{scenario:${name}}`] = ['count>=0'];
  thresholds[`bad_responses{scenario:${name}}`] = ['count>=0'];
}

export const options = {
  scenarios, thresholds,
  setupTimeout: '60s',
  batch: COPIES, batchPerHost: COPIES,
  summaryTrendStats: ['avg', 'min', 'med', 'p(95)', 'p(99)', 'max'],
};

const bad = new Counter('bad_responses'); // anything but the expected 200/201
const replayKeys = new Counter('replay_keys');
const burst201 = new Counter('replay_burst_201');
const burst409 = new Counter('replay_burst_409');
const burstOther = new Counter('replay_burst_other');
const manyIds = new Counter('replay_keys_with_multiple_charge_ids');
const lateOk = new Counter('replay_later_retry_201');
const late409 = new Counter('replay_later_retry_409');
const lateOther = new Counter('replay_later_retry_other');

const headers = (key, idem) => ({
  Authorization: `Bearer ${key}`, 'Content-Type': 'application/json',
  ...(idem ? { 'Idempotency-Key': idem } : {}),
});
// The description carries the idempotency key so the mock can count per key.
const body = (idem, ms) => JSON.stringify({
  amount: 1099, currency: 'USD', processor: 'stripe',
  payment_method_id: `pm_mock_${ms}`, description: idem,
});
const count = (res, want) => { if (res.status !== want) bad.add(1); return res; };

export function setup() {
  for (let i = 0; http.get(`${API}/health`).status !== 200; i++) {
    if (i >= 30) fail('API never became healthy');
    sleep(1);
  }
  const reg = http.post(`${API}/v1/auth/register`, JSON.stringify({
    email: `load${RUN}@loadtest.local`, password: `loadtest-${RUN}`, business_name: 'Load Test',
  }), { headers: { 'Content-Type': 'application/json' } });
  if (reg.status !== 201) fail(`register: ${reg.status} ${reg.body}`);
  const k = http.post(`${API}/v1/apikeys`,
    JSON.stringify({ name: 'loadtest', type: 'secret', mode: 'test', scope: ['write'] }),
    { headers: headers(reg.json('access_token'), `key-${RUN}`) });
  if (k.status !== 201) fail(`api key: ${k.status}`);
  const key = k.json('key');

  // One Plaid charge proves that path is mocked too.
  const pk = `plaid-${RUN}`;
  const p = http.post(`${API}/v1/charges`, JSON.stringify({
    amount: 500, currency: 'USD', processor: 'plaid',
    payment_method_id: 'access_mock_0|acct', description: pk,
  }), { headers: headers(key, pk) });
  if (p.status !== 201) fail(`plaid charge: ${p.status} ${p.body}`);

  const ids = [];
  for (let i = 0; i < 100; i++) {
    const idem = `seed-${RUN}-${i}`;
    const r = http.post(`${API}/v1/charges`, body(idem, 0), { headers: headers(key, idem) });
    if (r.status !== 201) fail(`seed charge: ${r.status} ${r.body}`);
    ids.push(r.json('id'));
  }
  return { key, ids };
}

const uniqueKey = () => `${exec.scenario.name}-${RUN}-${exec.vu.idInTest}-${exec.vu.iterationInScenario}`;
function create(d, ms) {
  const idem = uniqueKey();
  const r = count(http.post(`${API}/v1/charges`, body(idem, ms), { headers: headers(d.key, idem) }), 201);
  check(r, { 'create is 201': (x) => x.status === 201 });
}
export function create0(d) { create(d, 0); }
export function create100(d) { create(d, 100); }

export function getCharge(d) {
  const id = d.ids[Math.floor(Math.random() * d.ids.length)];
  const r = count(http.get(`${API}/v1/charges/${id}`, { headers: headers(d.key), tags: { name: 'GET /v1/charges/:id' } }), 200);
  check(r, { 'get returns the charge': (x) => x.status === 200 && x.json('id') === id });
}

export function listCharges(d) {
  const r = count(http.get(`${API}/v1/charges?limit=20`, { headers: headers(d.key) }), 200);
  check(r, { 'list is 200': (x) => x.status === 200 });
}

// COPIES identical requests at once, then one retry after they all finish.
export function replay(d) {
  const idem = uniqueKey();
  const req = ['POST', `${API}/v1/charges`, body(idem, 100), { headers: headers(d.key, idem) }];
  replayKeys.add(1);
  const ids = {};
  for (const r of http.batch(Array.from({ length: COPIES }, () => req))) {
    count(r, 201);
    if (r.status === 201) { burst201.add(1); ids[r.json('id')] = true; }
    else if (r.status === 409) burst409.add(1);
    else burstOther.add(1);
  }
  if (Object.keys(ids).length > 1) manyIds.add(1);
  const again = count(http.post(req[1], req[2], req[3]), 201);
  if (again.status === 201) lateOk.add(1);
  else if (again.status === 409) late409.add(1);
  else lateOther.add(1);
}

export function teardown() {
  console.log(`MOCK_STATS ${http.get(`${MOCK}/__mock/stats`).body}`);
}

export function handleSummary(data) {
  delete data.setup_data; // holds the test API key; keep it out of the results
  const m = data.metrics;
  const v = (name) => (m[name] ? m[name].values : {});
  const ms = (x) => (x === undefined ? '-' : x.toFixed(1));
  const rows = [`Closed loop, ${VUS} VUs (${Math.ceil(VUS / 5)} VUs x ${COPIES} copies for replay)`, '',
    '| Scenario | Requests | Req/s | p50 ms | p95 ms | p99 ms | Not 200/201 |', '|---|---|---|---|---|---|---|'];
  for (const [name, , secs] of PLAN) {
    if (name === 'warmup') continue;
    const t = v(`http_req_duration{scenario:${name}}`);
    const n = v(`http_reqs{scenario:${name}}`).count || 0;
    const b = v(`bad_responses{scenario:${name}}`).count || 0;
    rows.push(`| ${name} | ${n} | ${(n / secs).toFixed(0)} | ${ms(t.med)} | ${ms(t['p(95)'])} | ${ms(t['p(99)'])} | ${n ? ((100 * b) / n).toFixed(2) : '-'}% |`);
  }
  rows.push('', '| Replay counter | Count |', '|---|---|');
  for (const n of ['replay_keys', 'replay_burst_201', 'replay_burst_409', 'replay_burst_other',
    'replay_keys_with_multiple_charge_ids', 'replay_later_retry_201', 'replay_later_retry_409', 'replay_later_retry_other']) {
    rows.push(`| ${n} | ${v(n).count || 0} |`);
  }
  const md = `${rows.join('\n')}\n`;
  return { stdout: `\n${md}`, '/results/k6-summary.md': md, '/results/k6-summary.json': JSON.stringify(data, null, 2) };
}
