import numpy as np
import pytest

from app.features import FEATURE_COLUMNS, ZoneIndex, Zone, build_features, haversine_km, heuristic_eta_seconds, stretch_short_legs, to_grid


def test_haversine_known_distance():
    # Times Square -> JFK, about 21.6 km straight line
    assert haversine_km(40.7580, -73.9855, 40.6413, -73.7781) == pytest.approx(21.6, abs=0.5)
    assert haversine_km(40.7, -73.9, 40.7, -73.9) == 0


def test_haversine_matches_go_implementation_constant():
    # Same radius as services/matching/internal/geo: 1 degree of latitude
    assert haversine_km(0, 0, 1, 0) == pytest.approx(111.195, abs=0.01)


def test_build_features_columns_and_values():
    f = build_features([40.75], [-73.98], [40.76], [-73.97], [8], [5])
    assert list(f) == FEATURE_COLUMNS
    assert f["is_weekend"][0] == 1.0
    assert f["manhattan_km"][0] >= f["haversine_km"][0]
    assert f["hour_sin"][0] ** 2 + f["hour_cos"][0] ** 2 == pytest.approx(1.0)


def test_nearby_points_get_different_features():
    # v1 snapped both of these to the same zone centroid; v2 must tell them apart
    a = build_features([40.7580], [-73.9855], [40.7484], [-73.9857], [8], [2])
    b = build_features([40.7600], [-73.9840], [40.7484], [-73.9857], [8], [2])
    assert a["haversine_km"][0] != b["haversine_km"][0]
    assert a["pu_grid_x"][0] != b["pu_grid_x"][0]


def test_grid_rotation_aligns_with_avenues():
    # Walking up an avenue (5th Ave, 34th -> 59th St) is mostly grid-y movement
    x0, y0 = to_grid(40.7484, -73.9857)
    x1, y1 = to_grid(40.7644, -73.9738)
    assert abs(y1 - y0) > 4 * abs(x1 - x0)


def test_heuristic_floor_and_scale():
    assert heuristic_eta_seconds(10, 20) == pytest.approx(1800)
    assert heuristic_eta_seconds(0, 20) == 60
    np.testing.assert_allclose(heuristic_eta_seconds(np.array([0.0, 5.0]), 10), [60, 1800])


def test_zone_index_nearest():
    idx = ZoneIndex([Zone(1, 40.0, -74.0), Zone(2, 41.0, -74.0)])
    zone, dist = idx.nearest(40.1, -74.0)
    assert zone.zone_id == 1
    assert dist == pytest.approx(11.1, abs=0.1)


def test_stretch_keeps_direction_and_leaves_longer_legs_alone():
    do = (40.7500, -73.9800)
    pu_lat, pu_lon = [40.7510, 40.7700, 40.7500], [-73.9790, -73.9800, -73.9800]  # ~140 m, ~2.2 km, same point
    lat, lon, scale = stretch_short_legs(pu_lat, pu_lon, [do[0]] * 3, [do[1]] * 3)
    d = haversine_km(lat, lon, do[0], do[1])
    assert d[0] == pytest.approx(0.5, rel=1e-3) and d[2] == pytest.approx(0.5, rel=1e-2)
    assert (lat[0] - do[0]) / (lon[0] - do[1]) == pytest.approx(1.0)
    assert (lat[1], lon[1], scale[1]) == (40.7700, -73.9800, 1.0)
    assert scale[0] == pytest.approx(haversine_km(40.7510, -73.9790, *do) / 0.5)
    assert scale[2] == 0
