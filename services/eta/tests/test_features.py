import numpy as np
import pytest

from app.features import FEATURE_COLUMNS, ZoneIndex, Zone, build_features, haversine_km, heuristic_eta_seconds


def test_haversine_known_distance():
    # Times Square -> JFK, about 21.6 km straight line
    assert haversine_km(40.7580, -73.9855, 40.6413, -73.7781) == pytest.approx(21.6, abs=0.5)
    assert haversine_km(40.7, -73.9, 40.7, -73.9) == 0


def test_haversine_matches_go_implementation_constant():
    # Same radius as services/matching/internal/geo: 1 degree of latitude
    assert haversine_km(0, 0, 1, 0) == pytest.approx(111.195, abs=0.01)


def test_build_features_columns_and_values():
    f = build_features([40.75], [-73.98], [40.76], [-73.97], [161], [161], [8], [5])
    assert list(f) == FEATURE_COLUMNS
    assert f["same_zone"][0] == 1.0
    assert f["is_weekend"][0] == 1.0
    assert f["manhattan_km"][0] >= f["haversine_km"][0]
    assert f["hour_sin"][0] ** 2 + f["hour_cos"][0] ** 2 == pytest.approx(1.0)


def test_heuristic_floor_and_scale():
    assert heuristic_eta_seconds(10, 20) == pytest.approx(1800)
    assert heuristic_eta_seconds(0, 20) == 60
    np.testing.assert_allclose(heuristic_eta_seconds(np.array([0.0, 5.0]), 10), [60, 1800])


def test_zone_index_nearest():
    idx = ZoneIndex([Zone(1, 40.0, -74.0), Zone(2, 41.0, -74.0)])
    zone, dist = idx.nearest(40.1, -74.0)
    assert zone.zone_id == 1
    assert dist == pytest.approx(11.1, abs=0.1)
