"""Greedy matching (what the Go service does) against batched matching.

A discrete-time simulation replays real March 2015 weekday trips, 17:30-19:00,
against a fixed fleet. Pickup point, drop-off point and trip duration come from
the trip record; only the assignment rule changes between runs.

  greedy     every second, riders in arrival order each take the available
             driver with the lowest predicted ETA among their 8 nearest
  batch W    riders wait up to W seconds; then one assignment problem
             (Hungarian) minimises the summed predicted ETA of the batch
  greedy W   riders wait like batch W but are assigned one by one, which
             separates the cost of waiting from the gain of optimising
  greedy 2km greedy with SEARCH_RADIUS_KM=2 instead of 5: no new code in the
             service, riders without a close driver keep retrying
  few N      a rider with fewer than N free drivers in range (of the 8 looked
             up) waits for a 5 s batch, everyone else is matched at once
  contended  like few 8, but only if more riders asked in the same area in the
             last 5 s than there are free drivers in range, or if the last
             batch left at least that many riders in the area without a driver
             (this is the rule in the Go service)

Decisions use the model's predicted ETA. The realised pickup time multiplies
that prediction by an actual/predicted ratio drawn from the model's own March
errors on short trips. The draw is fixed per (rider, driver), so every policy
faces the same luck.

A rider who is not matched within 5 minutes cancels. Drivers stay where they
dropped the last rider; there is no repositioning, surge or rejection.

Usage:
  python tools/simulate_dispatch.py --data data/raw/nyc2015/2015-03.csv --out docs/simulation.json
"""

from __future__ import annotations

import argparse
import json
import sys
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
from scipy.optimize import linear_sum_assignment
from scipy.stats import t as t_dist

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT / "services" / "eta"), str(ROOT / "services" / "eta" / "training")]

K = 8                # candidates per rider, as in docker-compose.yml
PATIENCE_S = 300
START_S, WARMUP_S, END_S = 17.5 * 3600, 1800, 5400  # simulate 17:30-19:00, score riders from 18:00
RIDERS_PER_HOUR = 4000
FLEETS = {"scarce": 1200, "balanced": 1500, "ample": 2200}
# (rule, window s, radius km); the first one is the baseline
POLICIES = [("greedy", 1, 5.0), ("greedy", 1, 2.0), ("greedy", 30, 5.0),
            ("batch", 5, 5.0), ("batch", 10, 5.0), ("batch", 20, 5.0), ("batch", 30, 5.0),
            ("few 4", 5, 5.0), ("few 8", 5, 5.0), ("contended", 5, 5.0)]
NO_PAIR = 1e6        # cost of a pair that is not allowed

_W: dict = {}        # per-process state


def assign_greedy(cost: np.ndarray) -> list[tuple[int, int]]:
    """Rows (riders) in order, each takes its cheapest free column (driver)."""
    cost = cost.copy()
    out = []
    for i in range(len(cost)):
        j = int(np.argmin(cost[i]))
        if cost[i, j] < NO_PAIR:
            out.append((i, j))
            cost[:, j] = NO_PAIR
    return out


def assign_batch(cost: np.ndarray, waited: np.ndarray) -> list[tuple[int, int]]:
    """Match as many riders as possible, then minimise total ETA. When riders
    outnumber drivers, time already waited breaks the tie in favour of the
    rider who has waited longest."""
    c = np.where(cost < NO_PAIR, cost - waited[:, None], NO_PAIR)
    rows, cols = linear_sum_assignment(c)
    return [(int(i), int(j)) for i, j in zip(rows, cols) if cost[i, j] < NO_PAIR]


def simulate(trips: dict, drivers_xy: np.ndarray, eta, ratio, policy: str, window: int, radius_km: float = 5.0,
             fair: float = 0.0, move_after: int = 0, rng=None,
             boost: np.ndarray | None = None, log: list | None = None,
             movers: np.ndarray | None = None, road_km=None) -> dict:
    """trips: arrays t (s from start, sorted), pu, do (n x 2 lat/lon), dur (s).
    eta(pairs, t) -> predicted seconds; ratio(rider, driver) -> actual/predicted.

    fair, move_after and rng are for simulate_fairness.py. With trips["fare"], the result also has
    what each driver earned from riders who asked after the warm-up. fair is how
    many seconds of pickup time one dollar below the average is worth when a
    driver is chosen. After move_after idle seconds a driver goes to where a
    random recent rider asked (0: drivers never move by themselves).

    movers and road_km are for simulate_costs.py: which drivers are willing to
    move (all by default), and pairs -> km. With road_km, the result has the km
    each driver drove after the warm-up, to riders, with riders and to move.

    boost and log are for audit_dispatch.py. boost is a head start in seconds
    that a driver gets when drivers are compared; the pickup itself is not any
    faster. log collects one entry per assigned ride: time, rider, the candidate
    drivers with their ETA and distance, the chosen one, which candidates got no
    ride in that round, and how long the driver took to the pickup."""
    n = len(trips["t"])
    pos = drivers_xy.copy()
    free_at = np.zeros(len(pos))
    fare = trips.get("fare", np.zeros(n))
    earned, scored_pay, scored_trips = np.zeros(len(pos)), np.zeros(len(pos)), np.zeros(len(pos), int)
    km = {k: np.zeros(len(pos)) for k in ("pickup_km", "trip_km", "move_km")}
    drive = np.full(n, np.nan)
    wait = np.full(n, np.nan)
    pending: list[int] = []
    adaptive = policy not in ("greedy", "batch")
    unserved = np.empty((0, 2))  # pickups the last batch had no driver for
    nxt = 0
    t = 0
    while nxt < n or pending:
        t += 1
        while nxt < n and trips["t"][nxt] <= t:
            pending.append(nxt)
            nxt += 1
        first = np.searchsorted(trips["t"], t - 600) if move_after and t % 60 == 0 else nxt
        if first < nxt:  # somebody asked in the last 10 minutes
            idle = np.flatnonzero((t - free_at >= move_after) & (True if movers is None else movers))
            if len(idle):
                goal = trips["pu"][rng.integers(first, nxt, len(idle))]
                if road_km is not None and t >= WARMUP_S:
                    km["move_km"][idle] += road_km(np.hstack([pos[idle], goal]))
                free_at[idle] = t + eta(np.hstack([pos[idle], goal]), t)
                pos[idle] = goal
        if t % window and not adaptive:
            continue
        pending = [r for r in pending if t - trips["t"][r] <= PATIENCE_S]
        free = np.flatnonzero(free_at <= t)
        if adaptive and t % window == 0:
            unserved = trips["pu"][pending]  # reduced below by those who get a driver
        if not pending or not len(free):
            continue
        riders = np.array(pending)
        p, q = trips["pu"][riders], pos[free]
        coslat = np.cos(np.radians(40.75))
        dist = 111.2 * np.hypot(p[:, None, 0] - q[None, :, 0], (p[:, None, 1] - q[None, :, 1]) * coslat)
        k = min(K, len(free))
        near = np.argpartition(dist, k - 1, axis=1)[:, :k]
        ri = np.repeat(np.arange(len(riders)), k)
        dj = near.ravel()
        ok = dist[ri, dj] <= radius_km
        ri, dj = ri[ok], dj[ok]
        if adaptive and t % window:  # between batches, serve only riders who see enough drivers
            in_reach = np.bincount(ri, minlength=len(riders))
            if policy == "contended":
                # riders still waiting plus those already served in the last window
                recent = np.arange(np.searchsorted(trips["t"], t - window), nxt)
                asking = trips["pu"][np.union1d(riders, recent)]
                near_count = lambda xy: (111.2 * np.hypot(p[:, None, 0] - xy[None, :, 0],
                                                          (p[:, None, 1] - xy[None, :, 1]) * coslat) <= radius_km).sum(1)
                left = near_count(unserved)
                now = ((in_reach >= K) | (in_reach >= near_count(asking))) & ((left == 0) | (left < in_reach))
            else:
                now = in_reach >= int(policy.split()[1])
            keep = now[ri]
            ri, dj = ri[keep], dj[keep]
        if not len(ri):
            continue
        used, col = np.unique(dj, return_inverse=True)
        cost = np.full((len(riders), len(used)), NO_PAIR)
        cost[ri, col] = eta(np.hstack([q[dj], p[ri]]), t)
        waited = t - trips["t"][riders]
        choice = cost
        if fair:
            owed = fair * (earned[free[used]] - earned.mean())
            choice = np.where(cost < NO_PAIR, np.minimum(cost + owed, NO_PAIR - 1), NO_PAIR)
        if boost is not None:
            choice = np.where(cost < NO_PAIR, choice - boost[free[used]], NO_PAIR)
        pairs = assign_greedy(choice) if policy == "greedy" or (adaptive and t % window) else assign_batch(choice, waited)
        done = set()
        taken = {j for _, j in pairs}
        for i, j in pairs:
            r, d = int(riders[i]), int(free[used[j]])
            drive[r] = max(cost[i, j] * ratio(r, d), 1.0)
            wait[r] = waited[i] + drive[r]
            free_at[d] = t + drive[r] + trips["dur"][r]
            if road_km is not None and trips["t"][r] >= WARMUP_S:
                a, b, c = pos[d], trips["pu"][r], trips["do"][r]
                km["pickup_km"][d] += road_km(np.hstack([a, b])[None])[0]
                km["trip_km"][d] += road_km(np.hstack([b, c])[None])[0]
            pos[d] = trips["do"][r]
            earned[d] += fare[r]
            if trips["t"][r] >= WARMUP_S:
                scored_pay[d] += fare[r]
                scored_trips[d] += 1
            done.add(r)
            if log is not None:
                c = np.flatnonzero(cost[i] < NO_PAIR)
                log.append((t, r, free[used[c]], cost[i, c], dist[i, used[c]], d,
                            np.array([x not in taken for x in c]), drive[r]))
        pending = [r for r in pending if r not in done]
        if adaptive and t % window == 0:
            unserved = trips["pu"][pending]
    scored = trips["t"] >= WARMUP_S
    served = scored & ~np.isnan(wait)
    extra = {"pay": scored_pay, "trips": scored_trips} if "fare" in trips else {}
    if road_km is not None:
        extra |= km
    return {
        **extra,
        "mean_wait_s": float(wait[served].mean()), "p90_wait_s": float(np.quantile(wait[served], 0.9)),
        "mean_drive_s": float(drive[served].mean()),
        "cancel_pct": float(100 * (scored & np.isnan(wait)).sum() / scored.sum()),
    }


def _init(npz: str):
    from threadpoolctl import threadpool_limits

    from app.features import predict_seconds
    import joblib

    _W["d"] = dict(np.load(npz))
    _W["model"] = joblib.load(ROOT / "services/eta/model/eta_model.joblib")["model"]
    _W["predict"] = predict_seconds
    # after the model: loading it brings in the OpenMP library this has to limit
    _W["limit"] = threadpool_limits(1)


def _run(job):
    fleet, policy, window, radius, seed = job
    d, model, predict = _W["d"], _W["model"], _W["predict"]
    rng = np.random.default_rng(seed)  # same riders, drivers and luck for every policy
    n = int(RIDERS_PER_HOUR * END_S / 3600)
    # the source file holds the first 1,000 trips of each hour, so clock times
    # inside the hour are not usable; arrivals are uniform and trips are drawn
    # from the matching hour across all March weekdays
    t = np.sort(rng.uniform(0, END_S, n))
    hour = ((START_S + t) // 3600).astype(int)
    idx = np.empty(n, int)
    for h in np.unique(hour):
        idx[hour == h] = rng.choice(np.flatnonzero(d["hour"] == h), (hour == h).sum(), replace=False)
    trips = {"t": t, "pu": d["pu"][idx], "do": d["do"][idx], "dur": d["dur"][idx]}
    start = d["do"][rng.choice(np.flatnonzero(d["hour"] == 17), FLEETS[fleet], replace=False)]
    ratios = d["ratios"]

    def eta(pairs, now):
        n = len(pairs)
        return predict(model, *pairs.T, np.full(n, (START_S + now) // 3600), np.full(n, 2))

    def ratio(r, j):
        return ratios[(r * 1_000_003 + j * 7_919 + seed * 104_729) % len(ratios)]

    return job, simulate(trips, start, eta, ratio, policy, window, radius)


def prepare(csv: Path, npz: Path, hours: tuple[int, int] = (17, 18)):
    import joblib

    from train import SHORT_LEG_KM, SHORT_TRIP_KM, load_month, predict_df

    df = load_month(csv, 2015, 3)
    df = df[df.dow < 5]
    df = df[df.hour.between(*hours)]
    model = joblib.load(ROOT / "services/eta/model/eta_model.joblib")["model"]
    short = df[df.hav_km.between(SHORT_LEG_KM, SHORT_TRIP_KM)]
    ratios = short.duration_s.values / predict_df(model, short)
    ratios = np.random.default_rng(0).permutation(ratios)
    np.savez(npz, hour=df.hour.values, pu=df[["pu_lat", "pu_lon"]].values, do=df[["do_lat", "do_lon"]].values,
             dur=df.duration_s.values, ratios=ratios)
    print(f"{len(df):,} weekday trips, actual/predicted ratio median {np.median(ratios):.2f}", flush=True)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--seeds", type=int, default=8)
    ap.add_argument("--rules", nargs="*", help="only run these rules (plus the baseline) and update their rows in --out")
    ap.add_argument("--workers", type=int, default=8)
    a = ap.parse_args()
    npz = a.data.with_name("sim_cache.npz")
    prepare(a.data, npz)
    policies = [p for i, p in enumerate(POLICIES) if i == 0 or not a.rules or p[0] in a.rules]
    jobs = [(f, *p, s) for s in range(a.seeds) for f in FLEETS for p in policies]
    with ProcessPoolExecutor(a.workers, initializer=_init, initargs=(str(npz),)) as ex:
        res = dict(ex.map(_run, jobs))

    table = []
    for f in FLEETS:
        for p, w, km in policies:
            runs = [res[(f, p, w, km, s)] for s in range(a.seeds)]
            base = [res[(f, *POLICIES[0], s)] for s in range(a.seeds)]
            row = {"fleet": f, "drivers": FLEETS[f], "policy": p, "window_s": w, "radius_km": km}
            for m in runs[0]:
                v = np.array([r[m] for r in runs])
                diff = v - np.array([r[m] for r in base])
                row[m] = round(float(v.mean()), 1 if m != "cancel_pct" else 2)
                # paired by seed: same riders and drivers, so this is the policy's effect
                row[m + "_vs_greedy"] = round(float(diff.mean()), 2)
                row[m + "_ci95"] = round(float(t_dist.ppf(0.975, len(diff) - 1) * diff.std(ddof=1) / np.sqrt(len(diff))), 2)
            table.append(row)
            print(f"{f:9} {p:9} {w:2}s {km:.0f}km wait {row['mean_wait_s']:6.1f} ({row['mean_wait_s_vs_greedy']:+6.2f} +-{row['mean_wait_s_ci95']})"
                  f"  drive {row['mean_drive_s']:6.1f} ({row['mean_drive_s_vs_greedy']:+6.2f})  p90 {row['p90_wait_s']:6.1f}"
                  f"  cancel {row['cancel_pct']:5.2f}% ({row['cancel_pct_vs_greedy']:+.2f} +-{row['cancel_pct_ci95']})", flush=True)
    if a.rules and a.out.exists():
        key = lambda r: (r["fleet"], r["policy"], r["window_s"], r["radius_km"])
        rows = {key(r): r for r in json.loads(a.out.read_text())["results"]} | {key(r): r for r in table}
        table = [rows[(f, *p)] for f in FLEETS for p in POLICIES if (f, *p) in rows]
    a.out.write_text(json.dumps({
        "setup": {"riders_per_hour": RIDERS_PER_HOUR, "scored": "riders arriving 18:00-19:00", "seeds": a.seeds,
                  "candidates": K, "patience_s": PATIENCE_S, "demand": "TLC yellow taxi trips, March 2015 weekdays"},
        "results": table}, indent=2))


if __name__ == "__main__":
    main()
