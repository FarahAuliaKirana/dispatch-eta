"""Model loading and prediction."""

from __future__ import annotations

import hashlib
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path

import joblib
import numpy as np

from .features import FEATURE_COLUMNS, ZoneIndex, haversine_km, p90_multiplier, predict_seconds


class OutOfCoverage(ValueError):
    """A point is too far from NYC for the model to be trusted."""


@dataclass
class Prediction:
    eta_seconds: float
    eta_p90_seconds: float | None
    distance_km: float


class EtaModel:
    def __init__(self, model_dir: str | Path, max_coverage_km: float = 5.0):
        model_dir = Path(model_dir)
        path = model_dir / "eta_model.joblib"
        bundle = joblib.load(path)
        if bundle["features"] != FEATURE_COLUMNS:
            raise RuntimeError("model was trained with a different feature list")
        self.model = bundle["model"]
        self.heuristic_speed_kmh = float(bundle["heuristic_speed_kmh"])
        self.p90_bands = bundle.get("p90_bands")
        self.version = hashlib.sha256(path.read_bytes()).hexdigest()[:12]
        self.coverage = ZoneIndex.from_csv(model_dir / "zone_centroids.csv")
        self.max_coverage_km = max_coverage_km

    def _check_coverage(self, points: np.ndarray) -> None:
        dist = self.coverage.distance_km(points[:, 0], points[:, 1])
        i = int(np.argmax(dist))
        if dist[i] > self.max_coverage_km:
            raise OutOfCoverage(f"({points[i, 0]:.5f}, {points[i, 1]:.5f}) is {dist[i]:.1f} km from the nearest NYC taxi zone")

    def _seconds(self, arr: np.ndarray, when: datetime) -> tuple[np.ndarray, np.ndarray | None]:
        n = len(arr)
        hour, dow = np.full(n, when.hour), np.full(n, when.weekday())
        seconds = predict_seconds(self.model, arr[:, 0], arr[:, 1], arr[:, 2], arr[:, 3], hour, dow)
        return seconds, seconds * p90_multiplier(seconds, self.p90_bands) if self.p90_bands else None

    def predict_pairs(self, pairs: list[tuple[float, float, float, float]], when: datetime
                      ) -> tuple[list[float | None], list[float | None]]:
        """ETA and p90 per pair. Pairs come from many riders, so one that is out
        of coverage gives None instead of failing the others."""
        arr = np.asarray(pairs, dtype=float)
        points, inverse = np.unique(arr.reshape(-1, 2), axis=0, return_inverse=True)
        far = self.coverage.distance_km(points[:, 0], points[:, 1]) > self.max_coverage_km
        ok = ~far[inverse.reshape(-1, 2)].any(axis=1)
        eta: list[float | None] = [None] * len(arr)
        p90 = list(eta)
        if ok.any():
            seconds, upper = self._seconds(arr[ok], when)
            for j, i in enumerate(np.flatnonzero(ok)):
                eta[i] = round(float(seconds[j]), 1)
                p90[i] = None if upper is None else round(float(upper[j]), 1)
        return eta, p90

    def predict(self, pairs: list[tuple[float, float, float, float]], when: datetime) -> list[Prediction]:
        """pairs: (origin_lat, origin_lon, dest_lat, dest_lon). `when` is local NYC time."""
        arr = np.asarray(pairs, dtype=float)
        # every candidate shares one pickup, so check each distinct point once
        self._check_coverage(np.unique(arr.reshape(-1, 2), axis=0))
        seconds, p90 = self._seconds(arr, when)
        if p90 is None:
            p90 = [None] * len(arr)
        km = haversine_km(arr[:, 0], arr[:, 1], arr[:, 2], arr[:, 3])
        return [Prediction(float(s), None if q is None else float(q), float(k)) for s, q, k in zip(seconds, p90, km)]
