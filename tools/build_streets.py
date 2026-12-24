"""Turn an Overpass JSON export of streets into the road graph the demo drives on.

Query (https://overpass-api.de/api/interpreter):
  [out:json][timeout:50];
  way["highway"~"^(primary|secondary|tertiary|residential|unclassified|trunk)$"]
    (40.728,-74.012,40.775,-73.962);
  out geom;

Usage: python tools/build_streets.py osm.json demo/streets.json
"""

import json
import sys
from collections import defaultdict


def reach(start, graph):
    seen, stack = {start}, [start]
    while stack:
        for v in graph[stack.pop()]:
            if v not in seen:
                seen.add(v)
                stack.append(v)
    return seen


def drivable(tags):
    """Streets a cab can use and a map can show: no tunnels, no closed roads."""
    hidden = tags.get("tunnel", "no") != "no" or tags.get("covered", "no") != "no"
    closed = {"no", "private"} & {tags.get("access"), tags.get("motor_vehicle")}
    return not hidden and not closed


def main(src, dst):
    ways = [e for e in json.load(open(src, encoding="utf-8"))["elements"]
            if e["type"] == "way" and drivable(e["tags"])]
    out, back, pos = defaultdict(set), defaultdict(set), {}
    for w in ways:
        for n, p in zip(w["nodes"], w["geometry"]):
            pos[n] = [round(p["lat"], 5), round(p["lon"], 5)]
        oneway = w["tags"].get("oneway")
        for a, b in zip(w["nodes"], w["nodes"][1:]):
            if oneway != "-1":
                out[a].add(b)
                back[b].add(a)
            if oneway != "yes":
                out[b].add(a)
                back[a].add(b)
    # keep the largest strongly connected part, so a cab can always get anywhere
    best = set()
    for s in list(pos)[::50]:
        if s not in best:
            part = reach(s, out) & reach(s, back)
            best = max(best, part, key=len)
    # drop dead ends, where a cab could only turn on the spot
    while ends := [n for n in best if len((out[n] | back[n]) & best) < 2]:
        best -= set(ends)
    ids = {n: i for i, n in enumerate(sorted(best))}
    # the same streets as lines, so the page draws exactly what the cabs drive on
    roads = {"major": [], "minor": [], "twoway": []}
    for w in ways:
        kind = "major" if w["tags"]["highway"] in ("trunk", "primary", "secondary") else "minor"
        if w["tags"].get("oneway") not in ("yes", "-1"):
            kind = "twoway"  # drawn wide enough for a cab in each direction
        line = []
        for n in [*w["nodes"], None]:
            if n in ids:
                line.append(ids[n])
                continue
            if len(line) > 1:
                roads[kind].append(line)
            line = []
    json.dump({
        "attribution": "© OpenStreetMap contributors, ODbL",
        "nodes": [pos[n] for n in ids],
        "next": [sorted(ids[b] for b in out[n] if b in ids and b != n) for n in ids],
        "roads": roads,
    }, open(dst, "w", encoding="utf-8"), separators=(",", ":"), ensure_ascii=False)
    print(f"{len(ids)} of {len(pos)} nodes kept")


if __name__ == "__main__":
    main(*sys.argv[1:3])
