"""Does the matcher spread the work fairly over the drivers, and what would it
cost riders to do better?

Uses the simulation of simulate_dispatch.py over a longer shift: weekday trips
from March 2015, 16:00-21:00, every driver online the whole time. The first half
hour is warm-up. "fair F" is the rule of the Go service ("contended") with one
change: among a rider's candidates, a driver who earned less than the average so
far this shift is preferred, and every dollar of difference is worth F seconds
of pickup time. Candidates are still the 8 nearest drivers, so a rider is never
given somebody from far away.

Pay is an estimate, because the trip data in this project has no fares: the
2015 New York meter, $2.50 to start, $1 rush-hour surcharge from 16:00 to 20:00,
and the larger of $2.50 per mile (street-grid distance) and $0.50 per minute.
No tips, costs or commission.

Usage:
  python tools/simulate_fairness.py --data data/raw/nyc2015/2015-03.csv --out docs/fairness.json
"""

from __future__ import annotations

import argparse
import json
import time
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
from scipy.stats import t as t_dist

import simulate_dispatch as sim

FIRST_HOUR, HOURS = 16, 5
SCORED_HOURS = HOURS - sim.WARMUP_S / 3600
MOVE_AFTER_S = 600
KM_PER_MILE = 1.609344
# (rule, seconds per dollar, idle drivers move); the first one is the baseline
RULES = [("contended", 0, False), ("greedy", 0, False), ("contended", 5, False), ("contended", 20, False),
         ("contended", 60, False), ("contended", 0, True), ("contended", 5, True), ("contended", 20, True)]


def road_km(pairs: np.ndarray) -> np.ndarray:
    """Distance along Manhattan's street grid."""
    from app.features import to_grid

    (ax, ay), (bx, by) = to_grid(*pairs.T[:2]), to_grid(*pairs.T[2:])
    return np.abs(bx - ax) + np.abs(by - ay)


def fares(pu: np.ndarray, do: np.ndarray, dur: np.ndarray, hour: np.ndarray) -> np.ndarray:
    miles = road_km(np.hstack([pu, do])) / KM_PER_MILE
    return 2.5 + np.where(hour < 20, 1.0, 0.0) + np.maximum(2.5 * miles, 0.5 * dur / 60)


def gini(x: np.ndarray) -> float:
    x = np.sort(np.asarray(x, float))
    n = len(x)
    return float((2 * np.arange(1, n + 1) - n - 1) @ x / (n * x.sum()))


def summary(r: dict) -> dict:
    pay = r["pay"] / SCORED_HOURS
    p10, p50, p90 = np.percentile(pay, [10, 50, 90])
    return {"gini": gini(pay), "pay_mean": float(pay.mean()), "pay_p10": float(p10), "pay_p50": float(p50),
            "pay_p90": float(p90), "no_trip_pct": float(100 * (r["trips"] == 0).mean()),
            "mean_wait_s": r["mean_wait_s"], "p90_wait_s": r["p90_wait_s"], "mean_drive_s": r["mean_drive_s"],
            "cancel_pct": r["cancel_pct"]}


def shift(fleet: str, seed: int):
    """The same riders, drivers and luck for every rule."""
    d, model, predict = sim._W["d"], sim._W["model"], sim._W["predict"]
    rng = np.random.default_rng(seed)
    n = sim.RIDERS_PER_HOUR * HOURS
    t = np.sort(rng.uniform(0, HOURS * 3600, n))
    hour = (FIRST_HOUR + t // 3600).astype(int)
    idx = np.empty(n, int)
    for h in np.unique(hour):
        idx[hour == h] = rng.choice(np.flatnonzero(d["hour"] == h), (hour == h).sum(), replace=False)
    trips = {"t": t, "pu": d["pu"][idx], "do": d["do"][idx], "dur": d["dur"][idx]}
    trips["fare"] = fares(trips["pu"], trips["do"], trips["dur"], hour)
    start = d["do"][rng.choice(np.flatnonzero(d["hour"] == FIRST_HOUR), sim.FLEETS[fleet], replace=False)]
    ratios = d["ratios"]

    def eta(pairs, now):
        k = len(pairs)
        return predict(model, *pairs.T, np.full(k, FIRST_HOUR + min(now // 3600, HOURS)), np.full(k, 2))

    def ratio(r, j):
        return ratios[(r * 1_000_003 + j * 7_919 + seed * 104_729) % len(ratios)]

    return trips, start, eta, ratio


def _run(job):
    fleet, (policy, fair, move), seed = job
    trips, start, eta, ratio = shift(fleet, seed)
    began = time.time()
    r = sim.simulate(trips, start, eta, ratio, policy, 1 if policy == "greedy" else 5, 5.0,
                     fair, MOVE_AFTER_S if move else 0, np.random.default_rng([seed, 1]))
    return job, summary(r) | {"_s": time.time() - began, "_fare": float(trips["fare"].mean())}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--seeds", type=int, default=8)
    ap.add_argument("--fleets", nargs="*", default=list(sim.FLEETS), choices=list(sim.FLEETS))
    ap.add_argument("--workers", type=int, default=8)
    a = ap.parse_args()
    npz = a.data.with_name("fair_cache.npz")
    if not npz.exists():
        sim.prepare(a.data, npz, (FIRST_HOUR, FIRST_HOUR + HOURS - 1))
    jobs = [(f, rule, s) for s in range(a.seeds) for f in a.fleets for rule in RULES]
    with ProcessPoolExecutor(a.workers, initializer=sim._init, initargs=(str(npz),)) as ex:
        res = dict(ex.map(_run, jobs))
    print(f"mean fare ${np.mean([r['_fare'] for r in res.values()]):.2f}, slowest run {max(r['_s'] for r in res.values()):.0f} s")

    table = []
    for f in a.fleets:
        for rule in RULES:
            runs = [res[(f, rule, s)] for s in range(a.seeds)]
            base = [res[(f, RULES[0], s)] for s in range(a.seeds)]
            row = {"fleet": f, "drivers": sim.FLEETS[f], "rule": rule[0], "fair_s_per_dollar": rule[1], "idle_drivers_move": rule[2]}
            for m in (k for k in runs[0] if k[0] != "_"):
                diff = np.array([r[m] for r in runs]) - np.array([r[m] for r in base])
                row[m] = round(float(np.mean([r[m] for r in runs])), 3 if m == "gini" else 2)
                # paired by seed: same riders and drivers, so this is the rule's effect
                row[m + "_vs_service"] = round(float(diff.mean()), 3 if m == "gini" else 2)
                if a.seeds > 1:
                    row[m + "_ci95"] = round(float(t_dist.ppf(0.975, len(diff) - 1) * diff.std(ddof=1) / np.sqrt(len(diff))), 3)
            table.append(row)
            print(f"{f:9}{rule[0]:10} fair {rule[1]:3} move {rule[2]:d}  gini {row['gini']:.3f}  $/h p10 {row['pay_p10']:5.1f} p50 {row['pay_p50']:5.1f}"
                  f" p90 {row['pay_p90']:5.1f} mean {row['pay_mean']:5.1f}  none {row['no_trip_pct']:4.1f}%  wait {row['mean_wait_s']:6.1f}"
                  f" ({row['mean_wait_s_vs_service']:+.1f})  cancel {row['cancel_pct']:5.2f}%", flush=True)
    a.out.write_text(json.dumps({
        "setup": {"riders_per_hour": sim.RIDERS_PER_HOUR, "shift": f"{FIRST_HOUR}:00-{FIRST_HOUR + HOURS}:00, scored after 30 min",
                  "seeds": a.seeds, "candidates": sim.K, "idle_drivers_move_after_s": MOVE_AFTER_S,
                  "pay": "estimated from the 2015 NYC meter, dollars per hour online, before tips and costs",
                  "demand": "TLC yellow taxi trips, March 2015 weekdays"},
        "results": table}, indent=2))


if __name__ == "__main__":
    main()
