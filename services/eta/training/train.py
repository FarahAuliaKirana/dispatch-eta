"""Train and evaluate the coordinate-level ETA model (v2) with an out-of-time split.

    Jan 2015 -> train, Feb 2015 -> validation (pick hyper-parameters),
    then refit on Jan+Feb and report once on Mar 2015 (never seen before).

Why 2015: TLC records from 2016 on carry only zone IDs; 2015 is the last
full year published with pickup/dropoff coordinates (see download_2015.py).

Besides trip-level error, this reports what the matcher actually needs:
given two trips to the same place at the same time, does the model put
them in the right order? (`pairwise`, below.)

Usage: python train.py --data ../../../data/raw/nyc2015 --out ../model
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
from threadpoolctl import threadpool_limits

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from app.features import FEATURE_COLUMNS, SHORT_LEG_KM, build_features, haversine_km, heuristic_eta_seconds, p90_multiplier, predict_seconds, to_grid  # noqa: E402

MIN_SECONDS, MAX_SECONDS = 60, 3 * 3600
MAX_SPEED_KMH = 100
MIN_KM = 0.1
NYC_BBOX = (40.49, 40.92, -74.27, -73.68)
SHORT_TRIP_KM = 3.0  # pickup legs are short; report this slice separately
PREDICT_BUDGET_MS = 5.0  # per batch of 8 candidates, one thread, measured in-process
MAE_TOLERANCE = 0.01  # accept up to 1% more validation error for a faster model


def predict_ms(model, X: np.ndarray, reps: int = 300) -> float:
    """Median predict() time on one thread, as served (OMP_NUM_THREADS=1 in the
    Dockerfile). A mean over all threads moved by several ms with whatever else
    the laptop was doing, enough to change which model was chosen."""
    times = []
    with threadpool_limits(limits=1):
        for _ in range(20):
            model.predict(X)
        for _ in range(reps):
            t0 = time.perf_counter()
            model.predict(X)
            times.append(time.perf_counter() - t0)
    return float(np.median(times)) * 1000


def choose(search: list[dict]) -> dict:
    """Fastest candidate whose validation MAE is within MAE_TOLERANCE of the best.

    Raises when nothing meets the latency budget. This used to fall back to all
    candidates, so one slow measurement run silently picked the largest model.
    """
    within_budget = [r for r in search if r["predict_8_rows_ms"] <= PREDICT_BUDGET_MS]
    if not within_budget:
        raise RuntimeError(f"no candidate predicts 8 rows within {PREDICT_BUDGET_MS} ms: {search}")
    limit = min(r["val_mae_s"] for r in within_budget) * (1 + MAE_TOLERANCE)
    return min((r for r in within_budget if r["val_mae_s"] <= limit), key=lambda r: r["predict_8_rows_ms"])


def load_month(path: Path, year: int, month: int) -> pd.DataFrame:
    df = pd.read_csv(path, parse_dates=["pickup_datetime", "dropoff_datetime"])
    n_raw = len(df)
    df = df.rename(columns={"pickup_latitude": "pu_lat", "pickup_longitude": "pu_lon",
                            "dropoff_latitude": "do_lat", "dropoff_longitude": "do_lon"})
    df = df[(df.pickup_datetime.dt.year == year) & (df.pickup_datetime.dt.month == month)]
    lat0, lat1, lon0, lon1 = NYC_BBOX
    for la, lo in (("pu_lat", "pu_lon"), ("do_lat", "do_lon")):
        df = df[df[la].between(lat0, lat1) & df[lo].between(lon0, lon1)]
    df = df.assign(duration_s=(df.dropoff_datetime - df.pickup_datetime).dt.total_seconds())
    df = df[(df.duration_s >= MIN_SECONDS) & (df.duration_s <= MAX_SECONDS)]
    hav = haversine_km(df.pu_lat.values, df.pu_lon.values, df.do_lat.values, df.do_lon.values)
    df = df.assign(hav_km=hav, hour=df.pickup_datetime.dt.hour, dow=df.pickup_datetime.dt.day_of_week)
    df = df[(df.hav_km >= MIN_KM) & (df.hav_km / (df.duration_s / 3600) <= MAX_SPEED_KMH)]
    print(f"{path.name}: {n_raw:,} sampled -> {len(df):,} clean", flush=True)
    return df.reset_index(drop=True)


def features(df: pd.DataFrame) -> np.ndarray:
    f = build_features(df.pu_lat.values, df.pu_lon.values, df.do_lat.values, df.do_lon.values,
                       df.hour.values, df.dow.values)
    return np.column_stack([f[c] for c in FEATURE_COLUMNS])


def predict_df(model, df: pd.DataFrame) -> np.ndarray:
    return predict_seconds(model, df.pu_lat.values, df.pu_lon.values, df.do_lat.values, df.do_lon.values,
                           df.hour.values, df.dow.values)


def fit_heuristic_speed(df: pd.DataFrame) -> float:
    """Median effective straight-line speed (km/h)."""
    return float(np.median(df.hav_km.values / (df.duration_s.values / 3600)))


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


def pairs_for_ranking(df: pd.DataFrame, max_pickup_km: float | None, seed: int = 0, per_group: int = 10) -> np.ndarray:
    """Index pairs (i, j) of trips that end in the same 250 m cell, start in the
    same clock hour of the same day, and whose real durations differ by >= 60 s.
    That is the matcher's question: which of two origins reaches this point first?"""
    rng = np.random.default_rng(seed)
    sub = df if max_pickup_km is None else df[df.hav_km <= max_pickup_km]
    gx, gy = to_grid(sub.do_lat.values, sub.do_lon.values)
    key = pd.DataFrame({
        "day": sub.pickup_datetime.dt.date.values, "hour": sub.hour.values,
        "cx": np.floor(gx / 0.25).astype(int), "cy": np.floor(gy / 0.25).astype(int),
    }, index=sub.index)
    dur = df.duration_s.values
    out = []
    for labels in key.groupby(["day", "hour", "cx", "cy"]).groups.values():
        idx = np.asarray(labels)
        if len(idx) < 2:
            continue
        for _ in range(min(per_group, len(idx) * (len(idx) - 1) // 2)):
            i, j = rng.choice(idx, 2, replace=False)
            if abs(dur[i] - dur[j]) >= 60:
                out.append((i, j))
    return np.array(out, dtype=int).reshape(-1, 2)


def pairwise(pairs: np.ndarray, y: np.ndarray, pred: np.ndarray) -> dict:
    """Share of pairs ordered like reality; a predicted tie counts as half."""
    d_true = y[pairs[:, 0]] - y[pairs[:, 1]]
    d_pred = pred[pairs[:, 0]] - pred[pairs[:, 1]]
    tie = np.abs(d_pred) < 0.5
    correct = (np.sign(d_true) == np.sign(d_pred)) & ~tie
    return {"accuracy_pct": round(float((correct + 0.5 * tie).mean() * 100), 1),
            "tie_pct": round(float(tie.mean() * 100), 1), "n_pairs": int(len(pairs))}


def evaluate(model, speed_kmh: float, df: pd.DataFrame, ranking: bool = False,
             speed_by_hour: list[float] | None = None, p90_bands: list[dict] | None = None) -> dict:
    y = df.duration_s.values
    pm = predict_df(model, df)
    ph = heuristic_eta_seconds(df.hav_km.values, speed_kmh)
    short = df.hav_km.values <= SHORT_TRIP_KM
    out = {
        "model": metrics(y, pm), "heuristic": metrics(y, ph),
        "model_short_trips": metrics(y[short], pm[short]), "heuristic_short_trips": metrics(y[short], ph[short]),
    }
    if speed_by_hour is not None:
        phh = heuristic_eta_seconds(df.hav_km.values, np.asarray(speed_by_hour)[df.hour.values])
        out["heuristic_by_hour"] = metrics(y, phh)
        out["heuristic_by_hour_short_trips"] = metrics(y[short], phh[short])
    if p90_bands is not None:
        p90 = pm * p90_multiplier(pm, p90_bands)
        out["p90_coverage_pct"] = round(float((y <= p90).mean() * 100), 1)
        out["p90_coverage_short_pct"] = round(float((y[short] <= p90[short]).mean() * 100), 1)
    if ranking:
        for name, cap in (("pairwise_all", None), ("pairwise_short", SHORT_TRIP_KM)):
            pr = pairs_for_ranking(df, cap)
            out[name] = {"model": pairwise(pr, y, pm), "heuristic_distance": pairwise(pr, y, ph)}
    return out


P90_EDGES = [0, 300, 600, 1200, 2400, float("inf")]  # bands of predicted ETA, seconds


def calibrate_p90(pred: np.ndarray, actual: np.ndarray) -> list[dict]:
    ratio = actual / pred
    bands = []
    for lo, hi in zip(P90_EDGES, P90_EDGES[1:]):
        m = (pred >= lo) & (pred < hi)
        bands.append({"min_s": lo, "max_s": hi if hi != float("inf") else None,
                      "multiplier": round(float(np.quantile(ratio[m], 0.9)), 4), "n": int(m.sum())})
    return bands


# Travel time must not fall as the distance grows. Without this constraint the
# first v2 model learnt that very short straight-line taxi trips (round trips,
# GPS noise) are slow, predicted 546 s for a driver 30 m away and 363 s for
# one 300 m away, and so passed over the nearest driver more often than a
# random pick would.
MONOTONIC = {"haversine_km": 1, "manhattan_km": 1, "grid_l1_km": 1}


def make_model(max_iter: int, lr: float, leaves: int) -> HistGradientBoostingRegressor:
    return HistGradientBoostingRegressor(
        max_iter=max_iter, learning_rate=lr, max_leaf_nodes=leaves,
        min_samples_leaf=100, l2_regularization=1.0, random_state=42,
        monotonic_cst=[MONOTONIC.get(c, 0) for c in FEATURE_COLUMNS],
    )


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args()

    jan = load_month(args.data / "2015-01.csv", 2015, 1)
    feb = load_month(args.data / "2015-02.csv", 2015, 2)
    mar = load_month(args.data / "2015-03.csv", 2015, 3)

    # 1) select hyper-parameters on Feb, training on Jan only.
    # Latency is part of the selection: the matcher calls this service on the
    # request path with a 150 ms budget, and HistGradientBoosting predict()
    # time grows with the number of trees, not the number of rows.
    X_jan, y_jan = features(jan), np.log1p(jan.duration_s.values)
    speed_jan = fit_heuristic_speed(jan)
    grid = [(100, 0.2, 255), (150, 0.15, 255), (200, 0.1, 255), (300, 0.1, 127), (600, 0.05, 255)]
    batch8 = features(feb.iloc[:8])
    search, jan_models = [], {}
    for max_iter, lr, leaves in grid:
        t0 = time.time()
        m = make_model(max_iter, lr, leaves).fit(X_jan, y_jan)
        jan_models[(max_iter, lr, leaves)] = m
        fit_s = time.time() - t0
        val = evaluate(m, speed_jan, feb)
        search.append({"max_iter": max_iter, "learning_rate": lr, "max_leaf_nodes": leaves,
                       "val_mae_s": val["model"]["mae_s"], "val_mae_short_s": val["model_short_trips"]["mae_s"],
                       "predict_8_rows_ms": round(predict_ms(m, batch8), 2), "fit_s": round(fit_s, 1)})
        print("val", search[-1], flush=True)
    best = choose(search)
    print("chosen", best, flush=True)

    # Split-conformal p90: the 90th percentile of actual/predicted on Feb, for
    # the chosen config trained on Jan only (Feb is unseen by that model),
    # per band of predicted ETA. Applied to the refit model; coverage is
    # checked on Mar, which neither model nor calibration has seen.
    chosen_jan = jan_models[(best["max_iter"], best["learning_rate"], best["max_leaf_nodes"])]
    p90_bands = calibrate_p90(predict_df(chosen_jan, feb), feb.duration_s.values)

    # 2) refit on Jan+Feb with the chosen settings, report once on Mar
    trainval = pd.concat([jan, feb], ignore_index=True)
    speed = fit_heuristic_speed(trainval)
    speed_by_hour = [round(fit_heuristic_speed(trainval[trainval.hour == h]), 2) for h in range(24)]
    t0 = time.time()
    model = make_model(best["max_iter"], best["learning_rate"], best["max_leaf_nodes"]).fit(
        features(trainval), np.log1p(trainval.duration_s.values))
    fit_s = time.time() - t0
    test = evaluate(model, speed, mar, ranking=True, speed_by_hour=speed_by_hour, p90_bands=p90_bands)
    print("test", json.dumps(test, indent=2), flush=True)
    batch_ms = predict_ms(model, features(mar.iloc[:8]))

    args.out.mkdir(parents=True, exist_ok=True)
    joblib.dump({"model": model, "features": FEATURE_COLUMNS, "heuristic_speed_kmh": speed,
                 "heuristic_speed_kmh_by_hour": speed_by_hour, "p90_bands": p90_bands},
                args.out / "eta_model.joblib", compress=3)
    report = {
        "model": "v2-coordinates",
        "data": "NYC TLC yellow taxi 2015, first 1,000 trips of every hour, with coordinates (download_2015.py)",
        "split": {"train": "2015-01", "validation": "2015-02", "refit": "2015-01..02", "test": "2015-03"},
        "rows": {"train": len(jan), "validation": len(feb), "test": len(mar)},
        "filters": {"min_s": MIN_SECONDS, "max_s": MAX_SECONDS, "max_straight_line_kmh": MAX_SPEED_KMH,
                    "min_straight_line_km": MIN_KM, "short_leg_km": SHORT_LEG_KM, "bbox": NYC_BBOX},
        "search": search,
        "chosen": best,
        "refit_seconds": round(fit_s, 1),
        "heuristic_speed_kmh": round(speed, 2),
        "heuristic_speed_kmh_by_hour": speed_by_hour,
        "p90_bands": p90_bands,
        "test": test,
        "predict_budget_ms": PREDICT_BUDGET_MS,
        "mae_tolerance": MAE_TOLERANCE,
        "predict_8_rows_ms": round(batch_ms, 3),
        "sklearn": sklearn.__version__,
    }
    (args.out / "metrics.json").write_text(json.dumps(report, indent=2))
    print(f"saved model; heuristic speed {speed:.2f} km/h; predict(8 rows) {batch_ms:.2f} ms")


if __name__ == "__main__":
    main()
