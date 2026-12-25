"""Builds demo/findings.json, the numbers behind "Driver pay" and "Spot the
favourite" in the map demo.

Pay comes straight from docs/costs.json. For the favourites, the shifts of
audit_dispatch.py are simulated again with one head start, because
docs/audit.json has only totals and the page shows single drivers and orders.
Line-ups are drawn at random, not picked: one favoured driver and five others.

Usage:
  python tools/build_findings.py
"""

from __future__ import annotations

import argparse
import json
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np

import audit_dispatch as audit
import simulate_dispatch as sim

ROOT = Path(__file__).resolve().parents[1]
SHIFTS, LINEUPS, OTHERS = 8, 20, 5


def pay() -> list[dict]:
    rows = json.loads((ROOT / "docs/costs.json").read_text())["results"]
    return [{"move": r["willing_pct"], "fair": r["fair_s_per_dollar"] > 0, "low": r["net_car_20_p10"],
             "mean": r["net_car_20_mean"], "wait": r["mean_wait_s"]} for r in rows if r["fleet"] == "ample"]


def favourites(fleet: str, boost: int, workers: int) -> dict:
    with ProcessPoolExecutor(workers, initializer=sim._init, initargs=(str(ROOT / "data/raw/nyc2015/fair_cache.npz"),)) as ex:
        runs = list(ex.map(audit._run, [(fleet, boost, s) for s in range(SHIFTS)]))
    rows = audit.join([r[1] for r in runs])
    n = sim.FLEETS[fleet]
    truth = audit.favoured(n)
    won, order, driver, eta = rows["won"], rows["order"], rows["driver"], rows["eta"]
    _, start = np.unique(order, return_index=True)
    end = np.append(start[1:], len(order))
    broken = won & (eta > np.minimum.reduceat(eta, start)[order] + 1e-6)  # the rule of audit_full_log
    orders = np.bincount(driver, won, n).astype(int)
    breaks = np.bincount(driver[broken], minlength=n)
    accused = audit.audit_full_log(rows, n)

    rng = np.random.default_rng(2026)
    fav, rest = np.flatnonzero(truth), np.flatnonzero(~truth)

    def lineup(f):
        return rng.permutation(np.append(rng.choice(rest, OTHERS, replace=False), f))

    # how far somebody gets who always names the driver with the most orders (a tie counts in part)
    hits = []
    for f in rng.choice(fav, 20_000):
        ids = lineup(f)
        top = orders[ids] == orders[ids].max()
        hits.append(top[ids == f][0] / top.sum())

    out = []
    for f in rng.permutation(fav[breaks[fav] > 0])[:LINEUPS]:
        ids = lineup(f)
        # the order in which the skipped driver would have been faster by the median amount
        mine = np.flatnonzero(broken & (driver == f))
        late = [eta[k] - eta[start[order[k]]:end[order[k]]].min() for k in mine]
        o = order[mine[np.argsort(late)[(len(late) - 1) // 2]]]
        k = np.arange(start[o], end[o])
        k = k[np.argsort(eta[k])]
        out.append({"favourite": int(np.flatnonzero(ids == f)[0]), "orders": orders[ids].tolist(), "breaks": breaks[ids].tolist(),
                    "log": [{"eta": round(float(eta[j]), 1), "km": round(float(rows["km"][j]), 2), "won": bool(won[j])} for j in k]})
    return {"fleet": fleet, "drivers": n, "favoured": int(truth.sum()), "head_start_s": boost, "shifts": SHIFTS,
            "extra_orders_pct": round(100 * (orders[truth].mean() / orders[~truth].mean() - 1), 1),
            "most_orders_is_right_pct": round(100 * float(np.mean(hits)), 1),
            "log_found": int((accused & truth).sum()), "log_wrongly_accused": int((accused & ~truth).sum()), "lineups": out}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--fleet", default="balanced", choices=list(sim.FLEETS))
    ap.add_argument("--boost", type=int, default=15)
    ap.add_argument("--workers", type=int, default=8)
    ap.add_argument("--out", type=Path, default=ROOT / "demo/findings.json")
    a = ap.parse_args()
    f = favourites(a.fleet, a.boost, a.workers)
    a.out.write_text(json.dumps({"pay": pay(), "favourites": f}, separators=(",", ":")))
    print({k: v for k, v in f.items() if k != "lineups"}, a.out.stat().st_size, "bytes")


if __name__ == "__main__":
    main()
