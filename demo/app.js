// Cabs, their positions (traffic.js) and the other riders are simulated. Every match,
// ETA, batch, rejection and cancellation comes from the running services.
const CABS = 70, RUSH_CABS = 8, RUSH_RIDERS = 12, PING_MS = 2500;
const CITY_RIDER_MS = 6000;        // one other rider about this often
const PATIENCE_MS = 90000;         // a rider gives up after this long
const TIMES_SQUARE = { lat: 40.758, lon: -73.9855 };

const $ = (id) => document.getElementById(id);
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
const mmss = (s) => `${Math.floor(Math.round(s) / 60)}:${String(Math.round(s) % 60).padStart(2, '0')}`;
// Starts with the time, so of two open pages the newer one has the larger id.
const session = Date.now().toString(36) + Math.random().toString(36).slice(2, 5).padEnd(3, '0');

// All pages share one matching service. Two at once would hand each other's
// riders cabs that neither can show, so the older page gives way.
const giveWay = () => location.replace('paused.html');
const tabs = new BroadcastChannel('dispatch-eta');
tabs.onmessage = (e) => { if (e.data > session) giveWay(); };
tabs.postMessage(session);

// A ride request can stay open for 5 s, and browsers allow 6 connections per
// host. Waiting riders would block each other and the cabs' pings, so on
// localhost ride requests are spread over r0..r5.localhost (all this machine).
let turn = 0;
const rideHost = () => (location.hostname === 'localhost' ? `//r${turn++ % 6}.localhost:${location.port || 80}/` : '');

async function api(path, body, method = 'POST') {
  // no JSON content type: it would cost a CORS preflight on the other hosts
  const res = await fetch(`${path === 'rides' ? rideHost() : ''}api/v1/${path}`, method === 'GET' ? {} : {
    method, body: JSON.stringify(body || {}),
  });
  $('down').hidden = res.status < 500;
  return { status: res.status, body: res.status === 204 ? null : await res.json().catch(() => null) };
}
const call = (...a) => api(...a).catch(() => { $('down').hidden = false; return { status: 0, body: null }; });

function log(text, kind = '') {
  const li = document.createElement('li');
  li.textContent = text;
  li.className = kind;
  $('log').prepend(li);
  while ($('log').children.length > 5) $('log').lastChild.remove();
}

// ---- cabs
const cabs = new Map();
const medallion = () => `${1 + Math.floor(Math.random() * 9)}${pick('ABCDEFGHJKLMNPVWXY')}${10 + Math.floor(Math.random() * 90)}`;

// A street corner with nobody near it.
function freeSpot() {
  const others = [...cabs.values()];
  for (let i = 0; ; i++) {
    const n = Math.floor(Math.random() * nodes.length);
    if (i > 200 || roomAt(nodes[n].x, nodes[n].y, others)) return n;
  }
}

function addCab() {
  let name = medallion();
  while (cabs.has(`${session}-${name}`)) name = medallion();
  const c = { id: `${session}-${name}`, name, busy: false, off: false };
  spawn(c, freeSpot());
  cabs.set(c.id, c);
}

function ping(c) {
  c.sent = { lat: c.lat, lon: c.lon }; // where the matcher believes this cab is
  return call(`drivers/${c.id}/location`, { ...c.sent, available: !c.off && !document.hidden });
}

const tone = (c) => (mine && mine.cab === c ? 'mine' : c.busy ? 'busy' : c.off ? 'off' : 'free');

// ---- riders
const riders = new Set();
let mine = null;

const PIN = (color, dot) => `<span></span><svg viewBox="0 0 38 48"><path d="M19 47C15 38 3 31 3 18a16 16 0 0 1 32 0c0 13-12 20-16 29z" fill="${color}"/><circle cx="19" cy="18" r="7" fill="${dot}"/></svg>`;

// Riders stand on a street, so their cab can drive right up to them.
function addRider(at, you) {
  const node = nearestNode(at), p = { lat: nodes[node].lat, lon: nodes[node].lon }, el = document.createElement('div');
  el.className = you ? 'pin' : 'rider wait';
  if (you) { el.innerHTML = PIN('#17191f', '#ffc61a'); el.firstChild.textContent = 'Pickup'; }
  const r = { name: `${session}-r${Math.random().toString(36).slice(2, 8)}`, you, p, node, el, waiting: !you, over: false, no: new Set() };
  r.marker = new maplibregl.Marker({ element: el, anchor: you ? 'bottom' : 'center' }).setLngLat([p.lon, p.lat]).addTo(map);
  riders.add(r);
  return r;
}
function removeRider(r) { r.over = true; r.waiting = false; r.marker.remove(); if (r.flag) r.flag.remove(); riders.delete(r); }

// An assigned driver can belong to a page that was just closed. Nobody drives
// that cab, so it says no, and the matcher finds the next one. If its page is
// newer than this one (say, in another browser), this one gives way.
async function cabFor(ride) {
  for (let i = 0; i < 20; i++) {
    if (!ride.driver_id) return null;
    if (cabs.has(ride.driver_id)) return cabs.get(ride.driver_id);
    const owner = ride.driver_id.split('-')[0];
    if (owner.length === session.length && owner > session) { giveWay(); return null; }
    await call(`rides/${ride.ride_id}/reject`, { driver_id: ride.driver_id });
    const now = await call(`rides/${ride.ride_id}`, null, 'GET');
    if (now.status !== 200) return null;
    Object.assign(ride, { driver_id: undefined }, now.body);
  }
  return null;
}

// Asks until a cab is found, the rider gives up, or cancels.
async function request(r) {
  let until = Date.now() + PATIENCE_MS;
  while (!r.over && Date.now() < until) {
    if (document.hidden) { await wait(1000); until = Date.now() + PATIENCE_MS; continue; }
    r.seen = freeNow();
    const res = await call('rides', { rider_id: r.name, pickup: r.p, ...(r.to && { dropoff: r.to.p }) });
    if (res.status === 201) {
      const cab = await cabFor(res.body);
      if (cab) {
        if (r.over) { call(`rides/${res.body.ride_id}/cancel`); return null; }
        $('mode').textContent = res.body.batched ? '5 s batch' : 'Instant'; // as the service reports it
        return { ...res.body, cab };
      }
    }
    if (res.status === 201 || res.status === 404) await wait(800 + Math.random() * 800); else await wait(3000);
  }
  return null;
}

async function trip(r, ride) {
  const { cab } = ride;
  r.waiting = false; r.ride = ride; r.cab = cab;
  r.el.classList.remove('wait');
  cab.busy = true;
  drawLines();
  const arrived = send(cab, r.node);
  r.metres = Math.max(metresLeft(cab), 1);
  if (r.you) frameRide(r);
  await arrived;
  if (r.over || r.cab !== cab) return;
  cab.pause = 1.5; // the rider gets in
  if (r.to) return carry(r, ride);
  removeRider(r);
  // in the rush hour a short ride straight on, so the riders in line get a turn
  await send(cab, rush ? roam(cab)[7] : nearestNode(jitter(cab, 900)));
  await complete(cab, ride);
}

async function complete(cab, ride) {
  await call(`rides/${ride.ride_id}/complete`, { lat: cab.lat, lon: cab.lon });
  cab.busy = false;
  if (rush && !rush.cabs.has(cab)) setDuty(cab, false);
}

async function cityRider(p) {
  const r = addRider(p || { ...pick(nodes) }, false);
  const ride = await request(r);
  if (!ride) { if (!r.over) { removeRider(r); log('A rider gave up'); } return null; }
  if (ride.batched) batchSeen(ride);
  trip(r, ride);
  return ride;
}

// ---- your ride
function show(status, s, title, detail) {
  $('ride').dataset.s = s;
  $('status').textContent = status;
  $('cab').textContent = title; $('detail').textContent = detail;
}
const minutes = (s) => (s < 45 ? 'Arriving now' : `${Math.round(s / 60)} min`);
const metresLeft = (c) => (c.path ? [c.to, ...c.path].reduce((m, n, i, all) => m + (i ? metres(nodes[all[i - 1]], nodes[n]) : metres(c, nodes[n])), 0) : 0);

// Counts the predicted pickup time down with the distance the cab still has.
function countdown() {
  const r = mine;
  if (!r || !r.cab || !r.cab.path) return;
  const part = Math.min(1, metresLeft(r.cab) / r.metres), left = (r.riding ? r.ride.trip : r.ride).eta_seconds * part;
  $('cab').textContent = r.riding ? (left < 45 ? 'Almost there' : `${r.to.name} in ${minutes(left)}`)
    : left < 45 ? 'Your cab is arriving' : `Pickup in ${minutes(left)}`;
  (r.riding ? r.flag.getElement() : r.el).firstChild.textContent = minutes(left);
  $('progress').firstChild.style.width = `${100 * (1 - part)}%`;
}

// Brings the cab and where it is going into the part of the map the panels leave free.
function frameRide(r) {
  const phone = innerWidth <= 760, c = r.cab, to = r.riding ? r.to.p : r.p;
  map.fitBounds(new maplibregl.LngLatBounds([c.lon, c.lat], [c.lon, c.lat]).extend([to.lon, to.lat]), {
    bearing: map.getBearing(), pitch: map.getPitch(), maxZoom: 16, duration: 900,
    padding: phone ? { top: 170, bottom: Math.round(innerHeight * 0.55), left: 75, right: 75 } : { top: 130, bottom: 90, left: 450, right: innerWidth > 1000 ? 350 : 60 },
  });
}
function buttons(...on) { $('actions').hidden = !on.length; for (const id of ['reject', 'cancel', 'again']) $(id).hidden = !on.includes(id); }

// What the matcher had to choose from: the nearest free cabs, scored by the
// same model. The matcher decides on its own; this list only explains it.
// It uses the cabs as they were when the ride was requested (freeNow below).
const freeNow = () => new Map([...cabs.values()].filter((c) => !c.busy && !c.off).map((c) => [c, c.sent]));

async function explain(r, cab, eta) {
  const seen = r.ride.batched ? freeNow() : r.seen; // a batch is decided at its end
  const at = (c) => seen.get(c) || c.sent;
  r.taken = [...cabs.values()].filter((c) => c.busy && c !== cab && !r.no.has(c) && metres(c, r.p) < metres(at(cab), r.p)).length;
  const near = [...cabs.values()].filter((c) => (seen.has(c) && !c.busy) || c === cab || r.no.has(c)) // busy by now: another rider got it
    .map((c) => ({ c, m: metres(at(c), r.p) })).sort((a, b) => a.m - b.m).slice(0, 8);
  if (!near.some((n) => n.c === cab)) near.push({ c: cab, m: metres(at(cab), r.p) });
  const candidates = near.map(({ c }) => ({ id: c.id, ...at(c) }));
  let etas = null;
  try {
    const res = await fetch('eta/batch', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ pickup: r.p, candidates }) });
    if (res.ok) etas = (await res.json()).etas;
  } catch { /* the model is down; the matcher fell back too */ }
  if (mine !== r || r.cab !== cab) return;
  $('cands').textContent = '';
  if (!etas) return;
  const rows = near.map((n, i) => ({ ...n, s: n.c === cab ? eta : etas[i].eta_seconds })).sort((a, b) => a.s - b.s).slice(0, 8);
  const max = Math.max(...rows.map((x) => x.s));
  for (const x of rows) {
    const li = document.createElement('li');
    li.className = x.c === cab ? 'won' : r.no.has(x.c) ? 'no' : '';
    const [a, b, c, d] = ['span', 'span', 'span', 'span'].map((t) => li.appendChild(document.createElement(t)));
    a.textContent = x.c.name;
    b.appendChild(document.createElement('i')).style.width = `${(100 * x.s) / max}%`;
    c.textContent = mmss(x.s);
    d.textContent = x.m < 1000 ? `${Math.round(x.m)} m` : `${(x.m / 1000).toFixed(1)} km`;
    $('cands').appendChild(li);
  }
  const taken = r.taken === 0 ? '' : r.taken === 1 ? ' A nearer cab already had a rider.' : ` ${r.taken} nearer cabs already had a rider.`;
  const closer = near.filter((n) => n.c !== cab && !r.no.has(n.c) && n.m < metres(at(cab), r.p)).length;
  $('reason').textContent = (r.ride.batched ? 'Cabs are scarce, so waiting riders were matched together for the lowest total wait.'
    : closer === 0 ? 'It is the nearest free cab and gets here first.'
      : `It gets here first. ${closer === 1 ? 'One free cab was nearer, but slower' : `${closer} free cabs were nearer, but slower`}.`) + taken;
}

function assigned(r, ride) {
  show('On the way', 'assigned', `Pickup in ${minutes(ride.eta_seconds)}`,
    ride.eta_p90_seconds ? `9 out of 10 times within ${minutes(ride.eta_p90_seconds)}` : 'Estimated from distance only');
  $('plateNo').textContent = ride.cab.name;
  $('source').textContent = ride.eta_source === 'model' ? 'ETA from the model' : 'ETA model is down';
  $('reason').textContent = '';
  $('trip').textContent = `Then ${tripTime(r, ride)} to ${r.to.name}, ${r.km.toFixed(1)} km by road`;
  buttons('reject', 'cancel');
}

// The first click says where you are, the second where you want to go.
function choose(p, name) {
  if (mine && !mine.riding && mine.to) return; // a cab is being found or on its way: cancel first
  if (metres(nodes[nearestNode(p)], p) > 250) { $('detail').textContent = 'No streets there. Pick a spot in Midtown.'; return; }
  if (mine && !mine.riding) return destination(mine, p, name || 'your stop');
  if (mine) leave();
  const r = mine = addRider(p, true);
  r.from = name || 'your pin';
  for (const b of $('places').children) b.hidden = b.firstChild.textContent === name;
  show('Where to?', 'plan', 'Where to?', `Pickup at ${r.from}. Now tap your destination, or pick one:`);
  buttons('cancel');
}

function destination(r, p, name) {
  const node = nearestNode(p), at = { lat: nodes[node].lat, lon: nodes[node].lon };
  if (metres(at, r.p) < 200) { $('detail').textContent = 'That is right next to your pickup. Pick a spot further away.'; return; }
  const path = [r.node, ...route(-1, r.node, node).slice(1)], el = document.createElement('div');
  r.plan = path;
  r.km = path.reduce((m, n, i) => m + (i ? metres(nodes[path[i - 1]], nodes[n]) : 0), 0) / 1000;
  r.to = { p: at, node, name };
  el.className = 'pin';
  el.innerHTML = PIN('#d93a2b', '#fff');
  el.firstChild.textContent = 'Destination';
  r.flag = new maplibregl.Marker({ element: el, anchor: 'bottom' }).setLngLat([at.lon, at.lat]).addTo(map);
  drawLines();
  hail();
}
const tripTime = (r, ride) => minutes(Math.max(ride.trip.eta_seconds, 46));

// The rider is in the cab and drives to the destination.
async function carry(r, ride) {
  const { cab } = ride;
  r.riding = true; r.marker.remove();
  const arrived = send(cab, r.to.node);
  r.metres = Math.max(metresLeft(cab), 1);
  show('On your trip', 'riding', `${r.to.name} in ${tripTime(r, ride)}`,
    ride.trip.eta_p90_seconds ? `9 out of 10 times within ${minutes(ride.trip.eta_p90_seconds)}` : 'Estimated from distance only');
  $('source').textContent = ride.trip.eta_source === 'model' ? 'Trip time from the model' : 'ETA model is down';
  $('trip').textContent = `From ${r.from}, ${r.km.toFixed(1)} km by road`;
  $('cands').textContent = '';
  buttons('again');
  log(`You: picked up by ${cab.name}`, 'you');
  drawLines();
  frameRide(r);
  await arrived;
  await complete(cab, ride);
  if (mine !== r) return;
  leave();
  show('Arrived', '', 'You have arrived', `The ride with ${cab.name} is over, and the cab is free again. Tap the map for a new pickup, or start from here:`);
  log(`You: arrived at ${r.to.name}`, 'you');
}

// Stops following a trip. The cab drives on to the destination by itself.
function leave() {
  removeRider(mine); mine = null;
  allPlaces(); buttons(); drawLines();
}
const allPlaces = () => { for (const b of $('places').children) b.hidden = false; };
const START = ['Ready', '', 'Where are you?', 'Tap the map to drop your pickup pin, or start from here:'];

async function hail() {
  const r = mine;
  r.waiting = true;
  r.el.classList.add('wait');
  $('cands').textContent = '';
  show('Looking', 'waiting', 'Finding your cab', rush ? 'More riders than free cabs, so everyone is matched together every 5 seconds.' : 'Comparing the free cabs around you.');
  buttons('cancel');
  const ride = await request(r);
  if (r.over) return;
  if (!ride) {
    removeRider(r); mine = null;
    show('No cab', 'failed', 'No cab found', 'Nobody was free within 90 seconds. Try again in a moment.');
    allPlaces(); buttons();
    log('You: no cab found', 'you');
    return;
  }
  log(`You: cab ${ride.cab.name}, ${mmss(ride.eta_seconds)} away`, 'you');
  if (ride.batched) batchSeen(ride);
  assigned(r, ride);
  trip(r, ride);
  explain(r, ride.cab, ride.eta_seconds);
}

async function cancelMine() {
  const r = mine;
  if (!r) return;
  if (r.riding) { leave(); show(...START); return; }
  mine = null;
  allPlaces();
  removeRider(r);
  if (r.ride) {
    await call(`rides/${r.ride.ride_id}/cancel`);
    await release(r.cab);
  }
  drawLines();
  $('cands').textContent = '';
  show('Cancelled', '', 'Ride cancelled', (r.cab ? `Cab ${r.cab.name} is free again. ` : '') + 'Tap the map to try again, or start from here:');
  allPlaces(); buttons();
  if (r.to) log('You: cancelled', 'you');
}

// A freed cab is matchable again from its next ping, so wait for that ping
// before treating it as free.
async function release(c) { stopCab(c); await ping(c); c.busy = false; }

async function rejectMine() {
  const r = mine;
  if (!r || !r.ride || r.asking) return;
  r.asking = true;
  const old = r.cab;
  r.seen = freeNow();
  const res = await call(`rides/${r.ride.ride_id}/reject`, { driver_id: old.id });
  const now = await call(`rides/${r.ride.ride_id}`, null, 'GET');
  r.asking = false;
  if (mine !== r || res.status !== 204 || now.status !== 200) return;
  r.no.add(old);
  r.cab = null;
  await release(old);
  const cab = await cabFor(now.body);
  if (mine !== r) return;
  log(`${old.name} said no${cab ? `, ${cab.name} takes it` : ''}`, 'you');
  if (!cab) {
    removeRider(r); mine = null; drawLines();
    $('cands').textContent = '';
    show('No cab', 'failed', 'Nobody left to ask', 'Every free cab in range said no or is taken.');
    allPlaces(); buttons();
    return;
  }
  const ride = { ...now.body, cab };
  assigned(r, ride);
  trip(r, ride);
  explain(r, cab, ride.eta_seconds);
}

// ---- rush hour
let rush = null, batchSize = 0, batchTimer = null;
function batchSeen() { // riders of one batch are answered within a moment of each other
  batchSize++;
  clearTimeout(batchTimer);
  batchTimer = setTimeout(() => { log(batchSize === 1 ? 'A waiting rider got a cab' : `${batchSize} riders matched together`, 'batch'); batchSize = 0; }, 400);
}

// An off-duty cab drives on, but the matcher does not get to see it.
function setDuty(c, on) {
  if (c.off === !on) return;
  c.off = !on; ping(c);
}

// The rush hour runs by itself: 12 riders ask at once while only 8 cabs work.
// The first 8 are matched together, the others when a cab is free again.
async function rushHour() {
  const run = rush = { cabs: new Set() }, over = () => rush !== run;
  const step = (n) => [...$('steps').children].forEach((li, i) => { li.className = i < n ? 'done' : i === n ? 'now' : ''; });
  $('scene').hidden = false; $('result').textContent = '';
  $('rush').textContent = 'Stop'; $('rush').classList.add('on');
  step(0);
  if (!mine) map.easeTo({ center: [TIMES_SQUARE.lon, TIMES_SQUARE.lat], zoom: 14.8, duration: 1200 });
  const idle = [...cabs.values()].filter((c) => !c.busy);
  for (const c of idle) setDuty(c, false);
  await wait(1500);
  if (over()) return;
  step(1);
  let got = 0, waited = 0;
  const all = Promise.all(Array.from({ length: RUSH_RIDERS }, async (_, i) => {
    await wait(i * 60);
    const from = Date.now(), ride = await cityRider(jitter(TIMES_SQUARE, 450));
    if (over()) return;
    if (ride) { got++; waited += Date.now() - from; }
    $('result').textContent = `${got} of ${RUSH_RIDERS} riders have a cab`;
    if (got >= RUSH_CABS) step(3);
  }));
  await wait(2600);
  if (over()) return;
  step(2);
  const back = idle.filter((c) => c.off && !c.busy).sort((a, b) => metres(a, TIMES_SQUARE) - metres(b, TIMES_SQUARE));
  for (let i = 0; i < RUSH_CABS; i++) { run.cabs.add(back[i]); setDuty(back[i], true); }
  await all;
  if (over()) return;
  step(4);
  $('result').textContent = `${got === RUSH_RIDERS ? `All ${got}` : `${got} of ${RUSH_RIDERS}`} riders got a cab, after ${Math.round(waited / got / 1000) || 0} s on average. All cabs are back on duty.`;
  endRush('Run it again');
}

function endRush(label) {
  rush = null;
  $('rush').textContent = label; $('rush').classList.remove('on');
  for (const c of cabs.values()) if (!c.busy) setDuty(c, true);
}
const jitter = (p, m) => nodes[nearestNode({ lat: p.lat + (Math.random() - 0.5) * 2 * m / KY, lon: p.lon + (Math.random() - 0.5) * 2 * m / KX })];

// ---- map
const map = new maplibregl.Map({
  container: 'map', style: 'https://tiles.openfreemap.org/styles/dark', center: [-73.9868, 40.7552], zoom: 15, bearing: 29, pitch: 40,
  attributionControl: { compact: true }, maxBounds: [[-74.06, 40.70], [-73.91, 40.81]],
});

function drawLines() {
  const src = map.getSource('lines');
  if (!src) return;
  const f = [];
  for (const r of riders) {
    const c = r.cab;
    if (r.plan && !r.riding) f.push({ type: 'Feature', properties: { you: false, plan: true }, geometry: { type: 'LineString', coordinates: r.plan.map((n) => [nodes[n].lon, nodes[n].lat]) } });
    if (!c || !c.path) continue;
    f.push({ type: 'Feature', properties: { you: !!r.you }, geometry: { type: 'LineString',
      coordinates: [[c.lon, c.lat], ...[c.to, ...c.path].map((n) => [nodes[n].lon, nodes[n].lat])] } });
  }
  src.setData({ type: 'FeatureCollection', features: f });
}

function stats() {
  let free = 0;
  for (const c of cabs.values()) if (!c.busy && !c.off) free++;
  const waiting = [...riders].filter((r) => r.waiting).length;
  $('free').textContent = free;
  $('waiting').textContent = waiting;
}

const plateEl = document.createElement('div');
plateEl.className = 'plate';
const plate = new maplibregl.Marker({ element: plateEl, anchor: 'bottom', offset: [0, -20] });
let last = 0, tick = 0;
function frame(now) {
  const dt = Math.min((now - last) / 1000, 0.25);
  last = now;
  const driving = [...cabs.values()], steps = holding() ? 0 : Math.ceil(dt * 30);
  for (let i = 0; i < steps; i++) driveAll(driving, dt / steps);
  const cab = mine && mine.cab;
  if (cab) plate.setLngLat([cab.draw.lon, cab.draw.lat]).addTo(map).getElement().textContent = cab.name; else plate.remove();
  map.triggerRepaint();
  if (++tick % 4 === 0) { drawLines(); stats(); countdown(); guideTick(); }
  requestAnimationFrame(frame);
}

const LAND = '#eef0ec', ROAD = '#ffffff', EDGE = '#cfd4d9';
const roadWidth = (z13, z15, z17, more = 0) => ['interpolate', ['exponential', 1.6], ['zoom'], 13, z13 + more, 15, z15 + more, 17, z17 + more];

// Repaints the base style as a light street map.
function paintCity() {
  const set = (id, prop, v) => map.getLayer(id) && map.setPaintProperty(id, prop, v);
  set('background', 'background-color', LAND);
  for (const id of ['landuse_residential', 'landcover_ice_shelf', 'landcover_glacier', 'road_area_pier']) set(id, 'fill-color', LAND);
  set('road_pier', 'line-color', LAND);
  set('water', 'fill-color', '#a8d4ec'); set('waterway', 'line-color', '#a8d4ec');
  for (const id of ['landuse_park', 'landcover_wood']) { set(id, 'fill-color', '#c9e7bd'); set(id, 'fill-opacity', 1); }
  set('building', 'fill-color', '#e0e3e2'); set('building', 'fill-outline-color', '#d3d7d7'); set('building', 'fill-opacity', 1);
  for (const l of map.getStyle().layers) {
    if (/^railway|^road_oneway|^highway_path|_subtle$/.test(l.id)) map.setLayoutProperty(l.id, 'visibility', 'none');
    else if (/^highway_(minor|major|motorway)/.test(l.id)) {
      map.setPaintProperty(l.id, 'line-color', /casing/.test(l.id) ? EDGE : ROAD);
      map.setPaintProperty(l.id, 'line-opacity', 1);
      const modern = JSON.stringify(l.filter || '').includes('"get"'); // the style mixes both filter syntaxes
      map.setFilter(l.id, ['all', ...(l.filter ? [l.filter] : []), ['!=', modern ? ['get', 'brunnel'] : 'brunnel', 'tunnel']]);
    } else if (/^(highway_name|place_)/.test(l.id)) {
      map.setPaintProperty(l.id, 'text-color', /place/.test(l.id) ? '#5d6673' : '#7d8591');
      map.setPaintProperty(l.id, 'text-halo-color', '#ffffff');
      map.setPaintProperty(l.id, 'text-halo-width', 1.5);
    }
  }
  map.setLayerZoomRange('highway_name_other', 14.5, 24);
  const { source } = map.getLayer('building');
  map.addLayer({ id: 'lawns', type: 'fill', source, 'source-layer': 'landcover', filter: ['in', ['get', 'class'], ['literal', ['grass', 'wood']]], paint: { 'fill-color': '#c9e7bd' } }, 'building');
  map.addLayer({ id: 'parks', type: 'fill', source, 'source-layer': 'park', paint: { 'fill-color': '#c9e7bd' } }, 'lawns');
}

// The streets come from the same data the cabs drive on, so a cab can never
// be somewhere the map shows no street.
function drawStreets(roads) {
  const line = (path) => path.map((n) => [nodes[n].lon, nodes[n].lat]);
  map.addSource('streets', { type: 'geojson', tolerance: 0.1, data: { type: 'FeatureCollection', features: Object.entries(roads).map(([kind, paths]) => (
    { type: 'Feature', properties: { kind }, geometry: { type: 'MultiLineString', coordinates: paths.map(line) } })) } });
  const W = { minor: [2.5, 10, 32], major: [4, 15, 46], twoway: [4.5, 19, 58] };
  for (const [part, color, more] of [['edge', EDGE, 2.5], ['fill', ROAD, 0]]) {
    for (const kind of ['minor', 'major', 'twoway']) {
      map.addLayer({ id: `street-${kind}-${part}`, type: 'line', source: 'streets', filter: ['==', ['get', 'kind'], kind],
        layout: { 'line-cap': 'round', 'line-join': 'round' }, paint: { 'line-color': color, 'line-width': roadWidth(...W[kind], more) } }, 'highway_name_other');
    }
  }
}

async function start() {
  paintCity();
  const g = await (await fetch('streets.json')).json();
  setStreets(g);
  drawStreets(g.roads);
  map.addSource('lines', { type: 'geojson', data: { type: 'FeatureCollection', features: [] } });
  for (const [id, color, you, other] of [['lines-edge', '#ffffff', 10, 5], ['lines', null, 6, 2.5]]) {
    map.addLayer({ id, type: 'line', source: 'lines', layout: { 'line-cap': 'round', 'line-join': 'round' }, paint: {
      'line-color': color || ['case', ['get', 'you'], '#17191f', ['has', 'plan'], '#e58a80', '#8fb0f0'], 'line-width': ['case', ['get', 'you'], you, ['has', 'plan'], other + 2, other] } });
  }
  for (let i = 0; i < CABS; i++) addCab();
  map.addLayer(carLayer(CABS, () => [...cabs.values()].map((c) => ({ ...c.draw, angle: c.angle, tone: tone(c) }))));
  await Promise.all([...cabs.values()].map(ping));
  for (const c of cabs.values()) setTimeout(() => setInterval(() => { if (!c.off && !document.hidden) ping(c); }, PING_MS), Math.random() * PING_MS);
  setInterval(() => { if (!document.hidden && !rush && !holding() && riders.size < 40) cityRider(); }, CITY_RIDER_MS);
  // A page in the background stands still, so its cabs are not on offer.
  document.addEventListener('visibilitychange', () => { for (const c of cabs.values()) ping(c); });
  // Cabs of a closed page would stay matchable for 30 s and crowd out real ones.
  window.addEventListener('pagehide', () => {
    for (const c of cabs.values()) navigator.sendBeacon(`api/v1/drivers/${c.id}/location`, JSON.stringify({ lat: c.lat, lon: c.lon, available: false }));
  });
  window.addEventListener('pageshow', (e) => { if (e.persisted) location.reload(); });
  map.on('click', (e) => choose({ lat: e.lngLat.lat, lon: e.lngLat.lng }));
  for (const b of document.querySelectorAll('#places button')) b.onclick = () => { const [lat, lon] = b.dataset.p.split(',').map(Number); choose({ lat, lon }, b.firstChild.textContent); };
  if (innerWidth <= 760) $('why').open = false;
  $('cancel').onclick = () => cancelMine();
  $('reject').onclick = rejectMine;
  $('again').onclick = () => cancelMine();
  $('rush').onclick = () => { if (rush) { $('scene').hidden = true; endRush('Simulate rush hour'); } else rushHour(); };
  log(`${CABS} cabs on duty`);
  startGuide();
  last = performance.now();
  requestAnimationFrame(frame);
}
map.once('load', start);
