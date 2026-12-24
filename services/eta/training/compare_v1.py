"""Score the v1 zone-centroid model on the v2 test set, on the same pairs.

v1 (commit 68bb467) snapped every coordinate to its nearest taxi-zone
centroid. Here the Mar 2015 test trips are snapped the same way so both
models answer exactly the same questions.

Usage:
  git show 68bb467:services/eta/model/eta_model.joblib > ../../data/v1_eta_model.joblib
  python compare_v1.py --data ../../data/raw/nyc2015 --v1 ../../data/v1_eta_model.joblib --v2 model
"""

from __future__ import annotations

import argparse
import json
import math
import sys
from pathlib import Path

import joblib
import numpy as np
import pandas as pd

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
sys.path.insert(0, str(Path(__file__).resolve().parent))
from app.features import ZoneIndex, haversine_km  # noqa: E402
from train import SHORT_TRIP_KM, load_month, metrics, pairs_for_ranking, pairwise, predict_df  # noqa: E402

V1_COLUMNS = ["pu_lat", "pu_lon", "do_lat", "do_lon", "haversine_km", "manhattan_km", "bearing_sin", "bearing_cos",
              "same_zone", "hour", "dow", "is_weekend", "hour_sin", "hour_cos", "pu_zone", "do_zone"]


def v1_features(zones: ZoneIndex, df: pd.DataFrame) -> np.ndarray:
    """The v1 feature build, verbatim in behaviour: snap, then featurise centroids."""
    ids, lats, lons = zones._ids, zones._lat, zones._lon

    def snap(lat, lon):
        out = np.empty(len(lat), int)
        for s in range(0, len(lat), 20000):  # chunk to bound memory
            d = haversine_km(lat[s:s + 20000, None], lon[s:s + 20000, None], lats[None, :], lons[None, :])
            out[s:s + 20000] = np.argmin(d, axis=1)
        return out

    pi, di = snap(df.pu_lat.values, df.pu_lon.values), snap(df.do_lat.values, df.do_lon.values)
    pu_lat, pu_lon, do_lat, do_lon = lats[pi], lons[pi], lats[di], lons[di]
    kmlat, kmlon = 111.2, 111.2 * math.cos(math.radians(40.73))
    bearing = np.arctan2((do_lon - pu_lon) * kmlon, (do_lat - pu_lat) * kmlat)
    hour, dow = df.hour.values.astype(float), df.dow.values.astype(float)
    f = {
        "pu_lat": pu_lat, "pu_lon": pu_lon, "do_lat": do_lat, "do_lon": do_lon,
        "haversine_km": haversine_km(pu_lat, pu_lon, do_lat, do_lon),
        "manhattan_km": np.abs(do_lat - pu_lat) * kmlat + np.abs(do_lon - pu_lon) * kmlon,
        "bearing_sin": np.sin(bearing), "bearing_cos": np.cos(bearing),
        "same_zone": (pi == di).astype(float), "hour": hour, "dow": dow, "is_weekend": (dow >= 5).astype(float),
        "hour_sin": np.sin(2 * np.pi * hour / 24), "hour_cos": np.cos(2 * np.pi * hour / 24),
        "pu_zone": ids[pi].astype(float), "do_zone": ids[di].astype(float),
    }
    return np.column_stack([f[c] for c in V1_COLUMNS])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--v1", type=Path, required=True)
    ap.add_argument("--v2", type=Path, required=True)
    args = ap.parse_args()

    mar = load_month(args.data / "2015-03.csv", 2015, 3)
    y = mar.duration_s.values
    zones = ZoneIndex.from_csv(args.v2 / "zone_centroids.csv")
    v1 = joblib.load(args.v1)
    v2 = joblib.load(args.v2 / "eta_model.joblib")
    assert v1["features"] == V1_COLUMNS
    p1 = np.expm1(v1["model"].predict(v1_features(zones, mar)))
    p2 = predict_df(v2["model"], mar)
    short = mar.hav_km.values <= SHORT_TRIP_KM

    out = {"test": "2015-03", "note": "v1 was trained on 2024 data, so part of its gap is the year shift"}
    for name, mask in (("all_trips", np.ones(len(mar), bool)), ("short_trips", short)):
        out[name] = {"v1_zone": metrics(y[mask], p1[mask]), "v2_coordinates": metrics(y[mask], p2[mask])}
    for name, cap in (("pairwise_all", None), ("pairwise_short", SHORT_TRIP_KM)):
        pr = pairs_for_ranking(mar, cap)
        out[name] = {"v1_zone": pairwise(pr, y, p1), "v2_coordinates": pairwise(pr, y, p2)}
    print(json.dumps(out, indent=2))
    (args.v2 / "v1_vs_v2.json").write_text(json.dumps(out, indent=2))


if __name__ == "__main__":
    main()
