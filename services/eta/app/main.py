"""ETA service: predicts driver-to-pickup travel time for a batch of candidates."""

from __future__ import annotations

import os
import time
from contextlib import asynccontextmanager
from datetime import datetime
from typing import Annotated
from zoneinfo import ZoneInfo

from fastapi import FastAPI, HTTPException, Request, Response
from prometheus_client import CONTENT_TYPE_LATEST, CollectorRegistry, Counter, Histogram, generate_latest, multiprocess
from pydantic import BaseModel, Field

from .model import EtaModel, OutOfCoverage

NYC = ZoneInfo("America/New_York")
MAX_BATCH = 50
MAX_PAIRS = 5000  # matcher: at most 500 waiting riders x 8 candidates

REQUEST_LATENCY = Histogram(
    "eta_http_request_duration_seconds", "HTTP request latency", ["route", "status"],
    buckets=(0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1),
)
INFERENCE_LATENCY = Histogram(
    "eta_inference_duration_seconds", "Model predict() latency per batch",
    buckets=(0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1),
)
PREDICTIONS = Counter("eta_predictions_total", "Individual ETAs returned")
REJECTED = Counter("eta_rejected_total", "Requests rejected", ["reason"])


class Point(BaseModel):
    lat: float = Field(ge=-90, le=90)
    lon: float = Field(ge=-180, le=180)


class Candidate(Point):
    id: str = Field(min_length=1, max_length=64)


class BatchRequest(BaseModel):
    pickup: Point
    candidates: list[Candidate] = Field(min_length=1, max_length=MAX_BATCH)
    departure_time: datetime | None = None


class CandidateEta(BaseModel):
    id: str
    eta_seconds: float
    eta_p90_seconds: float | None = Field(
        description="90% of trips with this predicted ETA took at most this long (calibrated on the validation month)")
    distance_km: float


class BatchResponse(BaseModel):
    model_version: str
    etas: list[CandidateEta]


Lat = Annotated[float, Field(ge=-90, le=90)]
Lon = Annotated[float, Field(ge=-180, le=180)]


class PairsRequest(BaseModel):
    pairs: list[tuple[Lat, Lon, Lat, Lon]] = Field(
        min_length=1, max_length=MAX_PAIRS, description="[driver_lat, driver_lon, pickup_lat, pickup_lon]")
    departure_time: datetime | None = None


class PairsResponse(BaseModel):
    model_version: str
    eta_seconds: list[float | None] = Field(description="same order as pairs; null when a point is out of coverage")
    eta_p90_seconds: list[float | None]


def local_time(ts: datetime | None) -> datetime:
    if ts is None:
        return datetime.now(NYC)
    if ts.tzinfo is None:
        return ts.replace(tzinfo=NYC)
    return ts.astimezone(NYC)


def create_app(model_dir: str | None = None) -> FastAPI:
    model_dir = model_dir or os.environ.get("MODEL_DIR", "model")

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        app.state.model = EtaModel(model_dir)
        yield

    app = FastAPI(title="eta-service", lifespan=lifespan)

    @app.middleware("http")
    async def observe(request: Request, call_next):
        start = time.perf_counter()
        response = await call_next(request)
        route = request.scope.get("route")
        path = route.path if route is not None else "unmatched"
        if path != "/metrics":
            REQUEST_LATENCY.labels(path, str(response.status_code)).observe(time.perf_counter() - start)
        return response

    @app.get("/healthz")
    def healthz():
        return {"status": "ok", "model_version": app.state.model.version}

    @app.get("/metrics")
    def metrics():
        # With several uvicorn workers each process has its own counters; in
        # multiprocess mode they write to PROMETHEUS_MULTIPROC_DIR and any worker
        # can aggregate them. Without it a scrape sees one random worker.
        if os.environ.get("PROMETHEUS_MULTIPROC_DIR"):
            registry = CollectorRegistry()
            multiprocess.MultiProcessCollector(registry)
            return Response(generate_latest(registry), media_type=CONTENT_TYPE_LATEST)
        return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)

    # Sync handler: FastAPI runs it in a thread pool, so CPU-bound predict()
    # does not block the event loop.
    @app.post("/v1/eta/batch", response_model=BatchResponse)
    def eta_batch(req: BatchRequest):
        model: EtaModel = app.state.model
        pairs = [(c.lat, c.lon, req.pickup.lat, req.pickup.lon) for c in req.candidates]
        start = time.perf_counter()
        try:
            preds = model.predict(pairs, local_time(req.departure_time))
        except OutOfCoverage as e:
            REJECTED.labels("out_of_coverage").inc()
            raise HTTPException(status_code=422, detail=str(e)) from e
        INFERENCE_LATENCY.observe(time.perf_counter() - start)
        PREDICTIONS.inc(len(preds))
        return BatchResponse(
            model_version=model.version,
            etas=[
                CandidateEta(id=c.id, eta_seconds=round(p.eta_seconds, 1),
                             eta_p90_seconds=None if p.eta_p90_seconds is None else round(p.eta_p90_seconds, 1),
                             distance_km=round(p.distance_km, 3))
                for c, p in zip(req.candidates, preds)
            ],
        )

    # Many riders at once, for batched matching.
    @app.post("/v1/eta/pairs", response_model=PairsResponse)
    def eta_pairs(req: PairsRequest):
        model: EtaModel = app.state.model
        start = time.perf_counter()
        eta, p90 = model.predict_pairs(req.pairs, local_time(req.departure_time))
        INFERENCE_LATENCY.observe(time.perf_counter() - start)
        missing = eta.count(None)
        PREDICTIONS.inc(len(eta) - missing)
        if missing:
            REJECTED.labels("out_of_coverage").inc(missing)
        return PairsResponse(model_version=model.version, eta_seconds=eta, eta_p90_seconds=p90)

    return app


app = create_app()
