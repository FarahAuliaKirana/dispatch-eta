"""Integration tests: the real model artifact behind the real FastAPI app."""

from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from app.main import create_app

MODEL_DIR = Path(__file__).resolve().parents[1] / "model"

TIMES_SQUARE = {"lat": 40.7580, "lon": -73.9855}
NEARBY = {"id": "near", "lat": 40.7614, "lon": -73.9776}      # ~0.8 km
UPTOWN = {"id": "uptown", "lat": 40.8116, "lon": -73.9465}    # ~6.9 km, Harlem
JFK = {"id": "jfk", "lat": 40.6413, "lon": -73.7781}           # ~21 km


@pytest.fixture(scope="module")
def client():
    with TestClient(create_app(str(MODEL_DIR))) as c:
        yield c


def batch(client, candidates, pickup=TIMES_SQUARE, **extra):
    return client.post("/v1/eta/batch", json={"pickup": pickup, "candidates": candidates, **extra})


def test_healthz_reports_model_version(client):
    r = client.get("/healthz")
    assert r.status_code == 200
    assert len(r.json()["model_version"]) == 12


def test_batch_returns_one_eta_per_candidate_in_order(client):
    r = batch(client, [JFK, NEARBY, UPTOWN], departure_time="2024-03-12T08:30:00")
    assert r.status_code == 200
    body = r.json()
    assert [e["id"] for e in body["etas"]] == ["jfk", "near", "uptown"]
    secs = {e["id"]: e["eta_seconds"] for e in body["etas"]}
    assert all(60 <= s <= 3 * 3600 for s in secs.values())
    # monotone in distance for these three well-separated points
    assert secs["near"] < secs["uptown"] < secs["jfk"]


def test_pairs_agree_with_batch_and_skip_uncovered_points(client):
    when = "2024-03-12T08:30:00"
    to = (TIMES_SQUARE["lat"], TIMES_SQUARE["lon"])
    pairs = [(NEARBY["lat"], NEARBY["lon"], *to), (34.05, -118.24, *to), (JFK["lat"], JFK["lon"], *to)]
    r = client.post("/v1/eta/pairs", json={"pairs": pairs, "departure_time": when})
    assert r.status_code == 200
    body = r.json()
    single = batch(client, [NEARBY, JFK], departure_time=when).json()["etas"]
    assert body["eta_seconds"] == [single[0]["eta_seconds"], None, single[1]["eta_seconds"]]
    assert body["eta_p90_seconds"] == [single[0]["eta_p90_seconds"], None, single[1]["eta_p90_seconds"]]


def test_pairs_validates_input(client):
    ok = [40.75, -73.98, 40.76, -73.99]
    for bad in ([], [ok[:3]], [[91.0, *ok[1:]]], [ok] * 5001):
        assert client.post("/v1/eta/pairs", json={"pairs": bad}).status_code == 422
    r = client.post("/v1/eta/pairs", json={"pairs": [[34.05, -118.24, 34.06, -118.25]]})
    assert r.json()["eta_seconds"] == [None]


def test_rush_hour_is_slower_than_early_morning(client):
    rush = batch(client, [UPTOWN], departure_time="2024-03-12T17:30:00").json()["etas"][0]["eta_seconds"]
    night = batch(client, [UPTOWN], departure_time="2024-03-12T04:00:00").json()["etas"][0]["eta_seconds"]
    assert rush > night


def test_timezone_aware_departure_is_converted_to_nyc(client):
    utc = batch(client, [UPTOWN], departure_time="2024-03-12T21:30:00Z").json()
    local = batch(client, [UPTOWN], departure_time="2024-03-12T17:30:00").json()
    assert utc["etas"][0]["eta_seconds"] == local["etas"][0]["eta_seconds"]


def test_out_of_coverage_is_422(client):
    r = batch(client, [{"id": "jakarta", "lat": -6.2, "lon": 106.8}])
    assert r.status_code == 422
    assert "nearest NYC taxi zone" in r.json()["detail"]


def test_drivers_a_block_apart_get_different_etas(client):
    # The v1 zone model returned identical ETAs for these two (same zone).
    a = {"id": "a", "lat": 40.7600, "lon": -73.9840}
    b = {"id": "b", "lat": 40.7625, "lon": -73.9822}
    etas = batch(client, [a, b], departure_time="2024-03-12T08:30:00").json()["etas"]
    assert etas[0]["eta_seconds"] != etas[1]["eta_seconds"]


@pytest.mark.parametrize(
    "payload",
    [
        {"pickup": TIMES_SQUARE, "candidates": []},
        {"pickup": {"lat": 100, "lon": 0}, "candidates": [NEARBY]},
        {"pickup": TIMES_SQUARE, "candidates": [{"id": "x", "lat": 40.7}]},
        {"pickup": TIMES_SQUARE, "candidates": [NEARBY] * 51},
    ],
)
def test_invalid_requests_are_rejected(client, payload):
    assert client.post("/v1/eta/batch", json=payload).status_code == 422


def test_metrics_exposed(client):
    batch(client, [NEARBY])
    text = client.get("/metrics").text
    assert "eta_http_request_duration_seconds_bucket" in text
    assert 'route="/v1/eta/batch"' in text
    assert "eta_inference_duration_seconds" in text


def test_p90_is_returned_and_above_the_point_estimate(client):
    eta = batch(client, [NEARBY]).json()["etas"][0]
    assert eta["eta_p90_seconds"] > eta["eta_seconds"]


def test_eta_shrinks_as_the_driver_gets_very_close(client):
    # Taxi data has almost no trips this short. Before stretch_short_legs the
    # driver 20 m away got 351 s and lost to the one 800 m away.
    base = {"lat": 40.7580, "lon": -73.9855}
    cands = [{"id": str(m), "lat": base["lat"] + m / 111_200, "lon": base["lon"]} for m in (0, 20, 100, 250, 480)]
    r = client.post("/v1/eta/batch", json={"pickup": base, "candidates": cands, "departure_time": "2024-03-12T18:00:00"})
    secs = [e["eta_seconds"] for e in r.json()["etas"]]
    assert secs == sorted(secs)
    assert secs[1] < 30
