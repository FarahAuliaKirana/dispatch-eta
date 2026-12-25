import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "tools"))
from simulate_costs import net_pay, willing  # noqa: E402
from simulate_dispatch import simulate  # noqa: E402

P = np.array([40.75, -73.98])
FAR = P + [0.01, 0]
km = lambda q: 111.2 * (np.abs(q[:, 0] - q[:, 2]) + np.abs(q[:, 1] - q[:, 3]))


def play(movers):
    """One rider early on, then one much later; two drivers idle far away."""
    trips = {"t": np.array([1900.0, 3000.0]), "pu": np.array([P, P]), "do": np.array([FAR, FAR]),
             "dur": np.array([60.0, 60.0]), "fare": np.array([10.0, 10.0])}
    return simulate(trips, np.array([FAR, FAR]), lambda q, t: np.full(len(q), 60.0), lambda r, d: 1.0, "greedy", 1,
                    move_after=600, rng=np.random.default_rng(0), movers=movers, road_km=km)


def test_only_willing_drivers_move_and_every_km_is_counted():
    r = play(np.array([False, False]))
    assert r["move_km"].tolist() == [0, 0]
    assert np.isclose(r["pickup_km"].sum(), 2 * 1.112) and np.isclose(r["trip_km"].sum(), 2 * 1.112)
    r = play(np.array([False, True]))
    assert r["move_km"][0] == 0 and r["move_km"][1] > 0


def test_net_pay_and_nested_groups():
    assert np.isclose(net_pay(np.array([20.0]), np.array([10.0]), 0.2, 0.5), 11)
    few, many = willing(1000, 25, 1), willing(1000, 50, 1)
    assert few.sum() == 250 and many.sum() == 500 and (many | ~few).all()
    assert willing(1000, 100, 1).all() and not willing(1000, 0, 1).any()
