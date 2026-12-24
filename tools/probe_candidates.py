"""Can the live ETA service tell nearby candidates apart?

Places N drivers uniformly in the load-test box, picks random pickups, sends
the 8 nearest drivers to /v1/eta/batch exactly as the matcher would, and
reports how often the model's best ETA is a tie and how often its choice
differs from "nearest driver".

Usage: python tools/probe_candidates.py --drivers 2000 --drivers 200 [--url http://localhost:8000]
"""

import argparse
import json
import math
import random
import urllib.request

BOX = (40.705, 40.79, -74.005, -73.955)  # same as loadtest/dispatch.js


def km(a, b):
    la1, lo1, la2, lo2 = map(math.radians, (*a, *b))
    h = math.sin((la2 - la1) / 2) ** 2 + math.cos(la1) * math.cos(la2) * math.sin((lo2 - lo1) / 2) ** 2
    return 2 * 6371.0088 * math.asin(math.sqrt(h))


def probe(url, n_drivers, n_requests=300, k=8, seed=1):
    rnd = random.Random(seed)
    pt = lambda: (rnd.uniform(BOX[0], BOX[1]), rnd.uniform(BOX[2], BOX[3]))
    drivers = [pt() for _ in range(n_drivers)]
    radius, distinct, ties, differs = [], 0, 0, 0
    for _ in range(n_requests):
        p = pt()
        cands = sorted(drivers, key=lambda d: km(d, p))[:k]
        radius.append(km(cands[-1], p))
        body = {"pickup": {"lat": p[0], "lon": p[1]}, "departure_time": "2024-03-12T18:00:00",
                "candidates": [{"id": str(i), "lat": c[0], "lon": c[1]} for i, c in enumerate(cands)]}
        req = urllib.request.Request(url + "/v1/eta/batch", json.dumps(body).encode(), {"Content-Type": "application/json"})
        etas = [e["eta_seconds"] for e in json.load(urllib.request.urlopen(req))["etas"]]
        best = min(etas)
        distinct += len(set(etas))
        ties += sum(e == best for e in etas) > 1
        differs += etas.index(best) != 0
    radius.sort()
    return {"drivers": n_drivers, "median_radius_m": round(radius[len(radius) // 2] * 1000),
            "distinct_etas_of_8": round(distinct / n_requests, 2),
            "best_is_tie_pct": round(100 * ties / n_requests, 1),
            "pick_differs_from_nearest_pct": round(100 * differs / n_requests, 1)}


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://localhost:8000")
    ap.add_argument("--drivers", type=int, action="append", required=True)
    ap.add_argument("--out")
    a = ap.parse_args()
    res = [probe(a.url, n) for n in a.drivers]
    print(json.dumps(res, indent=2))
    if a.out:
        open(a.out, "w").write(json.dumps(res, indent=2))
