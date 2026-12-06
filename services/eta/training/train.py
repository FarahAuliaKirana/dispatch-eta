"""Train and evaluate the ETA model with an out-of-time split.

    Jan 2024 -> train, Feb 2024 -> validation (pick hyper-parameters),
    then refit on Jan+Feb and report once on Mar 2024 (never seen before).

Target: trip duration in seconds, modelled as log1p(seconds).
Baseline: the same haversine-at-fixed-speed heuristic the matching service
uses as its fallback, with the speed fitted on the training month.

Usage: python train.py --data ../../../data/raw --out ../model
"""

from __future__ import annotations

import argparse
import json
import sys
import time
from pathlib import Path

import joblib
import numpy as np
import pandas as pd
import sklearn
from sklearn.ensemble import HistGradientBoostingRegressor

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from app.features import FEATURE_COLUMNS, ZoneIndex, build_features, haversine_km, heuristic_eta_seconds  # noqa: E402

MIN_SECONDS, MAX_SECONDS = 60, 3 * 3600
MAX_SPEED_KMH = 100
PREDICT_BUDGET_MS = 5.0  # per batch of 8 candidates, measured in-process


def predict_ms(model, X: pd.DataFrame, reps: int = 300) -> float:
    for _ in range(20):
        model.predict(X)
    t0 = time.perf_counter()
    for _ in range(reps):
        model.predict(X)
    return (time.perf_counter() - t0) / reps * 1000


def load_month(path: Path, zones: ZoneIndex, year: int, month: int) -> pd.DataFrame:
    cols = ["tpep_pickup_datetime", "tpep_dropoff_datetime", "PULocationID", "DOLocationID"]
    df = pd.read_parquet(path, columns=cols)
    n_raw = len(df)
    df = df[(df.tpep_pickup_datetime.dt.year == year) & (df.tpep_pickup_datetime.dt.month == month)]
    df = df[df.PULocationID.isin(zones.by_id) & df.DOLocationID.isin(zones.by_id)]
    secs = (df.tpep_dropoff_datetime - df.tpep_pickup_datetime).dt.total_seconds()
    df = df.assign(duration_s=secs)
    df = df[(df.duration_s >= MIN_SECONDS) & (df.duration_s <= MAX_SECONDS)]

    lat = {z.zone_id: z.lat for z in zones.zones}
    lon = {z.zone_id: z.lon for z in zones.zones}
    df = df.assign(
        pu_lat=df.PULocationID.map(lat),
        pu_lon=df.PULocationID.map(lon),
        do_lat=df.DOLocationID.map(lat),
        do_lon=df.DOLocationID.map(lon),
        hour=df.tpep_pickup_datetime.dt.hour,
        dow=df.tpep_pickup_datetime.dt.day_of_week,
    )
    hav = haversine_km(df.pu_lat.values, df.pu_lon.values, df.do_lat.values, df.do_lon.values)
    df = df[hav / (df.duration_s.values / 3600) <= MAX_SPEED_KMH]
    print(f"{path.name}: {n_raw:,} raw -> {len(df):,} clean", flush=True)
    return df.reset_index(drop=True)


def features(df: pd.DataFrame) -> pd.DataFrame:
    f = build_features(
        df.pu_lat.values, df.pu_lon.values, df.do_lat.values, df.do_lon.values,
        df.PULocationID.values, df.DOLocationID.values, df.hour.values, df.dow.values,
    )
    return pd.DataFrame(f)[FEATURE_COLUMNS]


def fit_heuristic_speed(df: pd.DataFrame) -> float:
    """Effective straight-line speed (km/h) that minimises absolute error on cross-zone trips."""
    cross = df[df.PULocationID != df.DOLocationID]
    hav = haversine_km(cross.pu_lat.values, cross.pu_lon.values, cross.do_lat.values, cross.do_lon.values)
    speeds = hav / (cross.duration_s.values / 3600)
    return float(np.median(speeds))


def metrics(y_true: np.ndarray, y_pred: np.ndarray) -> dict:
    err = np.abs(y_true - y_pred)
    return {
        "mae_s": round(float(err.mean()), 1),
        "median_ae_s": round(float(np.median(err)), 1),
        "p90_ae_s": round(float(np.percentile(err, 90)), 1),
        "mape_pct": round(float((err / y_true).mean() * 100), 1),
        "within_2min_pct": round(float((err <= 120).mean() * 100), 1),
        "n": int(len(y_true)),
    }


def evaluate(model, speed_kmh: float, df: pd.DataFrame) -> dict:
    X = features(df)
    y = df.duration_s.values
    pred_model = np.expm1(model.predict(X))
    pred_heur = heuristic_eta_seconds(X.haversine_km.values, speed_kmh)
    cross = (df.PULocationID != df.DOLocationID).values
    return {
        "model": metrics(y, pred_model),
        "heuristic": metrics(y, pred_heur),
        "model_cross_zone": metrics(y[cross], pred_model[cross]),
        "heuristic_cross_zone": metrics(y[cross], pred_heur[cross]),
    }


def make_model(max_iter: int, lr: float, leaves: int) -> HistGradientBoostingRegressor:
    return HistGradientBoostingRegressor(
        max_iter=max_iter, learning_rate=lr, max_leaf_nodes=leaves,
        min_samples_leaf=200, l2_regularization=1.0, random_state=42,
    )


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args()
    zones = ZoneIndex.from_csv(args.out / "zone_centroids.csv")

    jan = load_month(args.data / "yellow_tripdata_2024-01.parquet", zones, 2024, 1)
    feb = load_month(args.data / "yellow_tripdata_2024-02.parquet", zones, 2024, 2)
    mar = load_month(args.data / "yellow_tripdata_2024-03.parquet", zones, 2024, 3)

    # 1) select hyper-parameters on Feb, training on Jan only
    X_jan, y_jan = features(jan), np.log1p(jan.duration_s.values)
    speed_jan = fit_heuristic_speed(jan)
    # Latency is part of the selection: the matcher calls this service on the
    # request path with a 150 ms budget, and HistGradientBoosting predict()
    # time grows with the number of trees, not the number of rows.
    grid = [(100, 0.2, 255), (150, 0.15, 255), (300, 0.1, 63), (300, 0.1, 255), (600, 0.05, 255)]
    batch8 = features(feb.iloc[:8])
    search = []
    for max_iter, lr, leaves in grid:
        t0 = time.time()
        m = make_model(max_iter, lr, leaves).fit(X_jan, y_jan)
        fit_s = time.time() - t0
        val = evaluate(m, speed_jan, feb)
        search.append({"max_iter": max_iter, "learning_rate": lr, "max_leaf_nodes": leaves,
                       "val_mae_s": val["model"]["mae_s"], "predict_8_rows_ms": round(predict_ms(m, batch8), 2),
                       "fit_s": round(fit_s, 1)})
        print("val", search[-1], flush=True)
    within_budget = [r for r in search if r["predict_8_rows_ms"] <= PREDICT_BUDGET_MS] or search
    best = min(within_budget, key=lambda r: r["val_mae_s"])
    print("chosen", best, flush=True)

    # 2) refit on Jan+Feb with the chosen settings, report once on Mar
    trainval = pd.concat([jan, feb], ignore_index=True)
    speed = fit_heuristic_speed(trainval)
    t0 = time.time()
    model = make_model(best["max_iter"], best["learning_rate"], best["max_leaf_nodes"]).fit(
        features(trainval), np.log1p(trainval.duration_s.values)
    )
    fit_s = time.time() - t0
    test = evaluate(model, speed, mar)
    print("test", json.dumps(test, indent=2), flush=True)

    single_ms = predict_ms(model, features(mar.iloc[:8]))

    args.out.mkdir(parents=True, exist_ok=True)
    joblib.dump({"model": model, "features": FEATURE_COLUMNS, "heuristic_speed_kmh": speed},
                args.out / "eta_model.joblib", compress=3)
    report = {
        "split": {"train": "2024-01", "validation": "2024-02", "refit": "2024-01..02", "test": "2024-03"},
        "rows": {"train": len(jan), "validation": len(feb), "test": len(mar)},
        "filters": {"min_s": MIN_SECONDS, "max_s": MAX_SECONDS, "max_straight_line_kmh": MAX_SPEED_KMH},
        "search": search,
        "chosen": best,
        "refit_seconds": round(fit_s, 1),
        "heuristic_speed_kmh": round(speed, 2),
        "test": test,
        "predict_budget_ms": PREDICT_BUDGET_MS,
        "predict_8_rows_ms": round(single_ms, 3),
        "sklearn": sklearn.__version__,
    }
    (args.out / "metrics.json").write_text(json.dumps(report, indent=2))
    print(f"saved model; heuristic speed {speed:.2f} km/h; predict(8 rows) {single_ms:.2f} ms")


if __name__ == "__main__":
    main()
