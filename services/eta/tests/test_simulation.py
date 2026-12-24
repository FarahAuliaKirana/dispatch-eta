import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "tools"))
from simulate_dispatch import NO_PAIR, assign_batch, assign_greedy, simulate  # noqa: E402


def test_batch_beats_greedy_when_the_first_rider_takes_the_wrong_driver():
    # rider 0 slightly prefers driver 0, but rider 1 has no good alternative
    cost = np.array([[100.0, 110.0], [100.0, 500.0]])
    total = lambda pairs: sum(cost[i, j] for i, j in pairs)
    assert total(assign_greedy(cost)) == 600
    assert total(assign_batch(cost, np.zeros(2))) == 210


def test_forbidden_pairs_are_never_assigned_and_long_waits_go_first():
    cost = np.array([[50.0], [60.0], [NO_PAIR]])
    assert assign_batch(cost, np.array([0.0, 30.0, 200.0])) == [(1, 0)]
    assert assign_greedy(cost) == [(0, 0)]


def test_driver_is_busy_until_the_trip_ends():
    p = np.array([[40.75, -73.98], [40.75, -73.98]])
    trips = {"t": np.array([1800.0, 1801.0]), "pu": p, "do": p, "dur": np.array([100.0, 100.0])}
    eta = lambda pairs, t: np.full(len(pairs), 60.0)
    r = simulate(trips, p[:1], eta, lambda r, d: 1.0, "greedy", 1)
    # rider 0: 60 s. rider 1 waits 159 s for the driver (60 drive + 100 trip - 1), then 60 s
    assert r["cancel_pct"] == 0
    assert abs(r["mean_wait_s"] - (60 + 219) / 2) < 1.5
