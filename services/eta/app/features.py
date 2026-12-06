"""Feature construction shared by training and serving.

Both paths call `build_features`, so the model sees the same columns in the
same order at train time and at request time.
"""

from __future__ import annotations

import csv
import math
from dataclasses import dataclass
from pathlib import Path

import numpy as np

EARTH_RADIUS_KM = 6371.0088

FEATURE_COLUMNS = [
    "pu_lat",
    "pu_lon",
    "do_lat",
    "do_lon",
    "haversine_km",
    "manhattan_km",
    "bearing_sin",
    "bearing_cos",
    "same_zone",
    "hour",
    "dow",
    "is_weekend",
    "hour_sin",
    "hour_cos",
    "pu_zone",
    "do_zone",
]


def haversine_km(lat1, lon1, lat2, lon2):
    """Great-circle distance; works on scalars and numpy arrays."""
    lat1, lon1, lat2, lon2 = map(np.radians, (lat1, lon1, lat2, lon2))
    a = np.sin((lat2 - lat1) / 2) ** 2 + np.cos(lat1) * np.cos(lat2) * np.sin((lon2 - lon1) / 2) ** 2
    return 2 * EARTH_RADIUS_KM * np.arcsin(np.sqrt(a))


@dataclass(frozen=True)
class Zone:
    zone_id: int
    lat: float
    lon: float


class ZoneIndex:
    """Zone centroids plus nearest-centroid lookup for raw coordinates."""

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


def build_features(pu_lat, pu_lon, do_lat, do_lon, pu_zone, do_zone, hour, dow) -> dict[str, np.ndarray]:
    """Vectorised feature build. All inputs are equal-length arrays (or scalars)."""
    pu_lat, pu_lon, do_lat, do_lon = (np.asarray(v, dtype=float) for v in (pu_lat, pu_lon, do_lat, do_lon))
    hour = np.asarray(hour, dtype=float)
    dow = np.asarray(dow, dtype=float)
    hav = haversine_km(pu_lat, pu_lon, do_lat, do_lon)
    # L1 distance on a local flat projection: closer to street-grid travel than haversine
    km_per_deg_lat = 111.2
    km_per_deg_lon = 111.2 * math.cos(math.radians(40.73))
    man = np.abs(do_lat - pu_lat) * km_per_deg_lat + np.abs(do_lon - pu_lon) * km_per_deg_lon
    bearing = np.arctan2((do_lon - pu_lon) * km_per_deg_lon, (do_lat - pu_lat) * km_per_deg_lat)
    return {
        "pu_lat": pu_lat,
        "pu_lon": pu_lon,
        "do_lat": do_lat,
        "do_lon": do_lon,
        "haversine_km": hav,
        "manhattan_km": man,
        "bearing_sin": np.sin(bearing),
        "bearing_cos": np.cos(bearing),
        "same_zone": (np.asarray(pu_zone) == np.asarray(do_zone)).astype(float),
        "hour": hour,
        "dow": dow,
        "is_weekend": (dow >= 5).astype(float),
        "hour_sin": np.sin(2 * np.pi * hour / 24),
        "hour_cos": np.cos(2 * np.pi * hour / 24),
        "pu_zone": np.asarray(pu_zone, dtype=float),
        "do_zone": np.asarray(do_zone, dtype=float),
    }


def heuristic_eta_seconds(distance_km, speed_kmh: float, min_seconds: float = 60.0):
    """Straight-line fallback: haversine distance at a fixed effective speed."""
    return np.maximum(np.asarray(distance_km, dtype=float) / speed_kmh * 3600.0, min_seconds)
