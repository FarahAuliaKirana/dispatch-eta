"""Can somebody check whether the matcher treats drivers equally, and tell a
driver why a shift was quiet?

Runs the simulation of simulate_dispatch.py for several shifts with the same
drivers, secretly gives some of them a head start of a few seconds whenever
drivers are compared, and then tries to find them. The simulation knows who
they are, so both the finds and the false accusations can be counted. With a
head start of 0 every accusation is false.

Three auditors, from least to most access:

  orders     sees how many orders each driver got, and accuses those who got
             significantly more than average
  distances  sees, for every order, the candidates and how far away they were,
             but not the predicted pickup times. It learns from all orders how
             distance decides, and accuses drivers who win more often than that
  full log   also sees the predicted pickup times. Under the stated rule the
             chosen driver is never slower than a candidate who was left without
             a ride in the same round, in single matches and in batches alike
             (swapping the two would have been better). One order that breaks
             this is proof, there is nothing to estimate. It trusts the log
             though: if the head start is already subtracted from the logged
             pickup times, every order looks correct ("altered log")

A candidate who got another ride in the same round was not passed over, so only
those left without a ride are compared.

Usage:
  python tools/audit_dispatch.py --data data/raw/nyc2015/2015-03.csv --out docs/audit.json
"""

from __future__ import annotations

import argparse
import json
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
from scipy.optimize import minimize
from scipy.stats import poisson

import simulate_dispatch as sim
from simulate_fairness import FIRST_HOUR, HOURS, MOVE_AFTER_S

FAVOURED_PCT = 5
BOOSTS_S = [0, 5, 15, 30, 60]
FALSE_DISCOVERY = 0.05
SHIFT_S = HOURS * 3600


# --- the audit; needs only the log ------------------------------------------

def flatten(log: list) -> dict:
    """One row per (order, compared driver), the chosen driver included."""
    order, driver, eta, km, won = [], [], [], [], []
    for n, (_, _, ids, e, d, chosen, left, _) in enumerate(log):
        keep = left | (ids == chosen)
        order.append(np.full(keep.sum(), n))
        driver.append(ids[keep]), eta.append(e[keep]), km.append(d[keep]), won.append(ids[keep] == chosen)
    return dict(zip(("order", "driver", "eta", "km", "won"), map(np.concatenate, (order, driver, eta, km, won))))


def win_probability(rows: dict, x: np.ndarray) -> np.ndarray:
    """Conditional logit: the chance of each compared driver to be the chosen
    one, given x (rows x features), fitted on all orders together."""
    _, start = np.unique(rows["order"], return_index=True)
    size = np.diff(np.append(start, len(rows["order"])))
    x = x / x.std(0)

    def prob(b):
        u = x @ b
        u = np.exp(u - np.repeat(np.maximum.reduceat(u, start), size))
        return u / np.repeat(np.add.reduceat(u, start), size)

    def loss(b):
        p = prob(b)
        return -np.log(np.maximum(p[rows["won"]], 1e-300)).sum() / len(start), x.T @ (p - rows["won"]) / len(start)

    return prob(minimize(loss, np.zeros(x.shape[1]), jac=True, method="L-BFGS-B").x)


def by_distance(rows: dict) -> np.ndarray:
    km = rows["km"]
    _, start = np.unique(rows["order"], return_index=True)
    size = np.diff(np.append(start, len(km)))
    nearest = km <= np.repeat(np.minimum.reduceat(km, start), size)
    return win_probability(rows, np.column_stack([km, np.log(km + 0.05), nearest]))


def discoveries(p: np.ndarray) -> np.ndarray:
    """Benjamini-Hochberg: of the drivers accused, 5% should be innocent."""
    rank = np.argsort(p)
    ok = np.flatnonzero(p[rank] <= FALSE_DISCOVERY * np.arange(1, len(p) + 1) / len(p))
    out = np.zeros(len(p), bool)
    if len(ok):
        out[rank[:ok[-1] + 1]] = True
    return out


def audit_orders(orders: np.ndarray) -> np.ndarray:
    return discoveries(poisson.sf(orders - 1, orders.mean()))


def at_least(p: np.ndarray, wins: int) -> float:
    """Chance of winning at least that often, with a different chance p for each
    order. Computed exactly: a normal approximation accuses innocent drivers
    who were compared only a few times."""
    dist = np.zeros(wins + 1)  # chance of 0, 1, ... wins so far; the last entry is "that many or more"
    dist[0] = 1
    for q in p:
        full = dist[-1]
        dist[1:] = dist[1:] * (1 - q) + dist[:-1] * q
        dist[0] *= 1 - q
        dist[-1] += full * q
    return float(dist[-1]) if wins else 1.0


def audit_distances(rows: dict, p: np.ndarray, drivers: int) -> np.ndarray:
    rank = np.argsort(rows["driver"], kind="stable")
    each = np.split(rank, np.cumsum(np.bincount(rows["driver"], minlength=drivers))[:-1])
    return discoveries(np.array([at_least(p[k], int(rows["won"][k].sum())) for k in each]))


def audit_full_log(rows: dict, drivers: int) -> np.ndarray:
    _, start = np.unique(rows["order"], return_index=True)
    best = np.minimum.reduceat(rows["eta"], start)
    broken = rows["won"] & (rows["eta"] > best[rows["order"]] + 1e-6)
    return np.bincount(rows["driver"][broken], minlength=drivers) > 0


def join(shifts: list[dict]) -> dict:
    """Several shifts of the same drivers as one log."""
    first = np.cumsum([0] + [s["order"][-1] + 1 for s in shifts[:-1]])
    rows = {k: np.concatenate([s[k] for s in shifts]) for k in shifts[0]}
    return rows | {"order": np.concatenate([s["order"] + n for s, n in zip(shifts, first)])}


def explain(rows: dict, p: np.ndarray, free_h: np.ndarray) -> dict:
    """orders = hours free x times considered per free hour x chance to win given
    the distance x (won / expected). Each factor is relative to the average."""
    drivers = len(free_h)
    considered = np.bincount(rows["driver"], minlength=drivers)
    expected = np.bincount(rows["driver"], p, drivers)
    won = np.bincount(rows["driver"], rows["won"], drivers)
    with np.errstate(divide="ignore", invalid="ignore"):
        return {"orders": won, "free_hours": free_h / free_h.mean(),
                "considered": (considered / free_h) / (considered.sum() / free_h.sum()),
                "position": (expected / considered) / (expected.sum() / considered.sum()),
                "won_vs_expected": won / expected}


# --- the experiment ----------------------------------------------------------

def favoured(drivers: int) -> np.ndarray:
    return np.random.default_rng(2026).permutation(drivers) < drivers * FAVOURED_PCT / 100


def _run(job):
    fleet, boost, seed = job
    d, model, predict = sim._W["d"], sim._W["model"], sim._W["predict"]
    rng = np.random.default_rng(seed)
    n = sim.RIDERS_PER_HOUR * HOURS
    t = np.sort(rng.uniform(0, SHIFT_S, n))
    hour = (FIRST_HOUR + t // 3600).astype(int)
    idx = np.empty(n, int)
    for h in np.unique(hour):
        idx[hour == h] = rng.choice(np.flatnonzero(d["hour"] == h), (hour == h).sum(), replace=False)
    trips = {"t": t, "pu": d["pu"][idx], "do": d["do"][idx], "dur": d["dur"][idx]}
    drivers = sim.FLEETS[fleet]
    start = d["do"][rng.choice(np.flatnonzero(d["hour"] == FIRST_HOUR), drivers, replace=False)]
    ratios = d["ratios"]

    def eta(pairs, now):
        k = len(pairs)
        return predict(model, *pairs.T, np.full(k, FIRST_HOUR + min(now // 3600, HOURS)), np.full(k, 2))

    def ratio(r, j):
        return ratios[(r * 1_000_003 + j * 7_919 + seed * 104_729) % len(ratios)]

    log: list = []
    r = sim.simulate(trips, start, eta, ratio, "contended", 5, 5.0, 0, MOVE_AFTER_S, np.random.default_rng([seed, 1]),
                     boost=np.where(favoured(drivers), float(boost), 0.0), log=log)
    busy = np.zeros(drivers)
    for _, rider, _, _, _, driver, _, drive in log:
        busy[driver] += drive + trips["dur"][rider]
    return job, flatten(log), np.maximum(SHIFT_S - busy, 60) / 3600, r["mean_wait_s"]


def examine(rows: dict, free_h: np.ndarray, truth: np.ndarray, boost: int) -> dict:
    n = len(truth)
    p = by_distance(rows)
    orders = np.bincount(rows["driver"], rows["won"], n)
    altered = rows | {"eta": rows["eta"] - boost * truth[rows["driver"]]}
    out = {"extra_orders_pct": 100 * (orders[truth].mean() / orders[~truth].mean() - 1)}
    for name, accused in (("orders", audit_orders(orders)), ("distances", audit_distances(rows, p, n)),
                          ("full_log", audit_full_log(rows, n)), ("altered_log", audit_full_log(altered, n))):
        hit = int((accused & truth).sum()) if boost else 0
        out[name + "_found_pct"] = 100 * hit / truth.sum()
        out[name + "_wrongly_accused"] = int(accused.sum()) - hit
    quiet = orders <= np.quantile(orders, 0.1)
    return out | {"quiet_" + k: float(np.nanmean(v[quiet]) / (v.mean() if k == "orders" else 1))
                  for k, v in explain(rows, p, free_h).items()}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--shifts", type=int, default=8)
    ap.add_argument("--fleets", nargs="*", default=list(sim.FLEETS), choices=list(sim.FLEETS))
    ap.add_argument("--boosts", nargs="*", type=int, default=BOOSTS_S)
    ap.add_argument("--workers", type=int, default=8)
    a = ap.parse_args()
    npz = a.data.with_name("fair_cache.npz")
    if not npz.exists():
        sim.prepare(a.data, npz, (FIRST_HOUR, FIRST_HOUR + HOURS - 1))
    table = []
    with ProcessPoolExecutor(a.workers, initializer=sim._init, initargs=(str(npz),)) as ex:
        for f in a.fleets:
            truth = favoured(sim.FLEETS[f])
            res = {j: rest for j, *rest in ex.map(_run, [(f, b, s) for b in a.boosts for s in range(a.shifts)])}
            for b in a.boosts:
                runs = [res[(f, b, k)] for k in range(a.shifts)]
                single = [examine(rows, free_h, truth, b) for rows, free_h, _ in runs]
                views = {1: {k: float(np.mean([x[k] for x in single])) for k in single[0]}}
                if a.shifts > 1:
                    views[a.shifts] = examine(join([x[0] for x in runs]), sum(x[1] for x in runs), truth, b)
                for shifts, view in views.items():
                    row = {"fleet": f, "drivers": len(truth), "favoured": int(truth.sum()), "head_start_s": b, "shifts": shifts,
                           "mean_wait_s": round(float(np.mean([x[2] for x in runs])), 1)} | {k: round(v, 2) for k, v in view.items()}
                    table.append(row)
                    print(f"{f:9} +{b:2}s {shifts} shifts  extra orders {row['extra_orders_pct']:+5.1f}%  " + "  ".join(
                        f"{k}: found {row[k + '_found_pct']:.0f}% wrong {row[k + '_wrongly_accused']:g}"
                        for k in ("orders", "distances", "full_log", "altered_log")), flush=True)
                    print("          quiet tenth", {k[6:]: v for k, v in row.items() if k[:6] == "quiet_"}, flush=True)
    a.out.write_text(json.dumps({"setup": {
        "favoured_pct": FAVOURED_PCT, "one_shift_rows": f"mean of {a.shifts} shifts, each examined alone", "false_discovery_target": FALSE_DISCOVERY, "riders_per_hour": sim.RIDERS_PER_HOUR,
        "shift": f"{FIRST_HOUR}:00-{FIRST_HOUR + HOURS}:00", "idle_drivers_move_after_s": MOVE_AFTER_S,
        "demand": "TLC yellow taxi trips, March 2015 weekdays"}, "results": table}, indent=2))


if __name__ == "__main__":
    main()
