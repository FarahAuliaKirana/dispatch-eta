"""Feature construction shared by training and serving.

Both paths call `build_features`, so the model sees the same columns in the
same order at train time and at request time.

v2 works on raw coordinates. v1 snapped every point to one of 263 taxi-zone
centroids, which made drivers a few hundred metres apart indistinguishable
(see README, "What v1 got wrong").
"""

from __future__ import annotations

import csv
import math
from dataclasses import dataclass
from pathlib import Path

import numpy as np

EARTH_RADIUS_KM = 6371.0088

# Local flat projection around Midtown; error is well under 1% inside NYC.
REF_LAT, REF_LON = 40.75, -73.98
KM_PER_DEG_LAT = 111.2
KM_PER_DEG_LON = 111.2 * math.cos(math.radians(REF_LAT))
# Manhattan's street grid is rotated about 29 degrees from true north.
GRID_ANGLE = math.radians(29.0)

FEATURE_COLUMNS = [
    "pu_lat",
    "pu_lon",
    "do_lat",
    "do_lon",
    "pu_grid_x",
    "pu_grid_y",
    "do_grid_x",
    "do_grid_y",
    "haversine_km",
    "manhattan_km",
    "grid_l1_km",
    "bearing_sin",
    "bearing_cos",
    "hour",
    "dow",
    "is_weekend",
    "hour_sin",
    "hour_cos",
]


def haversine_km(lat1, lon1, lat2, lon2):
    """Great-circle distance; works on scalars and numpy arrays."""
    lat1, lon1, lat2, lon2 = map(np.radians, (lat1, lon1, lat2, lon2))
    a = np.sin((lat2 - lat1) / 2) ** 2 + np.cos(lat1) * np.cos(lat2) * np.sin((lon2 - lon1) / 2) ** 2
    return 2 * EARTH_RADIUS_KM * np.arcsin(np.sqrt(a))


def to_grid(lat, lon):
    """Kilometres along Manhattan's avenues (y) and streets (x)."""
    x = (np.asarray(lon, dtype=float) - REF_LON) * KM_PER_DEG_LON
    y = (np.asarray(lat, dtype=float) - REF_LAT) * KM_PER_DEG_LAT
    c, s = math.cos(GRID_ANGLE), math.sin(GRID_ANGLE)
    return x * c - y * s, x * s + y * c


@dataclass(frozen=True)
class Zone:
    zone_id: int
    lat: float
    lon: float


class ZoneIndex:
    """Taxi-zone centroids, used only to decide whether a point is inside NYC coverage."""

    def __init__(self, zones: list[Zone]):
        self.zones = zones
        self.by_id = {z.zone_id: z for z in zones}
        self._ids = np.array([z.zone_id for z in zones])
        self._lat = np.array([z.lat for z in zones])
        self._lon = np.array([z.lon for z in zones])

    @classmethod
    def from_csv(cls, path: str | Path) -> "ZoneIndex":
        with open(path, newline="") as f:
            zones = [Zone(int(r["zone_id"]), float(r["lat"]), float(r["lon"])) for r in csv.DictReader(f)]
        return cls(zones)

    def nearest(self, lat: float, lon: float) -> tuple[Zone, float]:
        """Return the closest zone centroid and its distance in km."""
        d = haversine_km(lat, lon, self._lat, self._lon)
        i = int(np.argmin(d))
        return self.by_id[int(self._ids[i])], float(d[i])

    def distance_km(self, lat: np.ndarray, lon: np.ndarray) -> np.ndarray:
        """Distance from each point to its nearest centroid, all points at once."""
        return haversine_km(lat[:, None], lon[:, None], self._lat[None, :], self._lon[None, :]).min(axis=1)


def build_features(pu_lat, pu_lon, do_lat, do_lon, hour, dow) -> dict[str, np.ndarray]:
    """Vectorised feature build. All inputs are equal-length arrays (or scalars)."""
    pu_lat, pu_lon, do_lat, do_lon = (np.asarray(v, dtype=float) for v in (pu_lat, pu_lon, do_lat, do_lon))
    hour = np.asarray(hour, dtype=float)
    dow = np.asarray(dow, dtype=float)
    dx = (do_lon - pu_lon) * KM_PER_DEG_LON
    dy = (do_lat - pu_lat) * KM_PER_DEG_LAT
    pgx, pgy = to_grid(pu_lat, pu_lon)
    dgx, dgy = to_grid(do_lat, do_lon)
    bearing = np.arctan2(dx, dy)
    return {
        "pu_lat": pu_lat,
        "pu_lon": pu_lon,
        "do_lat": do_lat,
        "do_lon": do_lon,
        "pu_grid_x": pgx,
        "pu_grid_y": pgy,
        "do_grid_x": dgx,
        "do_grid_y": dgy,
        "haversine_km": haversine_km(pu_lat, pu_lon, do_lat, do_lon),
        "manhattan_km": np.abs(dx) + np.abs(dy),
        "grid_l1_km": np.abs(dgx - pgx) + np.abs(dgy - pgy),
        "bearing_sin": np.sin(bearing),
        "bearing_cos": np.cos(bearing),
        "hour": hour,
        "dow": dow,
        "is_weekend": (dow >= 5).astype(float),
        "hour_sin": np.sin(2 * np.pi * hour / 24),
        "hour_cos": np.cos(2 * np.pi * hour / 24),
    }


def heuristic_eta_seconds(distance_km, speed_kmh: float, min_seconds: float = 60.0):
    """Straight-line fallback: haversine distance at a fixed effective speed."""
    return np.maximum(np.asarray(distance_km, dtype=float) / speed_kmh * 3600.0, min_seconds)


# Only 2.6% of taxi trips are shorter than this, and they are odd ones: the
# median trip of 100-200 m lasts longer than one of 300-500 m. Trained on them,
# the model gave a driver 20 m from the rider 351 s and one 800 m away 325 s.
SHORT_LEG_KM = 0.5


def stretch_short_legs(pu_lat, pu_lon, do_lat, do_lon):
    """Move origins closer than SHORT_LEG_KM straight back to that distance.

    Returns the origins and the factor (distance / SHORT_LEG_KM, at most 1) that
    scales the prediction back down, so ETA goes to zero with distance, keeps
    the model's view of direction and hour, and is continuous at the boundary.
    """
    pu_lat, pu_lon, do_lat, do_lon = (np.asarray(v, dtype=float) for v in (pu_lat, pu_lon, do_lat, do_lon))
    d = haversine_km(pu_lat, pu_lon, do_lat, do_lon)
    same = d < 1e-3  # under a metre there is no direction; use north
    f = np.maximum(SHORT_LEG_KM / np.maximum(d, 1e-3), 1.0)
    lat = np.where(same, do_lat + SHORT_LEG_KM / KM_PER_DEG_LAT, do_lat + (pu_lat - do_lat) * f)
    lon = np.where(same, do_lon, do_lon + (pu_lon - do_lon) * f)
    return lat, lon, np.minimum(d / SHORT_LEG_KM, 1.0)


def predict_seconds(model, pu_lat, pu_lon, do_lat, do_lon, hour, dow) -> np.ndarray:
    """Travel time as served. Training evaluation calls this too, so the
    reported metrics are for what the matcher gets, not for the bare model."""
    lat, lon, scale = stretch_short_legs(pu_lat, pu_lon, do_lat, do_lon)
    f = build_features(lat, lon, do_lat, do_lon, hour, dow)
    # A plain ndarray skips pandas' column validation (~1 ms of a ~2.5 ms
    # predict). Column order is guaranteed by the FEATURE_COLUMNS check in
    # EtaModel.__init__, so the validation adds nothing here.
    X = np.column_stack([f[c] for c in FEATURE_COLUMNS])
    return np.expm1(model.predict(X)) * scale


def p90_multiplier(pred: np.ndarray, bands: list[dict]) -> np.ndarray:
    """Split-conformal p90: actual/predicted at the 90th percentile, per band of
    predicted ETA (fitted on the validation month by training/train.py)."""
    out = np.empty(len(pred))
    for b in bands:
        hi = np.inf if b["max_s"] is None else b["max_s"]
        out[(pred >= b["min_s"]) & (pred < hi)] = b["multiplier"]
    return out
