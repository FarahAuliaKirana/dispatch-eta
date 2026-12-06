"""Model loading and prediction."""

from __future__ import annotations

import hashlib
import warnings
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path

import joblib
import numpy as np

from .features import FEATURE_COLUMNS, ZoneIndex, build_features, haversine_km


class OutOfCoverage(ValueError):
    """A point is too far from every known zone for the model to be trusted."""


@dataclass
class Prediction:
    eta_seconds: float
    distance_km: float
    origin_zone: int
    destination_zone: int


class EtaModel:
    def __init__(self, model_dir: str | Path, max_snap_km: float = 5.0):
        model_dir = Path(model_dir)
        path = model_dir / "eta_model.joblib"
        bundle = joblib.load(path)
        if bundle["features"] != FEATURE_COLUMNS:
            raise RuntimeError("model was trained with a different feature list")
        self.model = bundle["model"]
        self.heuristic_speed_kmh = float(bundle["heuristic_speed_kmh"])
        self.version = hashlib.sha256(path.read_bytes()).hexdigest()[:12]
        self.zones = ZoneIndex.from_csv(model_dir / "zone_centroids.csv")
        self.max_snap_km = max_snap_km

    def _snap(self, lat: float, lon: float):
        zone, dist = self.zones.nearest(lat, lon)
        if dist > self.max_snap_km:
            raise OutOfCoverage(f"({lat:.5f}, {lon:.5f}) is {dist:.1f} km from the nearest zone")
        return zone

    def predict(self, pairs: list[tuple[float, float, float, float]], when: datetime) -> list[Prediction]:
        """pairs: (origin_lat, origin_lon, dest_lat, dest_lon). `when` is local NYC time."""
        snapped = [(self._snap(a, b), self._snap(c, d)) for a, b, c, d in pairs]
        n = len(pairs)
        feats = build_features(
            [o.lat for o, _ in snapped], [o.lon for o, _ in snapped],
            [d.lat for _, d in snapped], [d.lon for _, d in snapped],
            [o.zone_id for o, _ in snapped], [d.zone_id for _, d in snapped],
            np.full(n, when.hour), np.full(n, when.weekday()),
        )
        # A plain ndarray skips pandas' column validation (~1 ms of a ~2.5 ms
        # predict). Column order is guaranteed by the FEATURE_COLUMNS check in
        # __init__, so the validation adds nothing here.
        X = np.column_stack([feats[c] for c in FEATURE_COLUMNS])
        with warnings.catch_warnings():
            warnings.filterwarnings("ignore", message="X does not have valid feature names")
            seconds = np.expm1(self.model.predict(X))
        raw_km = haversine_km(
            np.array([p[0] for p in pairs]), np.array([p[1] for p in pairs]),
            np.array([p[2] for p in pairs]), np.array([p[3] for p in pairs]),
        )
        return [
            Prediction(float(s), float(km), o.zone_id, d.zone_id)
            for s, km, (o, d) in zip(seconds, raw_km, snapped)
        ]
