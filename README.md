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
3. Candidates are ranked by ETA, not by distance (a driver 300 m away across
   the river is not the closest in time).
4. The best driver is claimed with `ZREM drivers:available <id>`. Redis runs
   commands one at a time and `ZREM` returns 1 only for the caller that
   removed the member, so two riders can never get the same driver. A rider
   who loses that race takes the next driver in the ranking.

**Ride lifecycle and online evaluation**

Claiming a driver also writes the ride, in the same Lua script as the
`ZREM`: who was assigned, the predicted ETA (and p90 when the model gave
one), its source and the model version. Two more calls close the loop:

| Call | Effect |
|---|---|
| `POST /v1/rides/{id}/arrived` | stamps the real pickup time and returns `predicted_s`, `actual_s`, `error_s`; feeds `matching_eta_abs_error_seconds` and `matching_eta_signed_error_seconds` (by source) and `matching_eta_p90_covered_total`. A retried call returns the first outcome and is not counted twice. |
| `POST /v1/rides/{id}/complete` | frees the driver at the drop-off point |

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
| A driver app keeps sending `available: true` during a trip | the driver re-enters the geo set and is offered to a second rider | the location update is a Lua script that skips `GEOADD` while `driver:{id}:ride` exists; the position is still refreshed and the ping is counted in `matching_busy_available_ignored_total` |
| The ETA service is down for a long time | after each breaker cooldown, every in-flight ride goes to the dead service and waits the full deadline until the failure window fills again | half-open breaker: after the cooldown exactly one probe call goes through while all others keep falling back; a successful probe closes the breaker, a failed one reopens it |

## Results

Hardware: one laptop (AMD Ryzen 7 7735HS, 8 cores / 16 threads, 15 GB RAM),
Docker Desktop on WSL2. k6, Redis, both services, Prometheus and Grafana all
share the same machine, so these numbers are a lower bound on what the code
can do, not a capacity plan.

### ETA model: out-of-time evaluation

Data: [NYC TLC yellow taxi trip records](https://www.nyc.gov/site/tlc/about/tlc-trip-record-data.page),
January to March 2024. Trips shorter than 60 s, longer than 3 h, or faster
than 100 km/h in a straight line are dropped (about 2% of rows).

| Split | Months | Trips after filtering | Used for |
|---|---|---:|---|
| train | 2024-01 | 2,898,770 | fitting candidates |
| validation | 2024-02 | 2,945,226 | choosing hyper-parameters |
| test | 2024-03 | 3,507,352 | reported once, never used for any choice |

After choosing, the model is refit on January plus February and scored on
March. The baseline is the matcher's own fallback: haversine distance at a
constant 12.71 km/h, the median straight-line speed of cross-zone training
trips.

| Test set, March 2024 (n = 3,507,352) | Model | Heuristic fallback |
|---|---:|---:|
| Mean absolute error | **213.6 s** | 453.0 s |
| Median absolute error | **138.8 s** | 230.2 s |
| 90th percentile absolute error | **453.3 s** | 1,046.3 s |
| MAPE | **26.9%** | 45.6% |
| Within 2 minutes of actual | **44.4%** | 29.0% |

The model halves the mean error of the heuristic (−53%). Excluding same-zone
trips, where the heuristic sees a distance of zero, gives nearly the same
numbers (215.4 s vs 459.6 s).

**Choosing the model on latency as well as error.** The matcher calls the
model while the rider waits, so validation error is not the only criterion.
`HistGradientBoostingRegressor.predict` time grows with the number of trees,
not the number of rows:

| Trees | Max leaves | Validation MAE (Feb) | `predict()` on 8 rows |
|---:|---:|---:|---:|
| **100** | 255 | **203.4 s** | **4.3 ms** ← chosen |
| 150 | 255 | 202.8 s | 5.8 ms |
| 300 | 63 | 204.5 s | 10.0 ms |
| 300 | 255 | 202.3 s | 10.0 ms |
| 600 | 255 | 202.1 s | 27.7 ms |

The rule in [`train.py`](services/eta/training/train.py) is: lowest
validation MAE among candidates under a 5 ms budget per 8-row batch. The
600-tree model is 0.6% more accurate and 6.5 times slower. My first training
run had no latency rule, picked that model, and measured 17 ms for a single-row `predict()`.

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
| [baseline](loadtest/results/baseline.json) | 100 | 300 | **11.2 ms** | **17.2 ms** | 23.0 ms | 2.5 ms | 99.99% | 0 |
| [2× load](loadtest/results/ride-200rps.json) | 200 | 400 | 11.1 ms | 17.5 ms | 89.3 ms | 2.5 ms | 98.0% | 0 |
| [3× load](loadtest/results/ride-300rps.json) | 300 | 600 | 2.9 ms | 153.5 ms | 157.1 ms | 2.7 ms | 4.9% | 0 |
| [ETA service stopped](loadtest/results/eta-down.json) | 100 | 300 | 2.9 ms | **4.1 ms** | 5.7 ms | 2.4 ms | 0% | 0 |

How to read these rows:

- **Up to 200 rides/s** almost every ride is ranked by the model, with p95
  under 20 ms.
- **At 300 rides/s the ETA tier saturates** (4 uvicorn workers). The matcher
  stays up: 95% of rides fall back to the heuristic, nothing fails, and pings
  are unaffected. p50 drops because a fallback skips the network call; p95
  sits at the 150 ms deadline. k6 could not start 25 of the ~36,000
  scheduled rides on time (`dropped_iterations`), so the offered load was
  very slightly below 300/s.
- **With the ETA container stopped** every ride is still matched, and only
  81 of the 12,000 rides (0.7%) waited for the 150 ms deadline: the ~20 that
  filled the failure window at the start, then one probe per 2 s cooldown.
  Before the breaker had a half-open state, 1,115 rides (9.3%) waited, because
  after each cooldown every in-flight call went to the dead service until the
  window filled again; p95 was the deadline itself (152.9 ms, now 4.1 ms).
- The baseline and ETA-down rows include one extra `complete` request per
  ride, which the first version of this test did not send (it freed drivers
  through their next ping, which the busy-driver guard now ignores); the
  baseline was 10.6 ms p50 and 15.5 ms p95 then. The 2× and 3× rows are
  still from that first version.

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
| Rank by ETA, claim in rank order | The nearest driver is often not the fastest; walking down the list handles lost races without an error | Under heavy contention a rider can lose all k candidates and get a 404 while drivers further away are still free (the concurrency test shows it) |
| Zone-centroid features | TLC records since 2016 carry only pickup/dropoff zone IDs, not coordinates | Two points in the same zone look identical to the model; see Limitations |
| Same `build_features` for training and serving | Removes a whole class of train/serve skew bugs | Training pays for a small amount of per-row work it could vectorise further |
| Go standard library router (`net/http` patterns) | Go 1.22+ routes `POST /v1/drivers/{id}/location` natively, so there is no framework dependency | No middleware ecosystem; latency instrumentation is 20 lines written by hand |

## Limitations

- **The model predicts taxi trip time, not driver-to-pickup time.** A driver
  heading to a pickup is not a metered trip, but it is the closest public
  proxy. A production system would train on its own pickup legs.
- **Zone resolution.** Coordinates are snapped to one of 263 taxi-zone
  centroids before prediction, so the model cannot tell apart two points in
  the same zone, and requests more than 5 km from any NYC zone get a 422 (the
  matcher then falls back). Areas outside NYC are out of scope.
- **One Redis, no persistence.** Rides and idempotency keys live in Redis
  with a TTL (3 h and 10 min) and Redis runs without persistence, so a Redis
  restart loses rides in progress. A production system would write rides to
  a database and keep Redis for the hot geo index.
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
| `internal/matching` | ranks by ETA rather than distance; falls through to the next driver when the best one was claimed first |
| `internal/store` (real Redis) | radius and ordering; offline drivers excluded; stale drivers skipped and evicted; 32 concurrent claims on one driver produce exactly one winner |
| `integration` (real Redis, stub ETA) | full HTTP path; model ranking vs heuristic ranking; slow and down ETA; 60 concurrent riders on 20 drivers never share a driver |
| `services/eta/tests` | features; monotone ETAs; rush hour slower than 4 am; timezone handling; 422 out of coverage; input validation; metrics exposed |

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs gofmt, vet
and the Go tests with `-race` against a Redis service container, then pytest,
then builds the compose stack and checks a real ride on both the model path
and the fallback path (with the ETA container stopped).

### Retraining

```bash
cd services/eta
pip install -r training/requirements.txt
# download yellow_tripdata_2024-0{1,2,3}.parquet, taxi_zones.zip and
# taxi_zone_lookup.csv from the TLC page into ../../data/raw, then:
python training/build_zones.py ../../data/raw/taxi_zones.zip ../../data/raw/taxi_zone_lookup.csv model/zone_centroids.csv
python training/train.py --data ../../data/raw --out model
```

Training takes about 13 minutes on the laptop above and rewrites
`model/eta_model.joblib` and `model/metrics.json`. Update `FALLBACK_SPEED_KMH`
in `docker-compose.yml` if `heuristic_speed_kmh` changes.

## Layout

```
services/matching/   Go: cmd/matching, internal/{api,matching,eta,store,geo,metrics}, integration/
services/eta/        FastAPI app/, training/, model/ (artifact + metrics), tests/
deploy/              Prometheus scrape config, Grafana datasource + dashboard
loadtest/            k6 script and recorded results
```
