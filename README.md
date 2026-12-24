# dispatch-eta

A ride-hailing dispatch backend: a **Go matching service** assigns each ride
request to the available driver with the lowest predicted pickup time, using
an **ETA model served from Python/FastAPI**. When the model is slow or down,
matching keeps working on a haversine heuristic, and every fallback is logged
and counted.

Every number below comes from a real run on one laptop, recorded in
[`services/eta/model/metrics.json`](services/eta/model/metrics.json) and
[`loadtest/results/`](loadtest/results/).

![Grafana dashboard during a load test](docs/grafana.jpg)

*The provisioned Grafana dashboard during a 100 rides/s run. Its p95 comes
from Prometheus histogram buckets (10 ms, 25 ms, …) and is interpolated
inside a bucket, so it reads higher than the k6 percentiles reported below.*

## Architecture

```mermaid
flowchart LR
    D[Driver apps] -- "POST /v1/drivers/{id}/location<br/>(lat, lon, available)" --> M
    R[Rider apps] -- "POST /v1/rides" --> M
    subgraph matching [matching service · Go]
      M[HTTP API] --> S[Matcher]
      S --> E[ETA estimator<br/>timeout + circuit breaker]
      E -. on failure .-> H[haversine heuristic]
    end
    S -- "GEOSEARCH k nearest<br/>ZREM to claim" --> RD[(Redis<br/>GEO set + last-seen ZSET)]
    M -- GEOADD / ZADD --> RD
    E -- "POST /v1/eta/batch<br/>150 ms deadline" --> ETA[ETA service · FastAPI<br/>HistGradientBoosting]
    P[Prometheus] -- scrape --> M
    P -- scrape --> ETA
    G[Grafana] --> P
```

**Ride request path**

1. `GEOSEARCH` returns up to 2k drivers within 5 km of the pickup, closest
   first. Drivers whose last ping is older than 30 s are dropped and evicted
   from the geo set, so a phone that loses signal stops being offered.
2. The k = 8 survivors go to the ETA service in **one batch call** with a
   150 ms deadline.
3. A single candidate is claimed right away and gets its ETA afterwards.
   Otherwise candidates are ranked by ETA, not by distance (a driver 300 m away across
   the river is not the closest in time).
4. The best driver is claimed with `ZREM drivers:available <id>`. Redis runs
   commands one at a time and `ZREM` returns 1 only for the caller that
   removed the member, so two riders can never get the same driver. A rider
   who loses that race takes the next driver in the ranking.

**Ride lifecycle and online evaluation**

Claiming a driver also writes the ride, in the same Lua script as the
`ZREM`: who was assigned, the predicted ETA (and p90 when the model gave
one), its source and the model version. The rest of the ride:

| Call | Effect |
|---|---|
| `POST /v1/rides/{id}/arrived` | stamps the real pickup time and returns `predicted_s`, `actual_s`, `error_s`; feeds `matching_eta_abs_error_seconds` and `matching_eta_signed_error_seconds` (by source) and `matching_eta_p90_covered_total`. A retried call returns the first outcome and is not counted twice. |
| `POST /v1/rides/{id}/complete` | frees the driver at the drop-off point |
| `POST /v1/rides/{id}/cancel` | ends the ride before the trip, also after arrival when the rider does not show up, and frees the driver |
| `POST /v1/rides/{id}/reject` with `{"driver_id"}` | the driver turns the ride down; the matcher assigns the next best driver under the same ride id |
| `GET /v1/rides/{id}` | current status, driver and ETA; this is how the rider learns about a new driver |

A ride is `assigned`, `arrived`, `completed`, `cancelled`, `searching`
(between a rejection and the next driver) or `no_driver` (nobody left to
ask). A call that does not fit the state gets a `409`.

- A driver who rejected a ride is never asked again about that ride, but can
  get other rides.
- `cancel` and `reject` can be retried. A late retry of a rejection does not
  take the ride away from the next driver, which is why it carries the driver
  id, and a late call about an old ride never frees a driver from a new one.
- If a cancellation arrives while a new driver is being searched, the ride
  stays cancelled and that driver is not claimed.
- The freed driver is offered again from its next `available` ping, because
  the position is not tracked during a ride.

Every match logs an `eta_prediction` line and every arrival an
`eta_outcome` line with the same `ride_id`, so predictions can be joined
with outcomes offline. Grafana plots online MAE, bias (late vs early) and
p90 coverage per ETA source, which is how model drift or a bad deploy would
show up after launch.

When the ETA call fails, the heuristic now uses a speed for the current NYC
hour (`FALLBACK_SPEED_BY_HOUR`, 24 values fitted at training time) instead
of one constant.

**Safe retries and busy drivers**

Three failure modes that a happy-path test never hits:

| Problem | What happens without a guard | Guard |
|---|---|---|
| A rider's app times out on `POST /v1/rides` and retries | the retry claims a second driver; the first one drives to a rider who is not waiting | optional `Idempotency-Key` header. The first request reserves `idem:{rider}:{key}` with `SET NX` (10 min TTL) and stores its response; a retry gets the same ride back with `Idempotent-Replayed: true`, a retry that arrives while the first is still running gets `409`. A `404 no_driver` or an error releases the key, so a later retry runs again. |
| A driver app keeps sending `available: true` during a trip | the driver re-enters the geo set and is offered to a second rider | the location update is a Lua script that skips `GEOADD` while `driver:{id}:ride` exists; the last-seen time is still refreshed and the ping is counted in `matching_busy_available_ignored_total` |
| The ETA service is down for a long time | after each breaker cooldown, every in-flight ride goes to the dead service and waits the full deadline until the failure window fills again | half-open breaker: after the cooldown exactly one probe call goes through while all others keep falling back; a successful probe closes the breaker, a failed one reopens it |

## Results

Hardware: one laptop (AMD Ryzen 7 7735HS, 8 cores / 16 threads, 15 GB RAM),
Docker Desktop on WSL2. k6, Redis, both services, Prometheus and Grafana all
share the same machine, so these numbers are a lower bound on what the code
can do, not a capacity plan.

### ETA model: out-of-time evaluation

Data: NYC TLC yellow taxi trips, January to March 2015, from the
[NYC Open Data copy](https://data.cityofnewyork.us/Transportation/2015-Yellow-Taxi-Trip-Data/2yzn-sicd).
2015 is the last full year published with pickup and drop-off coordinates;
later files carry only zone IDs. The portal times out on large queries, so
[`download_2015.py`](services/eta/training/download_2015.py) takes the first
1,000 trips of every hour. Trips outside NYC, shorter than 60 s or 100 m,
longer than 3 h, or faster than 100 km/h in a straight line are dropped
(about 4% of rows).

| Split | Month | Trips after filtering | Used for |
|---|---|---:|---|
| train | 2015-01 | 708,818 | fitting candidates |
| validation | 2015-02 | 647,050 | choosing hyper-parameters, calibrating p90 |
| test | 2015-03 | 716,811 | never used for any choice |

After choosing, the model is refit on January plus February and scored on
March. "Heuristic" is the matcher's own fallback: straight-line distance at
the median speed for that hour of the day.

| Test set, March 2015 | Model | Heuristic by hour |
|---|---:|---:|
| Mean absolute error | **165.9 s** | 341.6 s |
| Median absolute error | **91.1 s** | 163.0 s |
| MAPE | **20.7%** | 38.2% |
| Within 2 minutes of actual | **60.0%** | 40.1% |
| Mean absolute error, trips up to 3 km | **124.3 s** | 179.0 s |
| Trips that took no longer than the returned p90 | 91.3% | – |

**Does it rank drivers correctly?** The matcher does not need a trip time, it
needs to know which of two drivers gets there first. The test for that takes
pairs of real trips that end in the same 250 m cell in the same hour, with
durations at least 60 s apart, and asks which was faster:

| Pairs ordered correctly | v2 (coordinates) | v1 (zones) | Straight-line distance |
|---|---:|---:|---:|
| all trips (496,043 pairs) | **89.1%** | 84.0% | 84.8% |
| trips up to 3 km (284,962 pairs) | **86.0%** | 77.4% | 80.1% |

#### What v1 got wrong

The first version of this project was trained on 2024 data, which has zone
IDs only, so every point was snapped to one of 263 zone centroids. Its trip
error looked fine. Then I sent the running service what the matcher really
sends, the 8 drivers nearest to a random pickup
([`tools/probe_candidates.py`](tools/probe_candidates.py)): with 2,000
drivers those 8 sit within 224 m, usually in one or two zones, and **the best
ETA was a tie in 98% of requests**. The "ranking by ETA" was mostly ranking
by distance, and the table above shows it ordered trips worse than distance
does. Part of v1's gap is that it was trained on another year.

Moving to coordinates broke the ties and exposed a second problem. Very few
taxi trips are shorter than 500 m (2.6%) and those are odd ones: the median
100–200 m trip lasts 229 s, longer than a 300–500 m trip (188 s). The model
learnt that, gave a driver 20 m away 351 s and one 800 m away 325 s, and
passed over the nearest driver in 91% of requests, more often than a random
pick would (87.5%). Constraining the distance features to be monotone did not
fix it, because the origin coordinates change along with the distance. Legs
under 500 m are now predicted at 500 m in the same direction and scaled down
in proportion.

| Probe, 300 requests | 2,000 drivers | 200 drivers |
|---|---:|---:|
| Median distance to the 8th driver | 224 m | 738 m |
| Best ETA is a tie | 0.7% | 0.0% |
| Pick differs from the nearest driver | 12.0% | 14.7% |

The scaling below 500 m is an assumption. Taxi trips cannot validate it.

#### Choosing the model on latency as well as error

The matcher calls the model while the rider waits, and predict time grows
with the number of trees, not the number of rows:

| Trees | Max leaves | Validation MAE (Feb) | `predict()` on 8 rows, one thread |
|---:|---:|---:|---:|
| **100** | 255 | **165.0 s** | **1.2 ms** ← chosen |
| 150 | 255 | 164.2 s | 2.0 ms |
| 200 | 255 | 164.2 s | 2.8 ms |
| 300 | 127 | 164.9 s | 3.4 ms |
| 600 | 255 | 162.8 s | 7.9 ms (over the 5 ms budget) |

The rule in [`train.py`](services/eta/training/train.py): among candidates
under the budget, take the fastest one within 1% of the lowest validation
error. An earlier version of the rule failed silently. It timed `predict()`
on all threads of a busy laptop, no candidate met the budget, and it fell
back to picking the most accurate model, the 600-tree one. It now measures
one thread, as served, and stops with an error if nothing fits.

### Greedy or batched matching? A simulation

The service is greedy: each rider takes the best driver available at that
moment. The usual alternative collects riders for a few seconds and solves one
assignment problem.
[`tools/simulate_dispatch.py`](tools/simulate_dispatch.py) compares them on
March 2015 weekday trips, 4,000 riders per hour, 18:00 to 19:00, with the ETA
model making the decisions and its own March errors added to the realised
pickup times. Every rule sees the same riders, drivers and errors. Values are
means over 8 draws; the ± is a 95% interval on the paired difference from
greedy.

| Fleet | Rule | Mean wait to pickup | Change in wait | Driver time to pickup | Riders who cancel |
|---|---|---:|---:|---:|---:|
| scarce (1,200) | greedy, 5 km (today) | 1,037 s | | 871 s | 28.0% |
| | greedy, 2 km | 735 s | −302 ± 26 s | 553 s | 20.7% |
| | batch 5 s | 402 s | −635 ± 41 s | 315 s | 7.1% |
| | **batch 30 s** | **366 s** | **−671 ± 38 s** | 277 s | **6.3%** |
| balanced (1,500) | greedy, 5 km (today) | 314 s | | 310 s | 2.7% |
| | greedy, 2 km | 318 s | +4 ± 12 s | 309 s | 3.4% |
| | batch 5 s | 292 s | −22 ± 9 s | 286 s | 2.7% |
| | **batch 30 s** | **266 s** | **−49 ± 27 s** | 247 s | 2.7% |
| ample (2,200) | greedy, 5 km (today) | 131 s | | 126 s | 2.6% |
| | greedy, 2 km | 121 s | −9 ± 2 s | 117 s | 3.3% |
| | batch 5 s | 129 s | −1 ± 2 s | 123 s | 2.6% |
| | batch 30 s | 139 s | +9 ± 2 s | 121 s | 2.6% |

Wait counts riders who were picked up, and riders who cancel after 5 minutes
are in the last column. All rules, including greedy with a 30 s window, are in
[`docs/simulation.json`](docs/simulation.json).

- **With enough drivers, batching buys nothing.** A 5 s window is within noise
  of greedy, and a 30 s window makes riders wait longer than it saves.
- **When drivers are scarce, greedy collapses.** A freed driver goes to the
  rider first in line even if that rider is far away, the long pickup keeps
  the driver off the road, and the shortage gets worse. Batching gives the
  driver to a nearby rider. Most of the gain comes with a window of only 5 s.
- **Shrinking the greedy radius to 2 km** is a config change and recovers
  about half of the wait gain under scarcity, but costs 0.7 points more
  cancellations when supply is fine.

So the next version of the matcher should batch only when riders outnumber
nearby drivers. That is not built yet.

What the simulation leaves out: drivers never reposition, reject or go
offline, riders have one fixed patience, waiting riders are served in arrival
order under greedy (the real service serves whoever retries first), and the
three fleet sizes were picked to show the three regimes, not taken from data.

### Load tests (k6)

[`loadtest/dispatch.js`](loadtest/dispatch.js) runs two open-model scenarios
at a fixed arrival rate, so a slow server cannot hide by slowing the load
down:

- **pings**: random drivers report a location in Midtown or Lower Manhattan;
- **rides**: random pickups in the same area. Each matched ride is completed
  at once at a random drop-off (`POST /v1/rides/{id}/complete`), which frees
  the driver and keeps supply constant, so the test measures the matcher and
  not supply running out.

Each run lasts 2 minutes. Latency is client-side, measured by k6.

| Scenario | Rides/s | Pings/s | Ride p50 | Ride p95 | Ride p99 | Ping p95 | ETA from model | HTTP errors |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| [baseline](loadtest/results/baseline.json) | 100 | 300 | **9.6 ms** | **13.3 ms** | 16.5 ms | 2.2 ms | 100% | 0 |
| [2× load](loadtest/results/ride-200rps.json) | 200 | 400 | 11.5 ms | 24.3 ms | 120.8 ms | 3.3 ms | 92.8% | 0 |
| [3× load](loadtest/results/ride-300rps.json) | 300 | 600 | 3.6 ms | 156.2 ms | 178.5 ms | 7.7 ms | 9.4% | 0 |
| [ETA service stopped](loadtest/results/eta-down.json) | 100 | 300 | 2.7 ms | **3.7 ms** | 4.7 ms | 2.1 ms | 0% | 0 |

How to read these rows:

- **At 100 rides/s** the model ranks every ride.
- **200 rides/s is close to the limit** of 4 uvicorn workers on this laptop:
  the median barely moves, but latency spikes open the breaker now and then
  and 7% of rides use the heuristic.
- **At 300 rides/s the ETA tier saturates.** The matcher stays up: 91% of
  rides fall back to the heuristic, nothing fails, and ping p95 stays under
  8 ms. p50 drops because a fallback skips the network call; p95 sits at the
  150 ms deadline. k6 could not start 105 of the ~36,000 scheduled rides on
  time (`dropped_iterations`), so the offered load was slightly below 300/s.
- **With the ETA container stopped** every ride is still matched and almost
  none waits for the deadline. When the half-open breaker was added, it cut
  the rides that waited the full 150 ms from 1,115 of 12,000 to 81, and p95
  from 152.9 ms to 4.1 ms.

#### Rush hour with a fleet that can run out

The runs above keep supply constant on purpose.
[`loadtest/realistic.js`](loadtest/realistic.js) does the opposite: 70% of
pickups are around Penn Station, demand jumps from 30 to 100 riders/s for
45 s, every driver pings every 5 s, and a matched driver stays busy for the
pickup plus the trip (played 120 times faster than real time). A rider who
gets "no driver" retries up to 4 times with the same `Idempotency-Key`, then
gives up.

| During the 45 s spike (~4,460 riders) | 1,200 drivers | 400 drivers | 400 drivers, before the fix below |
|---|---:|---:|---:|
| Matched at the first try | 100% | 16.7% | 16.7% |
| Matched after retries | 100% | 46.0% | 45.6% |
| ETA from the model | 100% | **78.7%** | **29.5%** |
| Ride call p50 / p95 | 10.3 / 16.3 ms | 1.8 / **40.8 ms** | 1.8 / **153.3 ms** |
| Median predicted ETA | 316 s | 522 s | 535 s |
| HTTP errors | 0 | 0 | 0 |

Results: [ample](loadtest/results/rush-ample.json),
[scarce](loadtest/results/rush.json),
[scarce, before the fix](loadtest/results/rush-before-fix.json).

- **With 1,200 drivers the spike is invisible** in latency and match rate.
- **With 400 drivers the fleet runs out**, and no code in the matcher changes
  that: about half of the riders in the spike give up. After it, 97% are
  matched again. p50 is low because "no driver" is a fast answer.
- **The shortage also took down the model tier**, which the constant-supply
  test could not show. ETA calls slowed from 3 to 80 ms although the service
  handled fewer of them than in the 1,200-driver run. Each freed driver was
  seen by many waiting riders at once, all of them asked the model to rank
  that single driver, and all but one then lost the claim. The slower the
  model got, the more riders saw the same driver before it was taken.
- **The fix:** with one candidate there is nothing to rank, so the matcher now
  claims first and asks for the ETA afterwards, for the winner only. The model
  answered 79% of spike matches instead of 30% (81% in a repeat run). It does
  not create drivers, so the match rate is the same.

Limits of this test: trips are random within the box, a freed driver's next
ping reports that driver's own random walk rather than the drop-off, and only
the time inside a ride is sped up, not retries.

**What the first load test found.** The [first 100 rides/s run](loadtest/results/first-run.md) had p95 37 ms
and **35% fallbacks**, of which only 151 were real timeouts. The other 4,046
came from the circuit breaker, which opened after 5 consecutive failures and
stayed open for 5 s. At 100 rps many calls are in flight at once, so a single
150 ms latency spike produced 5 simultaneous timeouts and blocked the model
for 5 seconds. Three changes fixed it:

1. the breaker now opens on a failure ratio (≥ 50% of the last 20 calls) with
   a 2 s cooldown;
2. the ETA service gets a NumPy array instead of a DataFrame (2.6 → 1.5 ms
   per predict, since column order is already checked when the model loads)
   and runs 4 workers instead of 2;
3. the ETA `/metrics` endpoint now uses Prometheus multiprocess mode. Before
   that, each scrape reported only the worker that happened to answer, about
   half the real traffic.

## Design decisions

| Decision | Why | Trade-off |
|---|---|---|
| Redis GEO set (sorted set on a 52-bit geohash) | `GEOSEARCH … COUNT k` is one round trip, and `ZREM` gives an atomic claim for free | One Redis node holds the whole fleet; a city-scale deployment would shard by region |
| Last-seen ZSET next to the GEO set | Members of a geo set never expire; staleness is checked at read time and stale drivers are evicted lazily | A stale driver can be returned by `GEOSEARCH` once, which is why the search over-fetches 2k |
| One batch ETA call per ride | 8 candidates cost one HTTP round trip and one `predict()` | A slow batch delays every candidate together |
| Circuit breaker on failure ratio with a half-open probe | A ratio over the last 20 calls ignores sparse failures; one probe after the cooldown tests recovery without sending every in-flight ride to a dead service | Recovery is detected at most one cooldown (2 s) late |
| Timeout + heuristic fallback, never an error | A rider should get a driver even when the ML tier is down; a rough ETA is better than no match | The fallback ranks by straight-line distance, which is wrong across rivers and highways |
| Fallback reason as a metric label and a JSON log line | `timeout`, `http_5xx`, `http_4xx`, `connection_error`, `bad_response` and `circuit_open` need different fixes | Label set is closed, so cardinality stays bounded |
| Greedy matching per request | Stateless, answers in ~10 ms, and as good as batching when supply is ample | Much worse than batching when drivers are scarce; see the simulation |
| Rank by ETA, claim in rank order | The nearest driver is often not the fastest; walking down the list handles lost races without an error | Under heavy contention a rider can lose all k candidates and get a 404 while drivers further away are still free (the concurrency test shows it) |
| Train on 2015 coordinates instead of 2024 zones | Zone-level features cannot separate drivers a few hundred metres apart, which is the only question the matcher asks | Traffic has changed since 2015, so absolute ETAs are dated; the ranking matters more here |
| Same `build_features` for training and serving | Removes a whole class of train/serve skew bugs | Training pays for a small amount of per-row work it could vectorise further |
| Go standard library router (`net/http` patterns) | Go 1.22+ routes `POST /v1/drivers/{id}/location` natively, so there is no framework dependency | No middleware ecosystem; latency instrumentation is 20 lines written by hand |

## Limitations

- **The model predicts taxi trip time, not driver-to-pickup time.** A driver
  heading to a pickup is not a metered trip, but it is the closest public
  proxy. A production system would train on its own pickup legs.
- **Old traffic, short legs.** The model reflects early 2015, and ETAs under
  500 m are scaled rather than learnt. Requests more than 5 km from any NYC
  taxi zone get a 422 (the matcher then falls back).
- **Sampled hours.** Training trips come from the first minutes of each hour.
- **One Redis, no persistence.** Rides and idempotency keys live in Redis
  with a TTL (3 h and 10 min) and Redis runs without persistence, so a Redis
  restart loses rides in progress. A production system would write rides to
  a database and keep Redis for the hot geo index.
- **Abandoned rides hold their driver.** A ride that is never completed or
  cancelled, for example because the driver's phone dies, blocks the driver
  until the 3 h TTL runs out. Nothing detects this earlier.
- **No push messages.** Apps have to poll `GET /v1/rides/{id}`. Replaying an
  `Idempotency-Key` returns the first response, which may name a driver who
  rejected the ride since, and a rider who got `no_driver` or cancelled needs
  a new key.
- **Rejections are not learnt from.** The ranking ignores how often a driver
  says no, and there is no penalty for it.
- **Idempotency is opt-in and per rider.** Clients that do not send
  `Idempotency-Key` can still double-book on a retry.
- **Single-machine load test.** The load generator shares the CPU with the
  services. The 200 to 300 rides/s saturation point belongs to this laptop and
  4 Python workers, not to the design.
- **No auth, rate limiting or TLS.** Out of scope for this project.

## Running it

Requires Docker with Compose v2.

```bash
docker compose up -d --build --wait
```

If port 8000 is taken, set `ETA_PORT`, e.g. `ETA_PORT=8001 docker compose up -d`.

| URL | What |
|---|---|
| http://localhost:8080 | matching API (`/v1/rides`, `/v1/drivers/{id}/location`, `/metrics`) |
| http://localhost:8000/docs | ETA service OpenAPI |
| http://localhost:3000 | Grafana, opens on the dispatch dashboard (anonymous view) |
| http://localhost:9090 | Prometheus |

```bash
# a driver comes online, a rider requests a ride
curl -X POST localhost:8080/v1/drivers/d1/location -H 'Content-Type: application/json' \
  -d '{"lat": 40.7590, "lon": -73.9845}'
curl -X POST localhost:8080/v1/rides -H 'Content-Type: application/json' \
  -d '{"rider_id": "u1", "pickup": {"lat": 40.7580, "lon": -73.9855}}'
# {"ride_id":"…","driver_id":"d1","eta_seconds":…,"eta_source":"model",…}

# load tests (results are written to loadtest/results/<TAG>.json)
docker compose run --rm k6 run dispatch.js
docker compose run --rm -e TAG=ride-200rps -e RIDE_RPS=200 -e PING_RPS=400 -e DRIVERS=4000 k6 run dispatch.js
docker compose run --rm k6 run realistic.js
docker compose run --rm -e TAG=rush-ample -e DRIVERS=1200 k6 run realistic.js
docker compose stop eta && docker compose run --no-deps --rm -e TAG=eta-down k6 run dispatch.js
```

Run `redis-cli FLUSHALL` between load tests so that each one starts with only
its own drivers.

### Tests

```bash
# Go: unit tests, plus Redis integration and end-to-end tests when REDIS_ADDR is set
cd services/matching && REDIS_ADDR=localhost:6379 go test -race ./...
# Python: feature unit tests and API tests against the real model artifact
cd services/eta && pip install -r requirements-dev.txt && pytest
```

| Suite | What it proves |
|---|---|
| `internal/eta` | each failure mode maps to the right fallback reason; the timeout bounds latency; the caller's deadline wins; the breaker opens on a failure ratio, ignores sparse failures and closes after cooldown |
| `internal/matching` | ranks by ETA rather than distance; falls through to the next driver when the best one was claimed first; a single candidate is claimed before the model is asked, and the loser spends no model call |
| `internal/store` (real Redis) | radius and ordering; offline drivers excluded; stale drivers skipped and evicted; 32 concurrent claims on one driver produce exactly one winner |
| `integration` (real Redis, stub ETA) | full HTTP path; model ranking vs heuristic ranking; slow and down ETA; 60 concurrent riders on 20 drivers never share a driver; cancel and reject, their retries, and a cancel racing a rejection never leave a driver blocked |
| `services/eta/tests` | features; monotone ETAs, down to a driver 20 m away; the model selection rule; greedy and batch assignment in the simulation; rush hour slower than 4 am; timezone handling; 422 out of coverage; input validation; metrics exposed |

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs gofmt, vet
and the Go tests with `-race` against a Redis service container, then pytest,
then builds the compose stack and checks a real ride on both the model path
and the fallback path (with the ETA container stopped).

### Retraining

```bash
cd services/eta
pip install -r training/requirements.txt
python training/download_2015.py ../../data/raw/nyc2015 2015-01 2015-02 2015-03  # slow, resumable
python training/train.py --data ../../data/raw/nyc2015 --out model
```

Training takes about 3 minutes on the laptop above and rewrites
`model/eta_model.joblib` and `model/metrics.json`. Copy
`heuristic_speed_kmh` and `heuristic_speed_kmh_by_hour` into
`docker-compose.yml` if they change. `model/zone_centroids.csv` (used only to
check that a point is in NYC) comes from `training/build_zones.py`, and
`training/compare_v1.py` reproduces the v1 comparison.

## Layout

```
services/matching/   Go: cmd/matching, internal/{api,matching,eta,store,geo,metrics}, integration/
services/eta/        FastAPI app/, training/, model/ (artifact + metrics), tests/
deploy/              Prometheus scrape config, Grafana datasource + dashboard
loadtest/            k6 scripts and recorded results
tools/               candidate probe and dispatch simulation
```
