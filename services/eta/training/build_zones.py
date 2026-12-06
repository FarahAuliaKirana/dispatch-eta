"""Compute a WGS84 centroid for every NYC TLC taxi zone.

TLC trip records since 2016 only carry pickup/dropoff zone IDs, so the ETA
model works on zone centroids. Input is the official taxi_zones shapefile
(EPSG:2263, NY State Plane, feet). Output is a small CSV that the service ships.

Usage: python build_zones.py <taxi_zones.zip> <taxi_zone_lookup.csv> <out.csv>
"""

import csv
import io
import sys
import zipfile

import shapefile  # pyshp
from pyproj import Transformer


def ring_centroid(points):
    """Area-weighted centroid of one polygon ring (shoelace formula)."""
    area2 = cx = cy = 0.0
    for (x0, y0), (x1, y1) in zip(points, points[1:] + points[:1]):
        cross = x0 * y1 - x1 * y0
        area2 += cross
        cx += (x0 + x1) * cross
        cy += (y0 + y1) * cross
    if area2 == 0:
        return 0.0, points[0][0], points[0][1]
    return abs(area2) / 2, cx / (3 * area2), cy / (3 * area2)


def shape_centroid(shape):
    parts = list(shape.parts) + [len(shape.points)]
    total = sx = sy = 0.0
    for start, end in zip(parts, parts[1:]):
        area, x, y = ring_centroid([tuple(p) for p in shape.points[start:end]])
        total += area
        sx += area * x
        sy += area * y
    return sx / total, sy / total


def main(zip_path, lookup_path, out_path):
    z = zipfile.ZipFile(zip_path)
    names = {n.rsplit(".", 1)[-1].lower(): n for n in z.namelist() if not n.startswith("__")}
    reader = shapefile.Reader(
        shp=io.BytesIO(z.read(names["shp"])),
        shx=io.BytesIO(z.read(names["shx"])),
        dbf=io.BytesIO(z.read(names["dbf"])),
    )
    to_wgs84 = Transformer.from_crs("EPSG:2263", "EPSG:4326", always_xy=True)
    fields = [f[0] for f in reader.fields[1:]]

    with open(lookup_path, newline="") as f:
        borough = {int(r["LocationID"]): r["Borough"] for r in csv.DictReader(f)}

    centroids = {}
    for rec in reader.iterShapeRecords():
        attrs = dict(zip(fields, rec.record))
        zone_id = int(attrs["LocationID"])
        if zone_id in centroids:  # a few zones appear twice in the shapefile; keep the first
            continue
        x, y = shape_centroid(rec.shape)
        lon, lat = to_wgs84.transform(x, y)
        centroids[zone_id] = (round(lat, 6), round(lon, 6), attrs["zone"], borough.get(zone_id, ""))

    with open(out_path, "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["zone_id", "lat", "lon", "zone", "borough"])
        for zone_id in sorted(centroids):
            w.writerow([zone_id, *centroids[zone_id]])
    print(f"wrote {len(centroids)} zones to {out_path}")


if __name__ == "__main__":
    main(*sys.argv[1:4])
