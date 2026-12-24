// How the simulated cabs drive: along the street graph, all at city speed,
// keeping their distance and taking turns where their ways cross.
// A cab is drawn 36 m long so it can be seen, and it needs that much room.
const LEN = 36, WID = 15, GAP = 3, LANE = 8.6;
const SPEED = 27, SPEED_UP = 22, BRAKE = 45;   // m/s, m/s²: about 5x a real cab in Midtown
const STEP = 6, AHEAD = 11;                    // looks 11 steps of 6 m ahead
const KX = 84200, KY = 111200;                 // metres per degree at this latitude

const metres = (a, b) => Math.hypot((a.lat - b.lat) * KY, (a.lon - b.lon) * KX);
const pick = (a) => a[Math.floor(Math.random() * a.length)];

let nodes, next, keepRight;
function setStreets(g) {
  nodes = g.nodes.map(([lat, lon]) => ({ lat, lon, x: lon * KX, y: lat * KY }));
  next = g.next;
  // How far right of the street's line a cab drives: half a cab where the street
  // is two-way, and a bit where the opposite carriageway is too close to pass.
  keepRight = new Map();
  const cells = new Map(), cell = (x, y) => `${Math.floor(x / 40)},${Math.floor(y / 40)}`, edges = [];
  next.forEach((to, a) => to.forEach((b) => {
    const e = { a, b, h: heading(a, b), x: (nodes[a].x + nodes[b].x) / 2, y: (nodes[a].y + nodes[b].y) / 2 };
    edges.push(e);
    const k = cell(e.x, e.y);
    if (!cells.has(k)) cells.set(k, []);
    cells.get(k).push(e);
  }));
  for (const e of edges) {
    let side = 0;
    if (next[e.b].includes(e.a)) side = LANE;
    else {
      for (let i = -1; i < 2; i++) for (let j = -1; j < 2; j++) for (const o of cells.get(cell(e.x + i * 40, e.y + j * 40)) || []) {
        if (between(e.h, o.h) < 2.7) continue;
        const dx = o.x - e.x, dy = o.y - e.y, left = dy * Math.cos(e.h) - dx * Math.sin(e.h);
        if (left > 0 && left < 2 * LANE) side = Math.max(side, LANE - left / 2);
      }
    }
    keepRight.set(e.a * 1e5 + e.b, side);
  }
}
const nearestNode = (p) => {
  let best = 0, d = Infinity;
  nodes.forEach((n, i) => { const m = metres(n, p); if (m < d) { d = m; best = i; } });
  return best;
};
const heading = (a, b) => Math.atan2(nodes[b].y - nodes[a].y, nodes[b].x - nodes[a].x);
const between = (a, b) => Math.abs(Math.atan2(Math.sin(a - b), Math.cos(a - b)));
const lane = (a, b) => keepRight.get(a * 1e5 + b) || 0;

// Shortest way (Dijkstra with a binary heap, a few ms). The cab arrives at
// `from` out of `behind`, so it does not start with a U-turn if it can help it.
function route(behind, from, to) {
  const dist = new Float64Array(nodes.length).fill(Infinity), prev = new Int32Array(nodes.length).fill(-1);
  const heap = [[0, from]];
  dist[from] = 0;
  while (heap.length) {
    const [d, u] = heap[0], last = heap.pop();
    if (heap.length) {
      heap[0] = last;
      for (let i = 0; ;) {
        let c = 2 * i + 1;
        if (c >= heap.length) break;
        if (c + 1 < heap.length && heap[c + 1][0] < heap[c][0]) c++;
        if (heap[i][0] <= heap[c][0]) break;
        [heap[i], heap[c]] = [heap[c], heap[i]]; i = c;
      }
    }
    if (u === to) break;
    if (d > dist[u]) continue;
    for (const v of next[u]) {
      if (u === from && v === behind && next[u].length > 1) continue;
      const nd = d + metres(nodes[u], nodes[v]);
      if (nd >= dist[v]) continue;
      dist[v] = nd; prev[v] = u;
      heap.push([nd, v]);
      for (let i = heap.length - 1; i > 0;) {
        const p = (i - 1) >> 1;
        if (heap[p][0] <= heap[i][0]) break;
        [heap[i], heap[p]] = [heap[p], heap[i]]; i = p;
      }
    }
  }
  const path = [];
  for (let n = to; n !== -1; n = prev[n]) path.unshift(n);
  return path;
}

// Where a cruising cab goes after `at`: mostly straight on, sometimes a turn,
// back where it came from only in a dead end.
function onward(from, at) {
  const on = next[at].filter((n) => n !== from);
  if (!on.length) return pick(next[at]);
  const h = heading(from, at);
  on.sort((a, b) => between(h, heading(at, a)) - between(h, heading(at, b)));
  return Math.random() < 0.8 ? on[0] : pick(on);
}

// c.roam is the way a cab cruises next, or how it goes on after its job.
function roam(c) {
  const way = [c.node, c.to, ...(c.path || []), ...c.roam];
  while (c.roam.length < 8) {
    way.push(onward(way[way.length - 2], way[way.length - 1]));
    c.roam.push(way[way.length - 1]);
  }
  return c.roam;
}
const upcoming = (c) => c.path || roam(c);

// ---- positions
function spawn(c, node) {
  Object.assign(c, { node, to: pick(next[node]), t: 0, roam: [], trail: [], back: 0, rest: 0, path: null, done: null, v: 0, side: 0, rear: null, stuck: 0, pause: 0, pace: 0.92 + Math.random() * 0.16 });
  place(c, 100);
}

// The front axle is on the street graph and the rear is towed behind it, which
// gives round corners. On two-way streets the cab keeps to its right half.
// `moved` is how far the cab came since the last call.
function tow(c, moved) {
  const a = nodes[c.node], b = nodes[c.to], base = LEN * 0.32;
  c.fx = a.x + (b.x - a.x) * c.t; c.fy = a.y + (b.y - a.y) * c.t;
  if (!c.rear) { const h = heading(c.node, c.to); c.rear = { x: c.fx - Math.cos(h), y: c.fy - Math.sin(h) }; }
  c.angle = Math.atan2(c.fy - c.rear.y, c.fx - c.rear.x);
  c.rear = { x: c.fx - Math.cos(c.angle) * base, y: c.fy - Math.sin(c.angle) * base };
  c.side += (lane(c.node, c.to) - c.side) * (1 - Math.exp(-moved / 9));
  c.x = (c.fx + c.rear.x) / 2 + Math.sin(c.angle) * c.side;
  c.y = (c.fy + c.rear.y) / 2 - Math.cos(c.angle) * c.side;
}

function place(c, moved) {
  tow(c, moved);
  c.lat = c.fy / KY; c.lon = c.fx / KX;
  c.draw = { lat: c.y / KY, lon: c.x / KX };
}

// Where the cab is now and where it will be every STEP metres, driving the
// same way drive() does.
function foresee(c) {
  const out = [{ x: c.x, y: c.y, h: c.angle }], plan = [...(c.path || []), ...roam(c)];
  const g = { node: c.node, to: c.to, t: c.t, rear: c.rear, side: c.side };
  let i = 0;
  for (let k = 1; k <= AHEAD * 2; k++) {
    let left = STEP / 2;
    for (;;) {
      const len = metres(nodes[g.node], nodes[g.to]) || 0.01, rest = len * (1 - g.t);
      if (left < rest || i >= plan.length) { g.t = Math.min(1, g.t + left / len); break; }
      left -= rest; g.node = g.to; g.to = plan[i++]; g.t = 0;
    }
    tow(g, STEP / 2);
    if (k % 2 === 0) out.push({ x: g.x, y: g.y, h: g.angle });
  }
  return out;
}

// Do two cabs at these places touch? (separating axes, with `room` to spare)
function touch(p, q, room = 0) {
  const dx = q.x - p.x, dy = q.y - p.y;
  if (dx * dx + dy * dy > (LEN + WID + room) ** 2) return false;
  const c = Math.abs(Math.cos(p.h - q.h)), s = Math.abs(Math.sin(p.h - q.h)), l = LEN / 2, w = WID / 2;
  for (const h of [p.h, q.h]) {
    const along = Math.abs(dx * Math.cos(h) + dy * Math.sin(h)), across = Math.abs(dy * Math.cos(h) - dx * Math.sin(h));
    if (along > l + l * c + w * s + room || across > w + w * c + l * s + room * 0.15) return false;
  }
  return true;
}
const roomAt = (x, y, others) => others.every((o) => Math.hypot(o.x - x, o.y - y) > LEN * 1.6);

// ---- one tick for all cabs on the street
const turns = new Map(); // pair of cabs whose ways cross -> which one goes first

function driveAll(cabs, dt) {
  for (const c of cabs) { c.ahead = foresee(c); c.free = AHEAD * STEP; }
  const stop = (c, k) => { c.free = Math.min(c.free, (k - 1) * STEP); };
  const blocked = (a, b, room) => { for (let k = 1; k < a.ahead.length; k++) if (touch(a.ahead[k], b.ahead[0], room)) return k; return 0; };
  for (let i = 0; i < cabs.length; i++) {
    for (let j = i + 1; j < cabs.length; j++) {
      const c = cabs[i], o = cabs[j], key = `${c.id} ${o.id}`;
      if (Math.hypot(o.x - c.x, o.y - c.y) > AHEAD * STEP * 2 + LEN) { turns.delete(key); continue; }
      let a = blocked(c, o, GAP), b = blocked(o, c, GAP);
      if (a && b) { a = blocked(c, o, -1); b = blocked(o, c, -1); } // tight, but maybe one of them fits
      if (a) stop(c, a);
      if (b) stop(o, b);
      if (a && b && c.stuck > 1 && o.stuck > 1 && !c.back && !o.back) {
        // nose to nose: one of them backs up a little and lets the other through
        const gives = [o, c].find((x) => makeRoom(x, cabs));
        if (gives) { turns.set(key, { first: gives === c ? o.id : c.id, age: 0 }); continue; }
      }
      if (a || b) { if (!(a && b)) turns.set(key, { first: a ? o.id : c.id, age: 0 }); continue; }
      // ways cross further on: the one closer to the crossing goes first, and
      // that stays decided until they are clear of each other
      let best = null;
      for (let k = 1; k < c.ahead.length; k++) {
        for (let m = 1; m < o.ahead.length && (!best || k + m < best[0] + best[1]); m++) if (touch(c.ahead[k], o.ahead[m], GAP)) best = [k, m];
      }
      if (!best) { turns.delete(key); continue; }
      if (!turns.has(key)) turns.set(key, { first: best[0] <= best[1] ? c.id : o.id, age: 0 });
      const turn = turns.get(key);
      turn.age += dt;
      if (turn.age > 3 && (turn.first === c.id ? c : o).stuck > 2) { turn.first = turn.first === c.id ? o.id : c.id; turn.age = 0; } // it cannot use its turn
      const first = turn.first === c.id ? c : o, then = first === c ? o : c;
      const k = then.ahead.findIndex((p, n) => n && first.ahead.some((q, m) => m && touch(p, q, GAP)));
      stop(then, k);
    }
  }
  for (const c of cabs) drive(c, dt);
}

// Has a cab back up, and the queue behind it too if that is in the way.
function makeRoom(c, cabs, depth = 0) {
  if (!c.trail.length || c.pause || c.rest > 0 || depth > 4) return false;
  const p = { x: c.x - Math.cos(c.angle) * 13, y: c.y - Math.sin(c.angle) * 13, h: c.angle };
  const behind = cabs.filter((o) => o !== c && !o.back && touch(p, o.ahead[0], 0) && !touch(c.ahead[0], o.ahead[0], 0));
  if (!behind.every((o) => makeRoom(o, cabs, depth + 1))) return false;
  c.back = 13; c.rest = 4;
  return true;
}

function backUp(c, dt) {
  const step = Math.min(c.back, 9 * dt), len = metres(nodes[c.node], nodes[c.to]) || 0.01;
  c.back = c.back - step < 0.01 ? 0 : c.back - step;
  c.t -= step / len;
  if (c.t < 0) {
    if (!c.trail.length) { c.t = 0; c.back = 0; }
    else {
      const over = -c.t * len;
      upcoming(c).unshift(c.to);
      c.to = c.node; c.node = c.trail.pop();
      c.t = Math.max(0, 1 - over / (metres(nodes[c.node], nodes[c.to]) || 0.01));
    }
  }
  c.v = 0; c.stuck = 0;
  place(c, step);
}

// Moves one cab. On a job it follows its path and calls done() at the end;
// otherwise it cruises. It slows down for corners and for others.
function drive(c, dt) {
  c.rest = Math.max(0, c.rest - dt);
  if (c.pause > 0) { c.pause = Math.max(0, c.pause - dt); c.v = 0; return; }
  if (c.back) { backUp(c, dt); return; }
  const plan = upcoming(c), gap = metres(nodes[c.node], nodes[c.to]) * (1 - c.t);
  let want = SPEED * c.pace, from = c.node, at = c.to, m = gap;
  for (let i = 0; i < plan.length && m < 30; i++) {
    const bend = between(heading(from, at), heading(at, plan[i]));
    if (bend > 0.5) { want = Math.min(want, 11 + m * 0.6); break; }
    m += metres(nodes[at], nodes[plan[i]]); from = at; at = plan[i];
  }
  want = Math.min(want, Math.sqrt(2 * BRAKE * 0.6 * Math.max(0, c.free)));
  c.v += Math.max(-BRAKE * dt, Math.min(SPEED_UP * dt, want - c.v));
  const moved = Math.min(c.v * dt, c.free);
  let left = moved;
  c.stuck = c.v < 1 ? c.stuck + dt : 0;
  if (c.stuck > 6) otherWay(c);
  while (left > 0) {
    const len = metres(nodes[c.node], nodes[c.to]) || 0.01, rest = len * (1 - c.t);
    if (left < rest) { c.t += left / len; break; }
    left -= rest;
    const came = c.node;
    c.trail.push(came);
    if (c.trail.length > 4) c.trail.shift();
    c.node = c.to; c.t = 0;
    if (c.path && !c.path.length) {
      const done = c.done;
      c.path = c.done = null;
      c.to = roam(c).shift();
      done();
      break;
    }
    c.to = upcoming(c).shift();
  }
  place(c, moved);
}

// Blocked for a while: go round by another street.
function otherWay(c) {
  c.stuck = 2;
  const ahead = upcoming(c)[0], other = next[c.to].filter((n) => n !== ahead && n !== c.node);
  if (!other.length) return;
  const via = pick(other);
  if (c.path && c.path.length) c.path = [via, ...route(c.to, via, c.path[c.path.length - 1]).slice(1)];
  else if (!c.path) c.roam = [via];
}

// Sends a cab to a node along the streets; resolves when it is there.
function send(c, target) {
  c.path = route(c.node, c.to, target).slice(1);
  c.roam = [];
  roam(c);
  return new Promise((r) => { c.done = r; });
}
const stopCab = (c) => { c.path = c.done = null; c.roam = []; };
