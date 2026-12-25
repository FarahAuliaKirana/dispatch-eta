"""Check the decisions of the running matching service from its own log.

The service writes one "dispatch_decision" line per assigned ride with every
driver it considered. This applies the checks of audit_dispatch.py to them:

  rule       the chosen driver is never slower than a candidate who was passed
             over. One ride that breaks this is proof
  distances  drivers who win more often than their distance explains. It does not
             use the logged pickup times, so it still works if those were altered
  excuses    a candidate marked "taken" must have got another ride at about that
             time. Without one the driver may have gone offline, or the mark is
             an excuse for skipping somebody

It can only judge what is in the log. A driver who was never considered, or a
ride that was not logged, does not show up.

Usage:
  docker compose logs --no-log-prefix matching | python tools/audit_log.py
  python tools/audit_log.py --driver cab-12 matching.log
"""

from __future__ import annotations

import argparse
import json
import sys
from collections import defaultdict
from datetime import datetime

import numpy as np

import audit_dispatch as audit

EXCUSE_WINDOW_S = 10  # a batch may take a few seconds between search and claim


def read(lines) -> list[dict]:
    out = []
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue  # other output
        if isinstance(e, dict) and e.get("msg") == "dispatch_decision":
            out.append(e)
    return out


def to_rows(decisions: list[dict]) -> tuple[dict, list[str]]:
    """The rows audit_dispatch works on: the chosen driver and those passed over."""
    ids: dict[str, int] = {}
    rows = [(n, ids.setdefault(c["driver_id"], len(ids)), c["eta_s"], c["distance_km"], c["outcome"] == "chosen")
            for n, e in enumerate(decisions) for c in e["considered"] if c["outcome"] in ("chosen", "passed")]
    order, driver, eta, km, won = zip(*rows)
    return {"order": np.array(order), "driver": np.array(driver), "eta": np.array(eta, float),
            "km": np.array(km, float), "won": np.array(won)}, list(ids)


def broken_rule(decisions: list[dict]) -> list[tuple[dict, dict, dict]]:
    """(decision, chosen, fastest driver passed over) for every ride that breaks the rule."""
    out = []
    for e in decisions:
        won = next(c for c in e["considered"] if c["outcome"] == "chosen")
        best = min((c for c in e["considered"] if c["outcome"] == "passed"), key=lambda c: c["eta_s"], default=None)
        if best and best["eta_s"] < won["eta_s"] - 1e-6:
            out.append((e, won, best))
    return out


def unexplained(decisions: list[dict]) -> tuple[int, list[tuple[dict, dict]]]:
    """How many drivers were marked "taken", and the marks no other ride explains."""
    when = lambda e: datetime.fromisoformat(e["time"]).timestamp()
    rides = defaultdict(list)
    for e in decisions:
        for c in e["considered"]:
            if c["outcome"] == "chosen":
                rides[c["driver_id"]].append(when(e))
    marks = [(e, c) for e in decisions for c in e["considered"] if c["outcome"] == "taken"]
    return len(marks), [(e, c) for e, c in marks
                        if not any(abs(t - when(e)) <= EXCUSE_WINDOW_S for t in rides[c["driver_id"]])]


def report(decisions: list[dict], driver: str | None = None) -> str:
    rows, ids = to_rows(decisions)
    p = audit.by_distance(rows)
    n = len(ids)
    compared = np.bincount(rows["order"]) > 1
    batched = sum(bool(e["batch_id"]) for e in decisions)
    out = [f"{len(decisions):,} rides ({batched:,} from batches), {n:,} drivers; "
           f"{compared.sum():,} rides had somebody to compare with"]

    broken = broken_rule(decisions)
    out.append(f"rule       {'OK' if not broken else 'BROKEN'}: {len(broken)} rides went to a slower driver than one passed over" + (", by driver:" if broken else ""))
    by_driver = defaultdict(int)
    for _, won, _ in broken:
        by_driver[won["driver_id"]] += 1
    out += [f"             {d}: {k}" for d, k in sorted(by_driver.items(), key=lambda x: -x[1])[:10]]
    out += [f"             e.g. ride {e['ride_id']}: {w['driver_id']} at {w['eta_s']:.0f} s instead of {b['driver_id']} at {b['eta_s']:.0f} s"
            for e, w, b in broken[:3]]

    won = np.bincount(rows["driver"], rows["won"], n)
    expected = np.bincount(rows["driver"], p, n)
    accused = np.flatnonzero(audit.audit_distances(rows, p, n))
    out.append(f"distances  {'OK' if not len(accused) else 'CHECK'}: {len(accused)} drivers won more often than their distance explains")
    out += [f"             {ids[k]}: {won[k]:.0f} rides, {expected[k]:.1f} expected"
            for k in sorted(accused, key=lambda k: expected[k] - won[k])[:10]]

    marks, odd = unexplained(decisions)
    out.append(f"excuses    {'OK' if not odd else 'CHECK'}: {len(odd)} of {marks} drivers marked as taken have no other ride to show for it")
    out += [f"             ride {e['ride_id']}: {c['driver_id']}" for e, c in odd[:5]]

    if driver is not None:
        if driver not in ids:
            return "\n".join(out + [f"\n{driver} was never considered in this log: no rider asked nearby while this driver was free"])
        k = ids.index(driver)
        times = np.bincount(rows["driver"], minlength=n)
        out += ["", f"{driver}: {won[k]:.0f} rides, the average driver has {won.mean():.1f}",
                f"  considered {times[k]} times, average {times.mean():.1f}  (few: waiting where few riders ask, or busy)",
                f"  {expected[k]:.1f} rides expected from how far away the riders were, {won[k]:.0f} received"]
    return "\n".join(out)


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("log", nargs="?", type=argparse.FileType(encoding="utf-8"), default=sys.stdin)
    ap.add_argument("--driver", help="also explain how this driver did")
    a = ap.parse_args()
    decisions = read(a.log)
    if not decisions:
        sys.exit("no dispatch_decision lines in this log")
    print(report(decisions, a.driver))
    if broken_rule(decisions):
        sys.exit(1)


if __name__ == "__main__":
    main()
