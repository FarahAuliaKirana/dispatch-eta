"""Is moving idle drivers to busy areas still worth it when driving costs money
and only some drivers are willing to move?

Same shifts, riders and pay as simulate_fairness.py. "Moving" sends a driver who
has been idle for 10 minutes to where a random recent rider asked. A share of
the drivers is willing to, the others wait where they are. The same drivers are
willing in every rule, and those of the 25% group are also in the 50% group.

Net pay is the estimated fare minus commission minus a cost per mile for every
mile driven: to the rider, with the rider and to move. Two costs are used:
  fuel  $0.10 a mile, about $2.50 a gallon at 25 miles per gallon
  car   $0.575 a mile, the 2015 IRS mileage rate, which also covers wear,
        insurance and depreciation. A driver who has the car anyway saves only
        part of that by driving less, so the truth lies in between
Commission is a share of the fare. These are assumptions, not data; the
break-even cost shows how far they could be off.

Usage:
  python tools/simulate_costs.py --data data/raw/nyc2015/2015-03.csv --out docs/costs.json
"""

from __future__ import annotations

import argparse
import json
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
from scipy.stats import t as t_dist

import simulate_dispatch as sim
from simulate_fairness import FIRST_HOUR, HOURS, KM_PER_MILE, MOVE_AFTER_S, SCORED_HOURS, road_km, shift

COST_PER_MILE = {"fuel": 0.10, "car": 0.575}
COMMISSIONS = [0.0, 0.1, 0.2]
# (share of drivers willing to move, seconds per dollar of the fair rule); the first one is the baseline
RULES = [(0, 0), (25, 0), (50, 0), (75, 0), (100, 0), (0, 5), (25, 5), (50, 5), (75, 5), (100, 5)]


def willing(drivers: int, share_pct: int, seed: int) -> np.ndarray:
    return np.random.default_rng([seed, 2]).permutation(drivers) < drivers * share_pct / 100


def net_pay(gross: np.ndarray, miles: np.ndarray, commission: float, per_mile: float) -> np.ndarray:
    return gross * (1 - commission) - miles * per_mile


def summary(r: dict, move: np.ndarray) -> dict:
    gross = r["pay"] / SCORED_HOURS
    miles = {k: r[k + "_km"] / KM_PER_MILE / SCORED_HOURS for k in ("pickup", "trip", "move")}
    total = sum(miles.values())
    out = {"gross_mean": gross.mean(), "miles_mean": total.mean()} | {k + "_miles_mean": v.mean() for k, v in miles.items()}
    out |= {k: r[k] for k in ("mean_wait_s", "cancel_pct")}
    for name, cost in COST_PER_MILE.items():
        for c in COMMISSIONS:
            net, key = net_pay(gross, total, c, cost), f"net_{name}_{round(100 * c)}"
            out |= {key + "_mean": net.mean(), key + "_p10": np.percentile(net, 10)}
            if 0 < move.sum() < len(move):
                out |= {key + "_movers": net[move].mean(), key + "_stayers": net[~move].mean()}
    return {k: float(v) for k, v in out.items()}


def _run(job):
    fleet, (share, fair), seed = job
    trips, start, eta, ratio = shift(fleet, seed)
    move = willing(len(start), share, seed)
    r = sim.simulate(trips, start, eta, ratio, "contended", 5, 5.0, fair, MOVE_AFTER_S if share else 0,
                     np.random.default_rng([seed, 1]), movers=move, road_km=road_km)
    return job, summary(r, move)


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
    with ProcessPoolExecutor(a.workers, initializer=sim._init, initargs=(str(npz),)) as ex:
        res = dict(ex.map(_run, [(f, rule, s) for s in range(a.seeds) for f in a.fleets for rule in RULES]))
    table = []
    for f in a.fleets:
        base = [res[(f, RULES[0], s)] for s in range(a.seeds)]
        for rule in RULES:
            runs = [res[(f, rule, s)] for s in range(a.seeds)]
            row = {"fleet": f, "drivers": sim.FLEETS[f], "willing_pct": rule[0], "fair_s_per_dollar": rule[1]}
            for m in runs[0]:
                row[m] = round(float(np.mean([r[m] for r in runs])), 2)
                if m in base[0]:
                    diff = np.array([r[m] for r in runs]) - np.array([r[m] for r in base])
                    row[m + "_vs_service"] = round(float(diff.mean()), 2)
                    if a.seeds > 1:
                        row[m + "_ci95"] = round(float(t_dist.ppf(0.975, len(diff) - 1) * diff.std(ddof=1) / np.sqrt(len(diff))), 3)
            more = np.mean([r["miles_mean"] - b["miles_mean"] for r, b in zip(runs, base)])
            gain = np.mean([r["gross_mean"] - b["gross_mean"] for r, b in zip(runs, base)])
            if rule[0]:  # above this cost per mile the average driver earns less than without moving
                row["break_even_cost_per_mile"] = round(float(gain / more), 3)
            table.append(row)
            print(f"{f:9} willing {rule[0]:3}% fair {rule[1]}  gross {row['gross_mean']:5.2f}  miles/h {row['miles_mean']:5.2f} (move {row['move_miles_mean']:4.2f})"
                  f"  net fuel mean {row['net_fuel_0_mean']:5.2f} p10 {row['net_fuel_0_p10']:5.2f}  net car mean {row['net_car_0_mean']:5.2f} p10 {row['net_car_0_p10']:5.2f}"
                  f"  car movers/stayers {row.get('net_car_0_movers', '-')}/{row.get('net_car_0_stayers', '-')}"
                  f"  break-even {row.get('break_even_cost_per_mile', '-')}  wait {row['mean_wait_s']:5.1f}", flush=True)
    a.out.write_text(json.dumps({"setup": {
        "pay": "estimated fares, dollars per hour online; net_<cost>_<commission %>", "cost_per_mile": COST_PER_MILE,
        "riders_per_hour": sim.RIDERS_PER_HOUR, "shift": f"{FIRST_HOUR}:00-{FIRST_HOUR + HOURS}:00, scored after 30 min",
        "seeds": a.seeds, "idle_drivers_move_after_s": MOVE_AFTER_S,
        "demand": "TLC yellow taxi trips, March 2015 weekdays"}, "results": table}, indent=2))


if __name__ == "__main__":
    main()
