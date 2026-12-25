import sys
from pathlib import Path

import numpy as np

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "tools"))
from audit_dispatch import at_least, audit_distances, audit_full_log, by_distance, discoveries, flatten, join  # noqa: E402
from simulate_dispatch import simulate  # noqa: E402


def play(policy, window, boost_s, drivers=60, n=1500):
    """A small town where the ETA is not exactly the distance."""
    rng = np.random.default_rng(3)
    xy = lambda k: np.array([40.75, -73.98]) + rng.uniform(-0.01, 0.01, (k, 2))
    trips = {"t": np.sort(rng.uniform(0, 9000, n)), "pu": xy(n), "do": xy(n), "dur": rng.uniform(60, 240, n)}
    eta = lambda q, t: 30 + 2e4 * np.hypot(q[:, 0] - q[:, 2], q[:, 1] - q[:, 3]) * (1 + 0.2 * np.sin(1e4 * q[:, 0]))
    log = []
    boost = np.zeros(drivers)
    boost[:3] = boost_s
    simulate(trips, xy(drivers), eta, lambda r, d: 1.0, policy, window, boost=boost, log=log)
    return flatten(log), drivers


def test_the_stated_rule_never_breaks_its_own_promise():
    for policy, window in (("greedy", 1), ("batch", 30), ("contended", 5)):
        rows, n = play(policy, window, 0)
        assert rows["won"].sum() > 1000
        assert not audit_full_log(rows, n).any(), policy


def test_a_head_start_is_found():
    for policy, window in (("greedy", 1), ("contended", 5)):
        rows, n = play(policy, window, 60)
        assert audit_full_log(rows, n).nonzero()[0].tolist() == [0, 1, 2], policy
        # an estimate, set to be wrong about 5% of its accusations, so one innocent driver may be in it
        accused = set(audit_distances(rows, by_distance(rows), n).nonzero()[0])
        assert accused >= {0, 1, 2} and len(accused) <= 4, policy


def test_win_chances_add_up_to_one_per_order():
    rows, _ = play("greedy", 1, 0)
    assert np.allclose(np.bincount(rows["order"], by_distance(rows)), 1)


def test_no_discoveries_without_evidence():
    assert not discoveries(np.linspace(0.01, 1, 100)).any()
    assert discoveries(np.array([1e-6, 0.5, 0.9])).tolist() == [True, False, False]


def test_joined_shifts_keep_their_orders_apart():
    rows, n = play("greedy", 1, 60)
    both = join([rows, rows])
    assert np.unique(both["order"]).size == 2 * np.unique(rows["order"]).size
    assert np.allclose(np.bincount(both["order"], both["won"]), 1)
    assert audit_full_log(both, n).tolist() == audit_full_log(rows, n).tolist()


def test_the_full_log_is_only_as_good_as_its_pickup_times():
    rows, n = play("greedy", 1, 60)
    rows["eta"] = rows["eta"] - 60 * (rows["driver"] < 3)
    assert not audit_full_log(rows, n).any()
    assert audit_distances(rows, by_distance(rows), n)[:3].all()


def test_the_chance_of_many_wins_is_exact():
    from scipy.stats import binom

    for wins in (0, 1, 3, 10):
        assert np.isclose(at_least(np.full(10, 0.3), wins), binom.sf(wins - 1, 10, 0.3))
    assert np.isclose(at_least(np.array([0.1, 0.5]), 1), 1 - 0.9 * 0.5)
    assert np.isclose(at_least(np.array([0.1, 0.5]), 2), 0.05)
